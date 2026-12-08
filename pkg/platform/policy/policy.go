// Package policy evaluates server-owned plan rules before any plan can execute.
package policy

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"
)

type Config struct {
	AllowedEngines    []string          `json:"allowedEngines"`
	AllowedModules    []string          `json:"allowedModules"`
	AllowDeletes      bool              `json:"allowDeletes"`
	AllowReplacements bool              `json:"allowReplacements"`
	MaxChanges        int               `json:"maxChanges"`
	RequiredTags      map[string]string `json:"requiredTags,omitempty"`
	OPA               *OPAConfig        `json:"opa,omitempty"`
}

// OPAConfig targets an OPA Data API document returning {"allow":bool,
// "reasons":[]string,"policy_digest":string}. PolicyDigest pins the
// administrator's OPA policy revision; missing or mismatched revisions deny.
type OPAConfig struct {
	URL                   string       `json:"url"`
	PolicyDigest          string       `json:"policyDigest"`
	AllowInsecureLoopback bool         `json:"allowInsecureLoopback,omitempty"`
	HTTPClient            *http.Client `json:"-"`
}

// Input must be assembled by the server from its stored plan and verified
// identity, never from client-provided approval or policy decisions.
type Input struct {
	Plan      json.RawMessage `json:"plan"`
	Engine    string          `json:"engine"`
	Module    string          `json:"module"`
	Subject   string          `json:"subject"`
	Team      string          `json:"team"`
	Namespace string          `json:"namespace"`
}

type Decision struct {
	Allowed      bool     `json:"allowed"`
	Reasons      []string `json:"reasons,omitempty"`
	PolicyDigest string   `json:"policyDigest"`
	PlanDigest   string   `json:"planDigest"`
}

type Evaluator struct {
	config Config
	digest string
	client *http.Client
}

func New(cfg Config) (*Evaluator, error) {
	if len(cfg.AllowedEngines) == 0 || len(cfg.AllowedModules) == 0 || cfg.MaxChanges < 0 {
		return nil, errors.New("explicit engine/module allowlists and nonnegative max changes are required")
	}
	cfg.AllowedEngines = append([]string(nil), cfg.AllowedEngines...)
	cfg.AllowedModules = append([]string(nil), cfg.AllowedModules...)
	for _, list := range [][]string{cfg.AllowedEngines, cfg.AllowedModules} {
		for _, value := range list {
			if strings.TrimSpace(value) == "" || value == "*" {
				return nil, errors.New("allowlists require exact, nonempty values, not wildcards")
			}
		}
		sort.Strings(list)
	}
	tags := make(map[string]string, len(cfg.RequiredTags))
	for key, value := range cfg.RequiredTags {
		if key == "" {
			return nil, errors.New("required tag names must not be empty")
		}
		tags[key] = value
	}
	cfg.RequiredTags = tags
	client := &http.Client{Timeout: 5 * time.Second}
	if cfg.OPA != nil {
		opa := *cfg.OPA
		cfg.OPA = &opa
		u, err := url.Parse(opa.URL)
		if err != nil || u.Host == "" || u.User != nil || u.Fragment != "" || u.RawQuery != "" || !strings.HasPrefix(u.Path, "/v1/data/") || opa.PolicyDigest == "" {
			return nil, errors.New("OPA requires a data API URL and policy digest")
		}
		if u.Scheme != "https" && !(opa.AllowInsecureLoopback && u.Scheme == "http" && (u.Hostname() == "localhost" || u.Hostname() == "127.0.0.1" || u.Hostname() == "::1")) {
			return nil, errors.New("OPA requires HTTPS outside explicit loopback development mode")
		}
		if opa.HTTPClient != nil {
			copyClient := *opa.HTTPClient
			client = &copyClient
		}
		if client.Timeout == 0 || client.Timeout > 30*time.Second {
			client.Timeout = 5 * time.Second
		}
		client.CheckRedirect = func(*http.Request, []*http.Request) error {
			return errors.New("OPA redirects are forbidden")
		}
	}
	raw, err := json.Marshal(cfg)
	if err != nil {
		return nil, err
	}
	return &Evaluator{config: cfg, digest: hash(raw), client: client}, nil
}

func hash(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func (e *Evaluator) Digest() string { return e.digest }

const maxPlanBytes = 16 << 20

// Evaluate combines declarative rules AND OPA. Errors always accompany a denied
// decision; callers must require both err == nil and decision.Allowed.
func (e *Evaluator) Evaluate(ctx context.Context, in Input) (Decision, error) {
	d := Decision{PolicyDigest: e.digest, PlanDigest: hash(in.Plan)}
	deny := func(reason string) { d.Reasons = append(d.Reasons, reason) }
	if err := ctx.Err(); err != nil {
		deny("evaluation canceled")
		return d, err
	}
	if !member(e.config.AllowedEngines, in.Engine) {
		deny("engine is not allowed")
	}
	if !member(e.config.AllowedModules, in.Module) {
		deny("module is not allowed")
	}
	if in.Subject == "" || in.Team == "" || in.Namespace == "" {
		deny("verified subject, team, and namespace are required")
	}
	if len(in.Plan) == 0 || len(in.Plan) > maxPlanBytes {
		deny("plan is empty or too large")
		return d, errors.New("invalid plan size")
	}
	changes, err := parsePlan(in.Plan)
	if err != nil {
		deny("invalid plan: " + err.Error())
		return d, err
	}
	count := 0
	for _, r := range changes {
		kind, err := actionKind(r.Change.Actions)
		if err != nil {
			deny(r.Address + ": " + err.Error())
			continue
		}
		if kind == "noop" || kind == "read" {
			continue
		}
		count++
		if kind == "delete" && !e.config.AllowDeletes {
			deny(r.Address + ": deletes are forbidden")
		}
		if kind == "replace" && !e.config.AllowReplacements {
			deny(r.Address + ": replacements are forbidden")
		}
		if r.Mode == "managed" && kind != "delete" {
			if err := checkTags(r.Change.After, r.Change.AfterUnknown, e.config.RequiredTags); err != nil {
				deny(r.Address + ": " + err.Error())
			}
		}
	}
	if count > e.config.MaxChanges {
		deny(fmt.Sprintf("plan has %d changes, maximum is %d", count, e.config.MaxChanges))
	}
	if len(d.Reasons) != 0 {
		return d, nil
	}
	if e.config.OPA != nil {
		reasons, err := e.evaluateOPA(ctx, in)
		if err != nil {
			deny("OPA evaluation failed")
			return d, err
		}
		if len(reasons) != 0 {
			d.Reasons = reasons
			return d, nil
		}
	}
	d.Allowed = true
	return d, nil
}

func member(values []string, value string) bool {
	for _, v := range values {
		if v == value {
			return true
		}
	}
	return false
}

type resourceChange struct {
	Address string `json:"address"`
	Mode    string `json:"mode"`
	Change  struct {
		Actions      []string        `json:"actions"`
		After        json.RawMessage `json:"after"`
		AfterUnknown json.RawMessage `json:"after_unknown"`
	} `json:"change"`
}

type planFlag struct {
	present bool
	value   bool
}

func (f *planFlag) UnmarshalJSON(raw []byte) error {
	switch string(bytes.TrimSpace(raw)) {
	case "true":
		f.present, f.value = true, true
	case "false":
		f.present, f.value = true, false
	default:
		return errors.New("plan status flags must be booleans")
	}
	return nil
}

var engineVersion = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+(?:-[0-9A-Za-z.-]+)?(?:\+[0-9A-Za-z.-]+)?$`)

func parsePlan(raw []byte) ([]resourceChange, error) {
	if err := uniqueJSON(raw); err != nil {
		return nil, err
	}
	var plan struct {
		FormatVersion   string                     `json:"format_version"`
		EngineVersion   string                     `json:"terraform_version"`
		PlannedValues   json.RawMessage            `json:"planned_values"`
		ResourceChanges json.RawMessage            `json:"resource_changes"`
		OutputChanges   map[string]json.RawMessage `json:"output_changes"`
		Errored         planFlag                   `json:"errored"`
		Complete        planFlag                   `json:"complete"`
		Applyable       planFlag                   `json:"applyable"`
		Deferred        []json.RawMessage          `json:"deferred_changes"`
	}
	if err := json.Unmarshal(raw, &plan); err != nil {
		return nil, err
	}
	if plan.FormatVersion != "1.0" && plan.FormatVersion != "1.1" && plan.FormatVersion != "1.2" {
		return nil, errors.New("unsupported or missing plan format_version")
	}
	if plan.Errored.value || plan.Complete.present && !plan.Complete.value || len(plan.Deferred) != 0 {
		return nil, errors.New("errored, incomplete or deferred plans are forbidden")
	}
	omittedChanges := len(plan.ResourceChanges) == 0
	var changes []resourceChange
	if omittedChanges {
		// Terraform and OpenTofu omit resource_changes on saved no-op plans.
		// Require their structured planned-values shape instead of interpreting
		// an arbitrary object or a truncated changing plan as an empty plan.
		var values struct {
			Root json.RawMessage `json:"root_module"`
		}
		var root map[string]json.RawMessage
		if !engineVersion.MatchString(plan.EngineVersion) || json.Unmarshal(plan.PlannedValues, &values) != nil || json.Unmarshal(values.Root, &root) != nil || root == nil || plan.Applyable.value {
			return nil, errors.New("omitted resource_changes requires a structured no-op saved plan")
		}
	} else {
		if bytes.Equal(bytes.TrimSpace(plan.ResourceChanges), []byte("null")) {
			return nil, errors.New("resource_changes must not be null")
		}
		if err := json.Unmarshal(plan.ResourceChanges, &changes); err != nil {
			return nil, err
		}
	}
	seen := make(map[string]bool)
	for _, change := range changes {
		if change.Address == "" || seen[change.Address] || change.Mode != "managed" && change.Mode != "data" {
			return nil, errors.New("invalid or duplicate resource address or mode")
		}
		seen[change.Address] = true
		kind, err := actionKind(change.Change.Actions)
		if err != nil {
			return nil, err
		}
		if change.Mode == "data" && kind != "read" && kind != "noop" {
			return nil, errors.New("invalid data resource action")
		}
		if kind != "delete" {
			var attrs map[string]json.RawMessage
			if json.Unmarshal(change.Change.After, &attrs) != nil || attrs == nil {
				return nil, errors.New("resource after value must be an object")
			}
		}
	}
	for _, raw := range plan.OutputChanges {
		var output struct {
			Actions []string `json:"actions"`
		}
		if json.Unmarshal(raw, &output) != nil {
			return nil, errors.New("malformed output change")
		}
		kind, err := actionKind(output.Actions)
		if err != nil {
			return nil, err
		}
		if omittedChanges && kind != "noop" {
			return nil, errors.New("omitted resource_changes cannot represent changing outputs")
		}
	}
	return changes, nil
}

func actionKind(actions []string) (string, error) {
	if len(actions) == 1 {
		switch actions[0] {
		case "no-op":
			return "noop", nil
		case "create", "read", "update", "delete":
			return actions[0], nil
		}
	}
	if len(actions) == 2 && (actions[0] == "delete" && actions[1] == "create" || actions[0] == "create" && actions[1] == "delete") {
		return "replace", nil
	}
	return "", errors.New("unknown or malformed Terraform actions")
}

func checkTags(after, unknown json.RawMessage, required map[string]string) error {
	if len(required) == 0 {
		return nil
	}
	var values map[string]json.RawMessage
	if json.Unmarshal(after, &values) != nil || values == nil {
		return errors.New("resource attributes must be an object")
	}
	var unknowns map[string]json.RawMessage
	if len(unknown) != 0 && string(unknown) != "null" {
		if json.Unmarshal(unknown, &unknowns) != nil {
			return errors.New("malformed unknown resource attributes")
		}
	}
	attribute := "tags"
	_, afterHasAll := values["tags_all"]
	_, unknownHasAll := unknowns["tags_all"]
	if afterHasAll || unknownHasAll {
		attribute = "tags_all"
	}
	var tags map[string]string
	if json.Unmarshal(values[attribute], &tags) != nil || tags == nil {
		return errors.New("required tags are missing or unknown")
	}
	u := bytes.TrimSpace(unknowns[attribute])
	if bytes.Equal(u, []byte("true")) {
		return errors.New("required tags are unknown")
	}
	var unknownTags map[string]json.RawMessage
	if len(u) != 0 && string(u) != "false" && string(u) != "null" && json.Unmarshal(u, &unknownTags) != nil {
		return errors.New("malformed unknown tags")
	}
	for key, value := range required {
		if actual, ok := tags[key]; !ok || actual == "" || value != "" && actual != value {
			return fmt.Errorf("required tag %q is missing or incorrect", key)
		}
		if unknown, ok := unknownTags[key]; ok && string(bytes.TrimSpace(unknown)) != "false" {
			return fmt.Errorf("required tag %q is unknown", key)
		}
	}
	return nil
}

func (e *Evaluator) evaluateOPA(ctx context.Context, in Input) ([]string, error) {
	body, err := json.Marshal(struct {
		Input Input `json:"input"`
	}{in})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.config.OPA.URL, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := e.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("OPA returned status %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, (1<<20)+1))
	if err != nil || len(raw) > 1<<20 {
		return nil, errors.New("invalid OPA response size")
	}
	if err := uniqueJSON(raw); err != nil {
		return nil, err
	}
	var envelope struct {
		Result *struct {
			Allow        *bool    `json:"allow"`
			Reasons      []string `json:"reasons"`
			PolicyDigest string   `json:"policy_digest"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return nil, err
	}
	if envelope.Result == nil || envelope.Result.Allow == nil || envelope.Result.PolicyDigest != e.config.OPA.PolicyDigest {
		return nil, errors.New("missing or unpinned OPA policy decision")
	}
	if !*envelope.Result.Allow {
		reasons := envelope.Result.Reasons
		if len(reasons) == 0 {
			reasons = []string{"OPA denied the plan"}
		}
		return reasons, nil
	}
	if len(envelope.Result.Reasons) != 0 {
		return nil, errors.New("contradictory OPA decision")
	}
	return nil, nil
}

// Reject ambiguous JSON rather than letting duplicate object keys silently
// override the bytes that a reviewer or a second policy engine inspected.
func uniqueJSON(raw []byte) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var value func(int) error
	value = func(depth int) error {
		if depth > 128 {
			return errors.New("JSON nesting exceeds policy limit")
		}
		t, err := dec.Token()
		if err != nil {
			return err
		}
		d, ok := t.(json.Delim)
		if !ok {
			return nil
		}
		switch d {
		case '{':
			keys := make(map[string]bool)
			for dec.More() {
				t, err := dec.Token()
				if err != nil {
					return err
				}
				key, ok := t.(string)
				if !ok || keys[key] {
					return errors.New("duplicate or invalid JSON object key")
				}
				keys[key] = true
				if err := value(depth + 1); err != nil {
					return err
				}
			}
		case '[':
			for dec.More() {
				if err := value(depth + 1); err != nil {
					return err
				}
			}
		default:
			return errors.New("unexpected JSON delimiter")
		}
		_, err = dec.Token()
		return err
	}
	if err := value(0); err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		return errors.New("trailing JSON data")
	}
	return nil
}
