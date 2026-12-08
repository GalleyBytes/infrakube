package integrations

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	htmlstd "html"
	"io"
	"regexp"
	"strings"
	"time"
	"unicode"

	"golang.org/x/net/html"
)

type documentationEnvelope struct {
	Kind        string     `json:"kind"`
	URL         string     `json:"url"`
	FetchedAt   time.Time  `json:"fetchedAt"`
	ModifiedAt  *time.Time `json:"lastModified,omitempty"`
	Body        string     `json:"untrustedExternalDocumentation"`
	Assumptions []string   `json:"assumptions"`
}

// ValidateProduction rejects the development-only network exception even if
// research is currently disabled. Production startup should call this method.
func (c ResearchConfig) ValidateProduction() error {
	if c.AllowLoopbackHTTPForTests {
		return fmt.Errorf("%w: documentation loopback test mode forbidden in production", ErrInvalid)
	}
	return nil
}

func (r *researchClient) documentationMAC(e Evidence) (string, error) {
	b, err := json.Marshal(e)
	if err != nil {
		return "", fmt.Errorf("%w: invalid documentation evidence", ErrInvalid)
	}
	mac := hmac.New(sha256.New, r.proofKey[:])
	_, _ = mac.Write(b)
	return hex.EncodeToString(mac.Sum(nil)), nil
}

// PrepareDocumentationEvidence sanitizes only unchanged documentation fetched by
// this Client from exact sources explicitly designated public by an administrator.
// It is not a general redactor for user data, infrastructure plans, or logs.
func (c *Client) PrepareDocumentationEvidence(ctx context.Context, module string, purpose Purpose, evidence []Evidence) ([]Evidence, error) {
	if c == nil || c.ai == nil || c.research == nil || !validPurpose(purpose) || !c.ai.cfg.Purposes[purpose] {
		return nil, ErrDisabled
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r := c.research
	if !moduleIdentity.MatchString(module) || len(evidence) == 0 {
		return nil, fmt.Errorf("%w: module and fetched documentation required", ErrInvalid)
	}
	if len(evidence) > r.cfg.MaxSources {
		return nil, ErrTooLarge
	}
	sources := map[string]DocumentationSource{}
	for _, source := range r.byModule[module] {
		sources[source.ID] = source
	}
	prepared := make([]Evidence, 0, len(evidence))
	seen := map[string]bool{}
	for _, e := range evidence {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		source, ok := sources[e.Source]
		if !ok || !source.PublicDocumentationApproved {
			return nil, fmt.Errorf("%w: documentation source not designated public", ErrDisabled)
		}
		if len(e.Content) > 8192 {
			return nil, ErrTooLarge
		}
		proof, err := r.documentationMAC(e)
		if err != nil || e.documentationProof == "" || !hmac.Equal([]byte(proof), []byte(e.documentationProof)) || e.Redacted || seen[e.ID] {
			return nil, fmt.Errorf("%w: documentation fetch provenance invalid", ErrInvalid)
		}
		seen[e.ID] = true
		var doc documentationEnvelope
		if json.Unmarshal([]byte(e.Content), &doc) != nil || doc.Kind != "UNTRUSTED_EXTERNAL_DOCUMENTATION" || doc.URL != source.URL {
			return nil, fmt.Errorf("%w: documentation source binding invalid", ErrInvalid)
		}
		text, err := sanitizePublicDocumentation(doc.Body)
		if err != nil {
			return nil, err
		}
		doc.Body = text
		doc.Assumptions = append(doc.Assumptions, "Administrator designated this exact unauthenticated source as public documentation. Markup and common credential patterns were removed; this is not a guarantee of arbitrary secret detection. Content remains untrusted advisory data.")
		content, err := json.Marshal(doc)
		if err != nil || len(content) > 8192 {
			return nil, ErrTooLarge
		}
		e.Content, e.Redacted, e.documentationProof = string(content), true, ""
		prepared = append(prepared, e)
	}
	return prepared, nil
}

var hiddenDocumentationTags = map[string]bool{
	"script": true, "style": true, "head": true, "noscript": true,
	"iframe": true, "object": true, "template": true, "svg": true, "math": true,
}

var blockDocumentationTags = map[string]bool{
	"p": true, "div": true, "section": true, "article": true, "li": true,
	"tr": true, "td": true, "br": true, "hr": true, "pre": true,
	"h1": true, "h2": true, "h3": true, "h4": true, "h5": true, "h6": true,
}

type documentationRedaction struct {
	pattern     *regexp.Regexp
	replacement string
}

var documentationRedactions = []documentationRedaction{
	{regexp.MustCompile(`(?s)-----BEGIN (?:[A-Z0-9]+ )*PRIVATE KEY-----.*?-----END (?:[A-Z0-9]+ )*PRIVATE KEY-----`), "[REDACTED PRIVATE KEY]"},
	{regexp.MustCompile(`(?s)-----BEGIN (?:[A-Z0-9]+ )*PRIVATE KEY-----.*`), "[REDACTED PRIVATE KEY]"},
	{regexp.MustCompile(`(?i)\b(https?://)[^\s/@]+:[^\s/@]+@`), "${1}[REDACTED]@"},
	{regexp.MustCompile(`(?i)\b(Bearer|Basic)\s+[A-Za-z0-9._~+/-]+=*`), "${1} [REDACTED]"},
	{regexp.MustCompile(`(?i)\b(api[_-]?key|access[_-]?key(?:[_-]?id)?|secret[_-]?access[_-]?key|secret[_-]?key|client[_-]?secret|password|passwd|authorization|access[_-]?token|refresh[_-]?token|session[_-]?token|token)\b(\s*["']?\s*[:=]\s*)(?:"[^"]*"|'[^']*')`), `${1}${2}"[REDACTED]"`},
	{regexp.MustCompile(`(?i)\b(api[_-]?key|access[_-]?key(?:[_-]?id)?|secret[_-]?access[_-]?key|secret[_-]?key|client[_-]?secret|password|passwd|authorization|access[_-]?token|refresh[_-]?token|session[_-]?token|token)\b(\s*["']?\s*[:=]\s*["']?)([^\s"'<>;,}]+)`), "${1}${2}[REDACTED]"},
	{regexp.MustCompile(`\b(?:AKIA|ASIA)[A-Z0-9]{16}\b`), "[REDACTED]"},
	{regexp.MustCompile(`\bsk-(?:proj-|ant-)?[A-Za-z0-9_-]{16,}\b`), "[REDACTED]"},
	{regexp.MustCompile(`\bAIza[0-9A-Za-z_-]{30,}\b`), "[REDACTED]"},
	{regexp.MustCompile(`\b(?:gh[pousr]_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,})\b`), "[REDACTED]"},
	{regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{5,}\.[A-Za-z0-9_-]{5,}\.[A-Za-z0-9_-]{5,}\b`), "[REDACTED]"},
}

var documentationMarkdownLink = regexp.MustCompile(`!?\[([^\]\n]*)\]\([^)\n]*\)`)
var documentationMarkdownHeading = regexp.MustCompile(`(?m)^\s{0,3}#{1,6}\s+`)

func documentationURLHasCredentials(values ...string) bool {
	for _, value := range values {
		for _, rule := range documentationRedactions {
			if rule.pattern.MatchString(value) {
				return true
			}
		}
	}
	return false
}

func sanitizePublicDocumentation(body string) (string, error) {
	if len(body) > 4096 {
		return "", ErrTooLarge
	}
	for depth := 0; ; depth++ {
		decoded := htmlstd.UnescapeString(body)
		if decoded == body {
			break
		}
		if depth >= 8 {
			return "", fmt.Errorf("%w: documentation encoding too deeply nested", ErrUnavailable)
		}
		body = decoded
	}
	tokenizer := html.NewTokenizer(strings.NewReader(body))
	tokenizer.SetMaxBuf(8192)
	var text strings.Builder
	var hidden []string
	for {
		tokenType := tokenizer.Next()
		switch tokenType {
		case html.ErrorToken:
			if tokenizer.Err() != io.EOF {
				return "", fmt.Errorf("%w: documentation markup invalid", ErrUnavailable)
			}
			return redactPublicDocumentation(text.String())
		case html.StartTagToken, html.SelfClosingTagToken:
			tag, _ := tokenizer.TagName()
			name := string(tag)
			if hiddenDocumentationTags[name] {
				hidden = append(hidden, name)
			}
			if len(hidden) == 0 && blockDocumentationTags[name] {
				text.WriteByte(' ')
			}
		case html.EndTagToken:
			tag, _ := tokenizer.TagName()
			name := string(tag)
			if len(hidden) > 0 && hidden[len(hidden)-1] == name {
				hidden = hidden[:len(hidden)-1]
			}
			if len(hidden) == 0 && blockDocumentationTags[name] {
				text.WriteByte(' ')
			}
		case html.TextToken:
			if len(hidden) == 0 {
				text.Write(tokenizer.Text())
			}
		}
	}
}

func redactPublicDocumentation(text string) (string, error) {
	text = strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Cf, r) {
			return -1
		}
		if unicode.IsControl(r) {
			return ' '
		}
		if r == '<' || r == '>' {
			return ' '
		}
		return r
	}, text)
	text = documentationMarkdownLink.ReplaceAllString(text, "${1}")
	text = documentationMarkdownHeading.ReplaceAllString(text, "")
	text = strings.NewReplacer("```", "", "`", "", "**", "", "__", "").Replace(text)
	text = strings.Join(strings.Fields(text), " ")
	for _, rule := range documentationRedactions {
		text = rule.pattern.ReplaceAllString(text, rule.replacement)
	}
	if text == "" {
		return "", fmt.Errorf("%w: public documentation contains no usable text", ErrUnavailable)
	}
	if len(text) > 4096 {
		return "", ErrTooLarge
	}
	return text, nil
}
