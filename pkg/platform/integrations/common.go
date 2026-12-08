// Package integrations contains optional, administrator-configured metrics and
// advisory AI clients. Request objects cannot select endpoints, models or queries.
package integrations

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"
)

var (
	ErrDisabled    = errors.New("integration disabled by administrator")
	ErrUnavailable = errors.New("integration unavailable")
	ErrInvalid     = errors.New("invalid integration request or configuration")
	ErrTooLarge    = errors.New("integration size limit exceeded")
	ErrStale       = errors.New("metrics are stale")
)

// SecretRef resolves only administrator-selected environment variables or files.
// Exactly one field must be set. Secret values are never included in errors.
type SecretRef struct {
	Env  string
	File string
}

func (s SecretRef) read(required bool) (string, error) {
	if s.Env == "" && s.File == "" && !required {
		return "", nil
	}
	if (s.Env == "") == (s.File == "") {
		return "", fmt.Errorf("%w: select one secret reference", ErrInvalid)
	}
	var value string
	if s.Env != "" {
		value = os.Getenv(s.Env)
	} else {
		f, err := os.Open(s.File)
		if err != nil {
			return "", fmt.Errorf("%w: credential file inaccessible", ErrUnavailable)
		}
		defer f.Close()
		b, err := io.ReadAll(io.LimitReader(f, 8193))
		if err != nil || len(b) > 8192 {
			return "", fmt.Errorf("%w: credential file unreadable or oversized", ErrUnavailable)
		}
		value = string(b)
	}
	value = strings.TrimSpace(value)
	if value == "" || len(value) > 8192 || strings.ContainsAny(value, "\r\n\x00") {
		return "", fmt.Errorf("%w: credential missing or invalid", ErrUnavailable)
	}
	return value, nil
}

// Scope uses immutable core-authorized identities, not arbitrary label values.
type Scope struct {
	Stack       string `json:"stack"`
	Team        string `json:"team"`
	Environment string `json:"environment"`
}

var identity = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}$`)

func (s Scope) valid() bool {
	return identity.MatchString(s.Stack) && identity.MatchString(s.Team) && identity.MatchString(s.Environment)
}

// Config must be constructed by trusted server configuration, never request JSON.
type Config struct {
	Metrics  MetricsConfig
	AI       AIConfig
	Research ResearchConfig
}

type Client struct {
	metrics  *metricsClient
	ai       *aiClient
	research *researchClient
}

func New(cfg Config) (*Client, error) {
	m, err := newMetrics(cfg.Metrics)
	if err != nil {
		return nil, err
	}
	a, err := newAI(cfg.AI)
	if err != nil {
		return nil, err
	}
	r, err := newResearch(cfg.Research)
	if err != nil {
		return nil, err
	}
	return &Client{metrics: m, ai: a, research: r}, nil
}

func endpoint(raw string, localHTTP bool) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" {
		return nil, fmt.Errorf("%w: invalid administrator endpoint", ErrInvalid)
	}
	if u.Scheme != "https" {
		ip := net.ParseIP(u.Hostname())
		if u.Scheme != "http" || !localHTTP || ip == nil || !ip.IsLoopback() {
			return nil, fmt.Errorf("%w: HTTPS required (local HTTP requires a loopback IP and explicit opt-in)", ErrInvalid)
		}
	}
	return u, nil
}

func httpClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			DialContext:           (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
			ForceAttemptHTTP2:     true,
			MaxIdleConns:          16,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   5 * time.Second,
			ResponseHeaderTimeout: timeout,
			ExpectContinueTimeout: time.Second,
		},
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return errors.New("integration redirects forbidden")
		},
	}
}

func timeoutOrDefault(t time.Duration) (time.Duration, error) {
	if t == 0 {
		t = 20 * time.Second
	}
	if t < time.Millisecond || t > time.Minute {
		return 0, fmt.Errorf("%w: timeout must be between 1ms and 1m", ErrInvalid)
	}
	return t, nil
}

func doJSON(ctx context.Context, client *http.Client, req *http.Request, max int64, out any) error {
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// url.Error includes the URL; neither it nor provider bodies are safe.
		return fmt.Errorf("%w: provider transport failed", ErrUnavailable)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("%w: provider HTTP status %d", ErrUnavailable, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, max+1))
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("%w: provider response read failed", ErrUnavailable)
	}
	if int64(len(body)) > max {
		return ErrTooLarge
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("%w: malformed provider response", ErrUnavailable)
	}
	return nil
}
