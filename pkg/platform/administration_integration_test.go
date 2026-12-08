package platform

import (
	"bytes"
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

func administrationFixture(t *testing.T) (*Administration, *Executor, Stack) {
	t.Helper()
	store := testStore(t)
	executor, stack := fixtureExecutor(t, store)
	executor.Config.Destinations = map[string]Destination{
		"cache-team": {Environment: "production", Account: "test", Region: "local"},
		"dev-team":   {Environment: "staging", Account: "test", Region: "local"},
	}
	executor.Config.Tenants["dev-team"] = "catalog"
	a := &Administration{Store: store, Config: executor.Config, Authority: "fixture-issuer-and-audience",
		Bindings: []access.Binding{
			{Group: "platform-admins", Role: access.Admin, Teams: []string{"*"}, Namespaces: []string{"*"}},
			{Group: "reviewers", Role: access.Approver, Teams: []string{"catalog"}, Namespaces: []string{"cache-team", "dev-team"}},
			{Group: "operators", Role: access.Operator, Teams: []string{"catalog"}, Namespaces: []string{"cache-team"}},
			{Group: "team-admins", Role: access.Admin, Teams: []string{"catalog"}, Namespaces: []string{"cache-team"}},
		},
		PlanPolicy: policy.Config{AllowedEngines: []string{"tofu"}, AllowedModules: []string{"cache"}, MaxChanges: 10}}
	if err := a.Initialize(context.Background()); err != nil {
		t.Fatal(err)
	}
	executor.Policy = a.Check
	executor.AuthorizeApproval = func(grant ApprovalGrant, run Run, stack Stack) error {
		return a.AuthorizeApproval(context.Background(), grant, run, stack)
	}
	return a, executor, stack
}

func administrationActor(subject, group string) Actor {
	return Actor{Subject: subject, Groups: []string{group}, ExpiresAt: time.Now().Add(time.Hour)}
}

func administrationServer(a *Administration, actor Actor) *Server {
	return &Server{Store: a.Store, Config: a.Config, Policy: a.Check, Administration: a,
		Authenticate: func(*http.Request) (Actor, error) { return actor, nil }}
}

func administrationRequest(t *testing.T, server *Server, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(method, path, bytes.NewReader(raw))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	server.ServeHTTP(response, request)
	return response
}

func TestWorkerCanRevalidateButCannotChangeAdministration(t *testing.T) {
	a, _, stack := administrationFixture(t)
	worker, _, _ := isolationWorker(t, a.Store, stack.Namespace)
	reader := *a
	reader.Store = worker
	if _, err := reader.Load(context.Background()); err != nil {
		t.Fatal("scoped worker could not read current approval authority", err)
	}
	for _, statement := range []string{
		`UPDATE platform_administration SET revision=revision+1`,
		`DELETE FROM platform_administration`,
		`INSERT INTO platform_administration(id,revision,document) VALUES(true,1,'{}') ON CONFLICT(id) DO NOTHING`,
		`UPDATE platform_module_administration SET revision=revision+1`,
		`DELETE FROM platform_module_administration`,
		`INSERT INTO platform_module_administration(module,revision,document) VALUES('unauthorized',0,'{}')`,
	} {
		if _, err := worker.db.Exec(statement); err == nil {
			t.Fatal("worker changed platform authorization configuration")
		}
	}
}

func TestAdministrationRejectsUnregisteredOrUnboundedApprovalRules(t *testing.T) {
	a, _, _ := administrationFixture(t)
	server := administrationServer(a, administrationActor("admin", "platform-admins"))
	document, err := a.Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name   string
		change func(*ApprovalRule)
	}{
		{"wildcard groups", func(rule *ApprovalRule) { rule.Groups = []string{"*"} }},
		{"wildcard modules", func(rule *ApprovalRule) { rule.Modules = []string{"*"} }},
		{"unknown module", func(rule *ApprovalRule) { rule.Modules = []string{"unregistered"} }},
		{"unknown environment", func(rule *ApprovalRule) { rule.Environments = []string{"unregistered"} }},
		{"missing environment", func(rule *ApprovalRule) { rule.Environments = nil }},
		{"missing team scope", func(rule *ApprovalRule) { rule.Teams = nil }},
	} {
		t.Run(test.name, func(t *testing.T) {
			settings := document.AdministrationSettings
			rule := ApprovalRule{Name: "cache-rule", Groups: []string{"reviewers"}, Modules: []string{"cache"},
				Environments: []string{"production"}, Teams: []string{"catalog"}, Namespaces: []string{"cache-team"}}
			test.change(&rule)
			settings.ApprovalRules = []ApprovalRule{rule}
			if response := administrationRequest(t, server, http.MethodPut, "/api/v1/admin/settings", settings); response.Code != http.StatusBadRequest {
				t.Fatal("invalid self-approval exception accepted", response.Code, response.Body.String())
			}
		})
	}
}

func TestAdministratorSelfApprovalAppliesOnlyTheExactSavedPlan(t *testing.T) {
	for _, machine := range []bool{false, true} {
		t.Run(map[bool]string{false: "own-plan", true: "manifest-plan"}[machine], func(t *testing.T) {
			a, executor, stack := administrationFixture(t)
			run := planFixture(t, executor, stack)
			if machine {
				var err error
				run, err = a.Store.UpdateRun(context.Background(), run.ID, "test", "test.manifest-source", func(r *Run, _ *Stack) error {
					r.RequestedBy = ManifestRequester
					return nil
				})
				if err != nil {
					t.Fatal(err)
				}
			}
			server := administrationServer(a, administrationActor("alice", "platform-admins"))
			read := administrationRequest(t, server, http.MethodGet, "/api/v1/runs/"+run.ID, nil)
			var visible Run
			if err := json.Unmarshal(read.Body.Bytes(), &visible); err != nil || visible.Capabilities == nil ||
				!visible.Capabilities.Approve || !visible.Capabilities.SelfApprove {
				t.Fatal("administrator approval capability missing", read.Code, read.Body.String(), err)
			}
			if response := decideFixture(server, run, "approve", strings.Repeat("0", 64)); response.Code != http.StatusConflict {
				t.Fatal("administrator bypassed exact plan binding", response.Code, response.Body.String())
			}
			response := decideFixture(server, run, "approve", run.PlanDigest)
			if response.Code != http.StatusOK {
				t.Fatal("administrator self approval rejected", response.Code, response.Body.String())
			}
			var approved Run
			if err := json.Unmarshal(response.Body.Bytes(), &approved); err != nil || approved.ApprovalMode != "administrator" {
				t.Fatal("approval mode missing", response.Body.String(), err)
			}
			if machine && (approved.ReviewRequestedBy != "alice" || approved.ReviewRequestedAt == nil) {
				t.Fatal("direct approval did not bind the verified requester")
			}
			raw, err := a.Store.Artifact(context.Background(), run.ID, "approval-grant")
			var grant ApprovalGrant
			if err != nil || json.Unmarshal(raw, &grant) != nil || !grant.SelfApproval || grant.RequestedBy != "alice" {
				t.Fatal("self approval exemption was not sealed with the plan", err)
			}
			if err := validateApprovalGrant(grant, approved, time.Now()); err != nil {
				t.Fatal(err)
			}
			dispatchApplyFixture(t, a.Store, approved)
			if err := executor.Execute(context.Background(), run.ID, "apply"); err != nil {
				t.Fatal("worker rejected authorized exact self approval", err)
			}
			finished, err := a.Store.Run(context.Background(), run.ID)
			if err != nil || finished.Status != "Succeeded" {
				t.Fatal("authorized saved plan did not complete", finished.Status, err)
			}
		})
	}
}

func TestModuleEnvironmentSelfApprovalRequiresAConfiguredRuleAndApproverRole(t *testing.T) {
	a, executor, stack := administrationFixture(t)
	run := planFixture(t, executor, stack)
	server := administrationServer(a, administrationActor("alice", "reviewers"))
	if response := decideFixture(server, run, "approve", run.PlanDigest); response.Code != http.StatusForbidden {
		t.Fatal("ordinary requester approved without a rule", response.Code)
	}
	document, err := a.Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	document.ApprovalRules = []ApprovalRule{{Name: "cache-single-reviewer", Groups: []string{"reviewers", "operators"},
		Modules: []string{"cache"}, Environments: []string{"staging"}, Teams: []string{"catalog"}, Namespaces: []string{"*"}}}
	admin := actorPrincipal(administrationActor("admin", "platform-admins"))
	document, err = a.Update(context.Background(), admin, document.AdministrationSettings)
	if err != nil {
		t.Fatal(err)
	}
	if response := decideFixture(server, run, "approve", run.PlanDigest); response.Code != http.StatusForbidden {
		t.Fatal("staging exception crossed into production", response.Code)
	}
	document.ApprovalRules[0].Environments = []string{"production"}
	if _, err := a.Update(context.Background(), admin, document.AdministrationSettings); err != nil {
		t.Fatal(err)
	}
	operator := administrationServer(a, administrationActor("alice", "operators"))
	if response := decideFixture(operator, run, "approve", run.PlanDigest); response.Code != http.StatusForbidden {
		t.Fatal("exception granted an operator approval permission", response.Code)
	}
	response := decideFixture(server, run, "approve", run.PlanDigest)
	if response.Code != http.StatusOK {
		t.Fatal("matching module/environment exception was rejected", response.Code, response.Body.String())
	}
	var approved Run
	if err := json.Unmarshal(response.Body.Bytes(), &approved); err != nil || approved.ApprovalMode != "policy" {
		t.Fatal("policy approval was not recorded", err)
	}
	dispatchApplyFixture(t, a.Store, approved)
	if err := executor.Execute(context.Background(), run.ID, "apply"); err != nil {
		t.Fatal("worker did not honor current scoped approval policy", err)
	}
}

func TestAdministrationSettingsArePersistentProtectedVersionedAndAudited(t *testing.T) {
	a, _, _ := administrationFixture(t)
	admin := administrationServer(a, administrationActor("admin", "platform-admins"))
	for _, group := range []string{"operators", "reviewers", "team-admins", "unknown"} {
		server := administrationServer(a, administrationActor("not-platform-admin", group))
		for _, method := range []string{http.MethodGet, http.MethodPut} {
			if response := administrationRequest(t, server, method, "/api/v1/admin/settings", map[string]any{}); response.Code != http.StatusForbidden {
				t.Fatal("non-platform admin accessed global settings", group, method, response.Code)
			}
		}
	}
	document, err := a.Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	old := document.AdministrationSettings
	invalid := old
	invalid.Bindings = append([]access.Binding(nil), old.Bindings[1:]...)
	if response := administrationRequest(t, admin, http.MethodPut, "/api/v1/admin/settings", invalid); response.Code != http.StatusBadRequest {
		t.Fatal("bootstrap administrator access could be removed", response.Code)
	}
	document.PlanPolicy.MaxChanges = 0
	response := administrationRequest(t, admin, http.MethodPut, "/api/v1/admin/settings", document.AdministrationSettings)
	if response.Code != http.StatusOK {
		t.Fatal("valid settings update failed", response.Code, response.Body.String())
	}
	if response := administrationRequest(t, admin, http.MethodPut, "/api/v1/admin/settings", old); response.Code != http.StatusConflict {
		t.Fatal("stale editor overwrote settings", response.Code)
	}
	reopened := *a
	persisted, err := reopened.Load(context.Background())
	if err != nil || persisted.Revision != old.Revision+1 || persisted.PlanPolicy.MaxChanges != 0 || persisted.UpdatedBy != "admin" {
		t.Fatal("settings were not persisted", err)
	}
	read := administrationRequest(t, admin, http.MethodGet, "/api/v1/admin/settings", nil)
	var full AdministrationSnapshot
	if err := json.Unmarshal(read.Body.Bytes(), &full); err != nil || len(full.Modules) != 1 || len(full.Environments) != 2 || len(full.BootstrapAdminGroups) != 1 {
		t.Fatal("admin controls lacked registered configuration choices", read.Code, read.Body.String(), err)
	}
	audit := administrationRequest(t, admin, http.MethodGet, "/api/v1/audit?limit=25&offset=0&action=administration.configure", nil)
	var page Page[Audit]
	if err := json.Unmarshal(audit.Body.Bytes(), &page); err != nil || len(page.Items) != 1 || page.Items[0].Actor != "admin" ||
		!strings.Contains(page.Items[0].Detail, `"maxChanges":0`) {
		t.Fatal("global settings update lacked structured administrator audit", audit.Code, audit.Body.String(), err)
	}
	scoped := administrationRequest(t, administrationServer(a, administrationActor("team-admin", "team-admins")),
		http.MethodGet, "/api/v1/audit?limit=25&offset=0&action=administration.configure", nil)
	if err := json.Unmarshal(scoped.Body.Bytes(), &page); err != nil || len(page.Items) != 0 {
		t.Fatal("scoped administrator read global authorization configuration", scoped.Code, scoped.Body.String(), err)
	}
}

func TestAdministrationChangeRevokesSealedApprovalAndChangesPlanSafeguards(t *testing.T) {
	a, executor, stack := administrationFixture(t)
	run := planFixture(t, executor, stack)
	server := administrationServer(a, administrationActor("alice", "platform-admins"))
	if response := decideFixture(server, run, "approve", run.PlanDigest); response.Code != http.StatusOK {
		t.Fatal(response.Code, response.Body.String())
	}
	document, err := a.Load(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	oldRevision := document.Revision
	document.PlanPolicy.MaxChanges = 0
	if _, err := a.Update(context.Background(), actorPrincipal(administrationActor("admin", "platform-admins")), document.AdministrationSettings); err != nil {
		t.Fatal(err)
	}
	_, err = a.Store.updateRunWithAuthority(context.Background(), run.ID, "alice", "test.stale-authority", oldRevision,
		func(*Run, *Stack) (map[string][]byte, error) {
			t.Error("stale authorization reached transition")
			return nil, nil
		})
	if !errors.Is(err, ErrConflict) {
		t.Fatal("concurrent authority revision change was not rejected", err)
	}
	raw, err := a.Store.Artifact(context.Background(), run.ID, "plan-json")
	if err != nil {
		t.Fatal(err)
	}
	check, err := a.Check(context.Background(), stack, raw)
	if err != nil || check.Allowed || check.Digest == run.PolicyDigest {
		t.Fatal("persisted safeguards were not used for plan evaluation", check, err)
	}
	current, err := a.Store.Run(context.Background(), run.ID)
	if err != nil {
		t.Fatal(err)
	}
	dispatchApplyFixture(t, a.Store, current)
	if err := executor.Execute(context.Background(), run.ID, "apply"); err == nil {
		t.Fatal("worker applied after authority was changed")
	}
	current, err = a.Store.Run(context.Background(), run.ID)
	if err != nil || current.Status != "Blocked" {
		t.Fatal("revoked approval did not fail closed", current.Status, err)
	}
}
