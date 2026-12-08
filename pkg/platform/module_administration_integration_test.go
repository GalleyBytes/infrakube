package platform

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/galleybytes/infrakube/pkg/platform/access"
	"github.com/galleybytes/infrakube/pkg/platform/policy"
)

func moduleSettingsRequest(t *testing.T, a *Administration, actor Actor, settings ModuleSettings, globalRevision int64) *ModuleAdministrationView {
	t.Helper()
	response := administrationRequest(t, administrationServer(a, actor), http.MethodPut, "/api/v1/modules/cache/settings",
		struct {
			ModuleSettings
			GlobalRevision int64 `json:"globalRevision"`
		}{settings, globalRevision})
	if response.Code != http.StatusOK {
		t.Fatal("module settings save failed", response.Code, response.Body.String())
	}
	var result ModuleAdministrationView
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	return &result
}

func TestModulePolicyDelegationIsScopedVersionedPersistentAndAudited(t *testing.T) {
	a, _, stack := administrationFixture(t)
	ctx := context.Background()
	admin := administrationActor("admin", "platform-admins")
	owner := administrationActor("owner", "cache-owners")
	editor := administrationActor("editor", "cache-editors")
	settings := moduleSettingsRequest(t, a, admin, ModuleSettings{
		OwnerGroups: []string{"cache-owners"}, EditorGroups: []string{"cache-editors"},
	}, 1)
	if !settings.Capabilities.ManagePermissions || settings.Revision != 1 || settings.GlobalRevision != 1 {
		t.Fatal("wrong module permissions or revision", settings)
	}
	for _, test := range []struct {
		actor Actor
		edit  bool
		own   bool
	}{
		{admin, true, true}, {owner, true, true}, {editor, true, false},
		{administrationActor("scoped-admin", "team-admins"), false, false},
		{administrationActor("operator", "operators"), false, false},
		{administrationActor("wrong-case", "Cache-owners"), false, false},
		{Actor{Subject: "expired", Groups: []string{"cache-owners"}, ExpiresAt: time.Now().Add(-time.Minute)}, false, false},
	} {
		t.Run(test.actor.Subject, func(t *testing.T) {
			server := administrationServer(a, test.actor)
			response := administrationRequest(t, server, http.MethodGet, "/api/v1/modules/cache", nil)
			var detail ModuleDetails
			if err := json.Unmarshal(response.Body.Bytes(), &detail); err != nil || detail.Capabilities.ConfigurePolicy != test.edit ||
				detail.Capabilities.ManagePermissions != test.own || strings.Contains(response.Body.String(), "cache-owners") {
				t.Fatal("module details exposed incorrect permissions or group lists", response.Code, response.Body.String(), err)
			}
			response = administrationRequest(t, server, http.MethodGet, "/api/v1/modules/cache/settings", nil)
			want := http.StatusForbidden
			if test.edit {
				want = http.StatusOK
			}
			if response.Code != want {
				t.Fatal("incorrect module settings visibility", response.Code, response.Body.String())
			}
		})
	}
	local := policy.Config{AllowedEngines: []string{"tofu"}, AllowedModules: []string{"cache"}, MaxChanges: 3}
	settings.PlanPolicy = &local
	settings = moduleSettingsRequest(t, a, editor, settings.ModuleSettings, settings.GlobalRevision)
	if settings.Capabilities.ManagePermissions || !settings.Capabilities.ConfigurePolicy {
		t.Fatal("editor was promoted")
	}
	escalated := settings.ModuleSettings
	escalated.OwnerGroups = []string{"cache-editors"}
	if _, err := a.UpdateModule(ctx, actorPrincipal(editor), "cache", settings.GlobalRevision, escalated); !errors.Is(err, access.ErrForbidden) {
		t.Fatal("editor changed owner permissions", err)
	}
	for _, path := range []string{"/api/v1/admin/settings", "/api/v1/stacks/" + stack.ID} {
		if response := administrationRequest(t, administrationServer(a, owner), http.MethodGet, path, nil); response.Code != http.StatusForbidden && response.Code != http.StatusNotFound {
			t.Fatal("module ownership granted global or stack privileges", path, response.Code)
		}
	}
	stale := settings.ModuleSettings
	settings.EditorGroups = []string{"new-editors"}
	settings = moduleSettingsRequest(t, a, owner, settings.ModuleSettings, settings.GlobalRevision)
	if _, err := a.UpdateModule(ctx, actorPrincipal(editor), "cache", settings.GlobalRevision, stale); err == nil {
		t.Fatal("revoked editor saved using stale authority")
	}
	if _, err := a.UpdateModule(ctx, actorPrincipal(owner), "cache", settings.GlobalRevision, stale); !errors.Is(err, ErrConflict) {
		t.Fatal("stale module revision overwrote settings", err)
	}
	if _, err := a.UpdateModule(ctx, actorPrincipal(owner), "cache", settings.GlobalRevision+1, settings.ModuleSettings); !errors.Is(err, ErrConflict) {
		t.Fatal("stale global boundary overwrote settings", err)
	}
	if err := a.Initialize(ctx); err != nil {
		t.Fatal(err)
	}
	persisted, err := a.Load(ctx)
	if err != nil || persisted.Revision != 1 || persisted.moduleSettings["cache"].Revision != settings.Revision ||
		persisted.moduleSettings["cache"].UpdatedBy != owner.Subject {
		t.Fatal("migration overwrote settings or module update changed global revision", err)
	}
	var count int
	if err := a.Store.db.QueryRow(`SELECT count(*) FROM platform_audit WHERE document->>'action'='module.configure' AND (document->>'detail')::jsonb->>'module'='cache'`).Scan(&count); err != nil || count != 3 {
		t.Fatal("module changes lacked structured audit", count, err)
	}
	response := administrationRequest(t, administrationServer(a, owner), http.MethodGet, "/api/v1/audit?limit=25&offset=0", nil)
	if response.Code != http.StatusForbidden {
		t.Fatal("ownership exposed global audit evidence", response.Code)
	}
	a.Config.Modules["queue"] = a.Config.Modules["cache"]
	if err := a.Initialize(ctx); err != nil {
		t.Fatal(err)
	}
	response = administrationRequest(t, administrationServer(a, owner), http.MethodGet, "/api/v1/modules/queue/settings", nil)
	if response.Code != http.StatusForbidden {
		t.Fatal("module ownership crossed into another module", response.Code)
	}
}

func TestSchedulerUsesThePolicyOfEachModule(t *testing.T) {
	a, executor, stack := administrationFixture(t)
	ctx := context.Background()
	a.Config.Modules["queue"] = a.Config.Modules["cache"]
	if err := a.Initialize(ctx); err != nil {
		t.Fatal(err)
	}
	document, err := a.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	admin := administrationActor("admin", "platform-admins")
	document.PlanPolicy.AllowedModules = []string{"cache", "queue"}
	document, err = a.Update(ctx, actorPrincipal(admin), document.AdministrationSettings)
	if err != nil {
		t.Fatal(err)
	}
	document, err = a.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	other := stack
	other.ID, other.Name, other.Module, other.Namespace = "queue", "queue", "queue", "dev-team"
	other.Environment = "staging"
	other, err = a.Store.PutStack(ctx, other, "admin")
	if err != nil {
		t.Fatal(err)
	}
	run := planFixture(t, executor, stack)
	otherRun := planFixture(t, executor, other)
	settings := document.moduleSettings["cache"].ModuleSettings
	settings.PlanPolicy = &policy.Config{AllowedEngines: []string{"tofu"}, AllowedModules: []string{"cache"}, MaxChanges: 1}
	moduleSettingsRequest(t, a, admin, settings, document.Revision)
	seen := map[string]bool{}
	scheduler := Scheduler{Store: a.Store, Config: a.Config, CurrentPolicyDigest: func(ctx context.Context, module string) (string, error) {
		seen[module] = true
		document, err := a.Load(ctx)
		if err != nil {
			return "", err
		}
		return a.PolicyDigest(document, module)
	}}
	if err := scheduler.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		run    Run
		status string
	}{{run, "Stale"}, {otherRun, "AwaitingApproval"}} {
		current, err := a.Store.Run(ctx, test.run.ID)
		if err != nil || current.Status != test.status {
			t.Fatal("scheduler used another module's policy", current.Status, err)
		}
	}
	if !seen["cache"] || !seen["queue"] {
		t.Fatal("scheduler did not request each module policy")
	}
}

func TestModulePermissionChangeRevokesOnlyAuthorityNotPlanPolicy(t *testing.T) {
	a, executor, stack := administrationFixture(t)
	run := planFixture(t, executor, stack)
	admin := administrationActor("alice", "platform-admins")
	if response := decideFixture(administrationServer(a, admin), run, "approve", run.PlanDigest); response.Code != http.StatusOK {
		t.Fatal(response.Code, response.Body.String())
	}

	var grant ApprovalGrant
	raw, err := a.Store.Artifact(context.Background(), run.ID, "approval-grant")
	if err != nil || json.Unmarshal(raw, &grant) != nil {
		t.Fatal(err)
	}
	moduleSettingsRequest(t, a, admin, ModuleSettings{OwnerGroups: []string{"new-owner"}}, 1)
	document, err := a.Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	currentDigest, err := a.PolicyDigest(document, stack.Module)
	if err != nil || currentDigest != run.PolicyDigest {
		t.Fatal("permission-only edit changed plan rules", err)
	}
	if err := a.AuthorizeApproval(context.Background(), grant, run, stack); err == nil {
		t.Fatal("worker accepted approval sealed before module permission change")
	}
}

func TestLocalModulePolicyCannotRelaxGlobalEnginesLimitsTagsOrOPA(t *testing.T) {
	a, _, stack := administrationFixture(t)
	ctx := context.Background()
	admin := administrationActor("admin", "platform-admins")
	module := a.Config.Modules["cache"]
	module.Engines = []string{"tofu", "terraform"}
	a.Config.Modules["cache"] = module
	moduleSettingsRequest(t, a, admin, ModuleSettings{PlanPolicy: &policy.Config{
		AllowedEngines: []string{"tofu", "terraform"}, AllowedModules: []string{"cache"},
		AllowDeletes: true, AllowReplacements: true, MaxChanges: 100,
	}}, 1)
	plan := json.RawMessage(`{"format_version":"1.2","resource_changes":[{"address":"cache.example","mode":"managed","change":{"actions":["update"],"before":{},"after":{}}}]}`)
	check, err := a.Check(ctx, stack, plan)
	if err != nil || !check.Allowed {
		t.Fatal("baseline plan should be allowed", check, err)
	}
	for _, test := range []struct {
		name   string
		change func(*AdministrationSnapshot, *Stack)
	}{
		{"engine", func(_ *AdministrationSnapshot, s *Stack) { s.Engine = "terraform" }},
		{"change limit", func(d *AdministrationSnapshot, _ *Stack) { d.PlanPolicy.MaxChanges = 0 }},
		{"required tags", func(d *AdministrationSnapshot, _ *Stack) {
			d.PlanPolicy.MaxChanges = 10
			d.PlanPolicy.RequiredTags = map[string]string{"owner": "platform"}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			document, err := a.Load(ctx)
			if err != nil {
				t.Fatal(err)
			}
			current := stack
			test.change(document, &current)
			if _, err := a.Update(ctx, actorPrincipal(admin), document.AdministrationSettings); err != nil {
				t.Fatal(err)
			}
			result, err := a.Check(ctx, current, plan)
			if err != nil || result.Allowed {
				t.Fatal("local policy bypassed global safeguard", result, err)
			}
		})
	}
	document, err := a.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	document.PlanPolicy.RequiredTags = nil
	if _, err := a.Update(ctx, actorPrincipal(admin), document.AdministrationSettings); err != nil {
		t.Fatal(err)
	}
	opa := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"result": map[string]any{
			"allow": false, "reasons": []string{"external rejection"}, "policy_digest": "global-external",
		}})
	}))
	defer opa.Close()
	a.PlanPolicy.OPA = &policy.OPAConfig{URL: opa.URL + "/v1/data/infrakube/allow", PolicyDigest: "global-external", AllowInsecureLoopback: true}
	check, err = a.Check(ctx, stack, plan)
	if err != nil || check.Allowed || !strings.Contains(strings.Join(check.Findings, " "), "external rejection") {
		t.Fatal("local policy bypassed global OPA", check, err)
	}
}

func TestModuleSafeguardsAreAdditiveAndModuleApprovalRevocationIsIsolated(t *testing.T) {
	a, executor, stack := administrationFixture(t)
	ctx := context.Background()
	admin := administrationActor("alice", "platform-admins")
	a.Config.Modules["queue"] = a.Config.Modules["cache"]
	if err := a.Initialize(ctx); err != nil {
		t.Fatal(err)
	}
	global, err := a.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	global.PlanPolicy.AllowedModules = []string{"cache", "queue"}
	global, err = a.Update(ctx, actorPrincipal(admin), global.AdministrationSettings)
	if err != nil {
		t.Fatal(err)
	}
	global, err = a.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	other := stack
	other.ID, other.Name, other.Module, other.Namespace = "queue", "queue", "queue", "dev-team"
	other.Environment = "staging"
	other, err = a.Store.PutStack(ctx, other, "admin")
	if err != nil {
		t.Fatal(err)
	}
	run := planFixture(t, executor, stack)
	otherRun := planFixture(t, executor, other)
	server := administrationServer(a, admin)
	for _, planned := range []Run{run, otherRun} {
		if response := decideFixture(server, planned, "approve", planned.PlanDigest); response.Code != http.StatusOK {
			t.Fatal("approval failed", response.Code, response.Body.String())
		}
	}
	var grant ApprovalGrant
	raw, err := a.Store.Artifact(ctx, otherRun.ID, "approval-grant")
	if err != nil || json.Unmarshal(raw, &grant) != nil {
		t.Fatal(err)
	}
	oldModule := global.moduleSettings["cache"]
	settings := oldModule.ModuleSettings
	settings.PlanPolicy = &policy.Config{AllowedEngines: []string{"tofu"}, AllowedModules: []string{"cache"},
		AllowDeletes: true, AllowReplacements: true, MaxChanges: 100}
	moduleSettingsRequest(t, a, admin, settings, global.Revision)
	if err := a.AuthorizeApproval(ctx, grant, otherRun, other); err != nil {
		t.Fatal("cache update invalidated queue approval", err)
	}
	fresh, err := a.Load(ctx)
	if err != nil {
		t.Fatal(err)
	}
	otherDigest, err := a.PolicyDigest(fresh, other.Module)
	if err != nil || otherDigest != otherRun.PolicyDigest {
		t.Fatal("module change affected another module policy digest", err)
	}
	_, err = a.Store.updateRunWithAuthority(ctx, run.ID, admin.Subject, "test.stale-module", global.Revision,
		func(*Run, *Stack) (map[string][]byte, error) {
			t.Error("stale module approval reached transition")
			return nil, nil
		}, oldModule)
	if !errors.Is(err, ErrConflict) {
		t.Fatal("module revision race was not fenced", err)
	}
	for _, actions := range []string{`["delete"]`, `["delete","create"]`} {
		plan := json.RawMessage(`{"format_version":"1.2","resource_changes":[{"address":"cache.example","mode":"managed","change":{"actions":` + actions + `,"before":{},"after":{}}}]}`)
		result, err := a.Check(ctx, stack, plan)
		if err != nil || result.Allowed {
			t.Fatal("local policy bypassed global delete/replacement rule", result, err)
		}
	}
	raw, err = a.Store.Artifact(ctx, run.ID, "plan-json")
	if err != nil {
		t.Fatal(err)
	}
	strict := fresh.moduleSettings["cache"].ModuleSettings
	strict.PlanPolicy.MaxChanges = 0
	moduleSettingsRequest(t, a, admin, strict, global.Revision)
	result, err := a.Check(ctx, stack, raw)
	if err != nil || result.Allowed || !strings.Contains(strings.Join(result.Findings, " "), "Module policy:") {
		t.Fatal("local restriction was not enforced", result, err)
	}
	current, err := a.Store.Run(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	dispatchApplyFixture(t, a.Store, current)
	if err := executor.Execute(ctx, run.ID, "apply"); err == nil {
		t.Fatal("worker applied after module authority changed")
	}
	current, err = a.Store.Run(ctx, run.ID)
	if err != nil || current.Status != "Blocked" {
		t.Fatal("revoked module approval did not fail closed", current.Status, err)
	}
	approved, err := a.Store.Run(ctx, otherRun.ID)
	if err != nil {
		t.Fatal(err)
	}
	dispatchApplyFixture(t, a.Store, approved)
	if err := executor.Execute(ctx, otherRun.ID, "apply"); err != nil {
		t.Fatal("unrelated module could not apply", err)
	}
}
