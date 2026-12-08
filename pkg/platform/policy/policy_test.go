package policy

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func testConfig() Config {
	return Config{AllowedEngines: []string{"opentofu"}, AllowedModules: []string{"registry.example/redis/v1"}, MaxChanges: 3}
}

func testInput(actions string) Input {
	return Input{Engine: "opentofu", Module: "registry.example/redis/v1", Subject: "alice", Team: "payments", Namespace: "dev",
		Plan: json.RawMessage(`{"format_version":"1.2","resource_changes":[{"address":"redis.main","mode":"managed","change":{"actions":` + actions + `,"after":{"tags":{"owner":"payments"}}}}]}`)}
}

func TestDeclarativeRules(t *testing.T) {
	tests := []struct {
		name   string
		config func(*Config)
		input  func(*Input)
		allow  bool
	}{
		{"create", nil, nil, true},
		{"update", nil, func(in *Input) { *in = testInput(`["update"]`) }, true},
		{"delete denied", nil, func(in *Input) { *in = testInput(`["delete"]`) }, false},
		{"delete allowed", func(c *Config) { c.AllowDeletes = true }, func(in *Input) { *in = testInput(`["delete"]`) }, true},
		{"delete-create denied", nil, func(in *Input) { *in = testInput(`["delete","create"]`) }, false},
		{"create-delete denied", nil, func(in *Input) { *in = testInput(`["create","delete"]`) }, false},
		{"replacement allowed", func(c *Config) { c.AllowReplacements = true }, func(in *Input) { *in = testInput(`["delete","create"]`) }, true},
		{"delete permission not replacement", func(c *Config) { c.AllowDeletes = true }, func(in *Input) { *in = testInput(`["delete","create"]`) }, false},
		{"unknown action", nil, func(in *Input) { *in = testInput(`["forget"]`) }, false},
		{"unknown action sequence", nil, func(in *Input) { *in = testInput(`["update","create"]`) }, false},
		{"missing actions", nil, func(in *Input) { *in = testInput(`[]`) }, false},
		{"malformed actions", nil, func(in *Input) { *in = testInput(`"create"`) }, false},
		{"engine boundary", nil, func(in *Input) { in.Engine = "terraform" }, false},
		{"module boundary", nil, func(in *Input) { in.Module += "/other" }, false},
		{"identity required", nil, func(in *Input) { in.Subject = "" }, false},
		{"team required", nil, func(in *Input) { in.Team = "" }, false},
		{"namespace required", nil, func(in *Input) { in.Namespace = "" }, false},
		{"max changes", func(c *Config) { c.MaxChanges = 0 }, nil, false},
		{"required tags present", func(c *Config) { c.RequiredTags = map[string]string{"owner": "payments"} }, nil, true},
		{"required tags wrong", func(c *Config) { c.RequiredTags = map[string]string{"owner": "infra"} }, nil, false},
		{"required tags missing", func(c *Config) { c.RequiredTags = map[string]string{"environment": ""} }, nil, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := testConfig()
			if tt.config != nil {
				tt.config(&cfg)
			}
			in := testInput(`["create"]`)
			if tt.input != nil {
				tt.input(&in)
			}
			e, err := New(cfg)
			if err != nil {
				t.Fatal(err)
			}
			d, err := e.Evaluate(context.Background(), in)
			if d.Allowed != tt.allow || d.Allowed && err != nil {
				t.Fatalf("allowed=%v, want %v; reasons=%v err=%v", d.Allowed, tt.allow, d.Reasons, err)
			}
			if !d.Allowed && len(d.Reasons) == 0 {
				t.Fatal("denial omitted reasons")
			}
			if d.PlanDigest == "" || d.PolicyDigest != e.Digest() {
				t.Fatal("missing audit digests")
			}
		})
	}
}

func TestMalformedAndAmbiguousPlans(t *testing.T) {
	e, _ := New(testConfig())
	for _, raw := range []string{
		``,
		`null`,
		`{}`,
		`{"format_version":"1.2"}`,
		`{"format_version":"1.2","resource_changes":null}`,
		`{"format_version":"1.2","resource_changes":{}}`,
		`{"format_version":"1.2","resource_changes":[]} {}`,
		`{"format_version":"1.2","resource_changes":[],"resource_changes":[]}`,
		`{"format_version":"2.0","resource_changes":[]}`,
		`{"format_version":"1.2","resource_changes":[],"errored":true}`,
		`{"format_version":"1.2","resource_changes":[],"complete":false}`,
		`{"format_version":"1.2","resource_changes":[],"deferred_changes":[{}]}`,
		`{"format_version":"1.2","resource_changes":[],"output_changes":{"x":{"actions":["forget"]}}}`,
		`{"format_version":"1.2","resource_changes":[{}]}`,
		`{"format_version":"1.2","resource_changes":[{"address":"x","mode":"managed","change":{"actions":["create"]}}]}`,
		`{"format_version":"1.2","resource_changes":[{"address":"x","mode":"managed","change":{"actions":["create"],"after":1}}]}`,
		`{"format_version":"1.2","resource_changes":[{"address":"x","mode":"data","change":{"actions":["create"],"after":{}}}]}`,
	} {
		t.Run(raw, func(t *testing.T) {
			in := testInput(`["create"]`)
			in.Plan = json.RawMessage(raw)
			d, _ := e.Evaluate(context.Background(), in)
			if d.Allowed {
				t.Fatalf("malformed plan allowed: %s", raw)
			}
		})
	}
	in := testInput(`["create"]`)
	in.Plan = json.RawMessage(`{"format_version":"1.2","resource_changes":[]}`)
	if d, err := e.Evaluate(context.Background(), in); err != nil || !d.Allowed {
		t.Fatalf("explicit empty plan denied: %+v %v", d, err)
	}
}

func TestSavedNoOpPlanWithoutResourceChanges(t *testing.T) {
	const savedNoOp = `{
		"format_version":"1.2",
		"terraform_version":"1.10.5",
		"planned_values":{
			"outputs":{"endpoint":{"sensitive":false,"type":"string","value":"redis.internal"}},
			"root_module":{
				"resources":[{
					"address":"redis.main",
					"mode":"managed",
					"type":"redis",
					"name":"main",
					"provider_name":"registry.example/redis",
					"schema_version":0,
					"values":{"tags":{"owner":"payments"}}
				}]
			}
		},
		"output_changes":{
			"endpoint":{
				"actions":["no-op"],
				"before":"redis.internal",
				"after":"redis.internal",
				"after_unknown":false,
				"before_sensitive":false,
				"after_sensitive":false
			}
		},
		"applyable":false,
		"complete":true,
		"errored":false
	}`
	e, err := New(testConfig())
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name   string
		mutate func(map[string]any)
		allow  bool
	}{
		{"modern saved no-op", nil, true},
		{"legacy saved no-op", func(p map[string]any) {
			delete(p, "applyable")
			delete(p, "complete")
			delete(p, "errored")
		}, true},
		{"OpenTofu development version", func(p map[string]any) { p["terraform_version"] = "1.10.0-beta1" }, true},
		{"empty root module", func(p map[string]any) {
			p["planned_values"] = map[string]any{"root_module": map[string]any{}}
		}, true},
		{"missing format version", func(p map[string]any) { delete(p, "format_version") }, false},
		{"missing engine version", func(p map[string]any) { delete(p, "terraform_version") }, false},
		{"invalid engine version", func(p map[string]any) { p["terraform_version"] = "unknown" }, false},
		{"missing planned values", func(p map[string]any) { delete(p, "planned_values") }, false},
		{"null planned values", func(p map[string]any) { p["planned_values"] = nil }, false},
		{"array planned values", func(p map[string]any) { p["planned_values"] = []any{} }, false},
		{"missing root module", func(p map[string]any) { p["planned_values"] = map[string]any{} }, false},
		{"null root module", func(p map[string]any) {
			p["planned_values"] = map[string]any{"root_module": nil}
		}, false},
		{"array root module", func(p map[string]any) {
			p["planned_values"] = map[string]any{"root_module": []any{}}
		}, false},
		{"applyable contradicts no-op", func(p map[string]any) { p["applyable"] = true }, false},
		{"incomplete", func(p map[string]any) { p["complete"] = false }, false},
		{"errored", func(p map[string]any) { p["errored"] = true }, false},
		{"null status", func(p map[string]any) { p["complete"] = nil }, false},
		{"malformed status", func(p map[string]any) { p["applyable"] = "false" }, false},
		{"explicit null changes", func(p map[string]any) { p["resource_changes"] = nil }, false},
		{"changing output", func(p map[string]any) {
			p["output_changes"] = map[string]any{"endpoint": map[string]any{"actions": []string{"update"}}}
		}, false},
		{"unknown output action", func(p map[string]any) {
			p["output_changes"] = map[string]any{"endpoint": map[string]any{"actions": []string{"forget"}}}
		}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var plan map[string]any
			if err := json.Unmarshal([]byte(savedNoOp), &plan); err != nil {
				t.Fatal(err)
			}
			if tt.mutate != nil {
				tt.mutate(plan)
			}
			in := testInput(`["create"]`)
			in.Plan, err = json.Marshal(plan)
			if err != nil {
				t.Fatal(err)
			}
			d, err := e.Evaluate(context.Background(), in)
			if d.Allowed != tt.allow || d.Allowed && err != nil {
				t.Fatalf("allowed=%v, want %v; reasons=%v err=%v", d.Allowed, tt.allow, d.Reasons, err)
			}
		})
	}
}

func TestRequiredUnknownAndInheritedTags(t *testing.T) {
	cfg := testConfig()
	cfg.RequiredTags = map[string]string{"owner": "payments"}
	e, _ := New(cfg)
	for _, tt := range []struct {
		after, unknown string
		allowed        bool
	}{
		{`{"tags":{"owner":"payments"}}`, `{}`, true},
		{`{"tags_all":{"owner":"payments"},"tags":{}}`, `{}`, true},
		{`{"tags":{"owner":"payments"}}`, `{"tags":true}`, false},
		{`{"tags":{"owner":"payments"}}`, `{"tags_all":true}`, false},
		{`{"tags":{"owner":"payments"}}`, `{"tags":{"owner":true}}`, false},
		{`{"tags":{"owner":"payments"}}`, `{"tags":{"owner":false}}`, true},
		{`{"tags":{"owner":"payments"}}`, `{"tags":{"other":true}}`, true},
		{`{"tags":{"owner":"payments"}}`, `true`, false},
		{`{"tags":{"owner":null}}`, `{}`, false},
		{`{"tags_all":{},"tags":{"owner":"payments"}}`, `{}`, false},
	} {
		in := testInput(`["create"]`)
		in.Plan = json.RawMessage(`{"format_version":"1.2","resource_changes":[{"address":"x","mode":"managed","change":{"actions":["create"],"after":` + tt.after + `,"after_unknown":` + tt.unknown + `}}]}`)
		d, err := e.Evaluate(context.Background(), in)
		if d.Allowed != tt.allowed {
			t.Errorf("after=%s unknown=%s allowed=%v want=%v err=%v reasons=%v", tt.after, tt.unknown, d.Allowed, tt.allowed, err, d.Reasons)
		}
	}
}

func TestOPAErrorsDenyAndLocalRulesCannotBeOverridden(t *testing.T) {
	calls := 0
	status := http.StatusOK
	reply := `{"result":{"allow":true,"policy_digest":"revision-1"}}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.Method != "POST" || r.URL.Path != "/v1/data/infrakube/plan" {
			t.Error("unexpected OPA request")
		}
		var request struct {
			Input Input `json:"input"`
		}
		if json.NewDecoder(r.Body).Decode(&request) != nil || request.Input.Subject != "alice" || !json.Valid(request.Input.Plan) {
			t.Error("OPA input lost verified context or plan")
		}
		w.WriteHeader(status)
		w.Write([]byte(reply))
	}))
	cfg := testConfig()
	cfg.OPA = &OPAConfig{URL: server.URL + "/v1/data/infrakube/plan", PolicyDigest: "revision-1", AllowInsecureLoopback: true}
	e, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		reply string
		allow bool
	}{
		{reply, true},
		{`{"result":{"allow":false,"policy_digest":"revision-1","reasons":["maintenance"]}}`, false},
		{`{"result":{"allow":false,"policy_digest":"revision-1"}}`, false},
		{`{"result":true}`, false},
		{`{"result":{"allow":"true","policy_digest":"revision-1"}}`, false},
		{`{"result":{"allow":true}}`, false},
		{`{"result":{"allow":true,"policy_digest":"revision-2"}}`, false},
		{`{"result":{"policy_digest":"revision-1"}}`, false},
		{`{"result":{"allow":true,"allow":false,"policy_digest":"revision-1"}}`, false},
		{`{"result":{"allow":true,"policy_digest":"revision-1","reasons":["denied"]}}`, false},
		{`{}`, false},
		{`not JSON`, false},
	} {
		reply = tt.reply
		d, err := e.Evaluate(context.Background(), testInput(`["create"]`))
		if d.Allowed != tt.allow || d.Allowed && err != nil {
			t.Errorf("OPA %s allowed=%v want=%v err=%v", reply, d.Allowed, tt.allow, err)
		}
	}
	before := calls
	reply = `{"result":{"allow":true,"policy_digest":"revision-1"}}`
	if d, _ := e.Evaluate(context.Background(), testInput(`["delete"]`)); d.Allowed || calls != before {
		t.Fatal("OPA overrode local deny")
	}
	status = 500
	if d, err := e.Evaluate(context.Background(), testInput(`["create"]`)); d.Allowed || err == nil {
		t.Fatal("OPA HTTP error did not fail closed")
	}
	server.Close()
	if d, err := e.Evaluate(context.Background(), testInput(`["create"]`)); d.Allowed || err == nil {
		t.Fatal("OPA network failure did not fail closed")
	}
}

func TestDigestStableAndConfigurationFrozen(t *testing.T) {
	cfg := testConfig()
	cfg.AllowedEngines = []string{"terraform", "opentofu"}
	cfg.RequiredTags = map[string]string{"owner": "payments"}
	e, _ := New(cfg)
	cfg.AllowedEngines[0], cfg.AllowedEngines[1] = cfg.AllowedEngines[1], cfg.AllowedEngines[0]
	other, _ := New(cfg)
	if e.Digest() != other.Digest() {
		t.Fatal("allowlist order changed policy digest")
	}
	cfg.RequiredTags["owner"] = "attacker"
	cfg.AllowedModules[0] = "attacker"
	d, err := e.Evaluate(context.Background(), testInput(`["create"]`))
	if err != nil || !d.Allowed {
		t.Fatal("caller mutated frozen configuration")
	}
	changed, _ := New(cfg)
	if e.Digest() == changed.Digest() {
		t.Fatal("policy change did not change digest")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if d, err := e.Evaluate(ctx, testInput(`["create"]`)); d.Allowed || err == nil {
		t.Fatal("canceled evaluation allowed")
	}
}

func TestConfigurationRejectsUnsafeRules(t *testing.T) {
	for _, mutate := range []func(*Config){
		func(c *Config) { c.AllowedEngines = nil },
		func(c *Config) { c.AllowedModules = nil },
		func(c *Config) { c.AllowedModules = []string{"*"} },
		func(c *Config) { c.MaxChanges = -1 },
		func(c *Config) {
			c.OPA = &OPAConfig{URL: "http://example.com/v1/data/p", PolicyDigest: "x", AllowInsecureLoopback: true}
		},
		func(c *Config) { c.OPA = &OPAConfig{URL: "https://example.com/v1/data/p"} },
	} {
		cfg := testConfig()
		mutate(&cfg)
		if _, err := New(cfg); err == nil {
			t.Fatal("unsafe configuration accepted")
		}
	}
	if err := uniqueJSON([]byte(`{"x":"` + strings.Repeat("a", 16) + `"}`)); err != nil {
		t.Fatal(err)
	}
}
