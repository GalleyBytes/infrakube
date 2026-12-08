package platform

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/galleybytes/infrakube/pkg/platform/access"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic/fake"
	"sigs.k8s.io/yaml"
)

func discoveryServer(store *Store, cfg ExecutionConfig, role access.Role) *Server {
	bindings := []access.Binding{{Group: "active", Role: role, Teams: []string{"catalog"}, Namespaces: []string{"*"}}}
	if role == access.Admin {
		bindings = append(bindings, access.Binding{Group: "active", Role: access.Viewer, Teams: []string{"search"}, Namespaces: []string{"*"}})
	}
	return &Server{Store: store, Config: cfg,
		Authenticate: func(*http.Request) (Actor, error) {
			return Actor{Subject: "reader", Groups: []string{"active"}, ExpiresAt: time.Now().Add(time.Hour)}, nil
		},
		Authorize: func(actor Actor, action string, stack Stack, authors ...string) bool {
			mapped := map[string]access.Action{"view": access.Read, "admin": access.Manage, "operate": access.Plan, "approve": access.Approve}
			permission, ok := mapped[action]
			return ok && access.AuthorizeBindings(bindings, access.Principal{Subject: actor.Subject, Groups: actor.Groups, ExpiresAt: actor.ExpiresAt},
				permission, stack.Team, stack.Namespace, authors...) == nil
		}}
}

func discoveryGET(t *testing.T, server *Server, path string, out any) *httptest.ResponseRecorder {
	t.Helper()
	response := httptest.NewRecorder()
	server.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
	if out != nil {
		if response.Code != http.StatusOK {
			t.Fatalf("GET %s: %d %s", path, response.Code, response.Body.String())
		}
		if err := json.Unmarshal(response.Body.Bytes(), out); err != nil {
			t.Fatal(err)
		}
	}
	return response
}

func TestAIAnalysisSuspendedBeforeContextOrProviderAccess(t *testing.T) {
	store := testStore(t)
	executor, stack := fixtureExecutor(t, store)
	for _, tc := range []struct {
		name string
		role access.Role
		code int
	}{
		{"operator", access.Operator, http.StatusServiceUnavailable},
		{"admin", access.Admin, http.StatusServiceUnavailable},
		{"viewer", access.Viewer, http.StatusForbidden},
		{"approver", access.Approver, http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := discoveryServer(store, executor.Config, tc.role)
			server.Analyze = func(context.Context, Stack, AnalysisRequest) (any, error) {
				t.Fatal("suspended AI callback invoked")
				return nil, nil
			}
			server.Metrics = func(context.Context, Stack) (any, error) {
				t.Fatal("AI collected monitoring context while suspended")
				return nil, nil
			}
			for _, body := range []string{`{"purpose":"sizing"}`, `{"purpose":"plan-review","runId":"nonexistent"}`, `not JSON`} {
				response := httptest.NewRecorder()
				server.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/v1/stacks/"+stack.ID+"/analyze", strings.NewReader(body)))
				if response.Code != tc.code {
					t.Fatalf("status = %d, want %d: %s", response.Code, tc.code, response.Body.String())
				}
				if tc.code == http.StatusServiceUnavailable && !strings.Contains(response.Body.String(), "scope and context review") {
					t.Fatal("suspension was not explicit", response.Body.String())
				}
			}
			server.Authorize = func(Actor, string, Stack, ...string) bool { return false }
			response := httptest.NewRecorder()
			server.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/v1/stacks/"+stack.ID+"/analyze", nil))
			if response.Code != http.StatusNotFound {
				t.Fatal("analysis disclosed an out-of-scope stack", response.Code)
			}
		})
	}
}

func TestScopedFleetPaginationAtOrganizationScale(t *testing.T) {
	store := testStore(t)
	ctx := context.Background()
	cfg := ExecutionConfig{Tenants: map[string]string{}, Destinations: map[string]Destination{}}
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	const visible = 1205
	for index := 0; index < visible+3; index++ {
		id := fmt.Sprintf("stack-%04d", index)
		team, environment := "catalog", "production"
		if index >= visible {
			team = "search"
		}
		if index%2 != 0 {
			environment = "staging"
		}
		stack := Stack{ID: id, Name: id, Namespace: id, Team: team, Environment: environment, Module: "cache", Status: "Succeeded"}
		cfg.Tenants[id], cfg.Destinations[id] = team, Destination{Environment: environment}
		body, err := json.Marshal(stack)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO platform_stacks(id,document) VALUES($1,$2)`, id, body); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	server := discoveryServer(store, cfg, access.Viewer)
	var page Page[Stack]
	discoveryGET(t, server, "/api/v1/stacks?limit=25&offset=1175", &page)
	if page.Total != visible || len(page.Items) != 25 || !page.HasMore || page.Items[0].ID != "stack-1175" {
		t.Fatalf("wrong bounded scoped page: total=%d count=%d first=%s more=%v", page.Total, len(page.Items), page.Items[0].ID, page.HasMore)
	}
	discoveryGET(t, server, "/api/v1/stacks?limit=25&offset=1200", &page)
	if page.Total != visible || len(page.Items) != 5 || page.HasMore {
		t.Fatal("last page was not bounded to the authorized remainder")
	}
	discoveryGET(t, server, "/api/v1/stacks?limit=25&offset=1300", &page)
	if page.Total != visible || len(page.Items) != 0 || page.HasMore {
		t.Fatal("out-of-range page lost its scoped count")
	}
	discoveryGET(t, server, "/api/v1/stacks?limit=25&offset=0&environment=staging&search=STACK-000", &page)
	if page.Total != 5 || len(page.Items) != 5 || len(page.Facets.Teams) != 1 || page.Facets.Teams[0] != "catalog" {
		t.Fatal("filtering/facets exposed another team's data or failed case-insensitive search")
	}
	discoveryGET(t, server, "/api/v1/stacks?limit=25&team=search", &page)
	if page.Total != 0 || len(page.Items) != 0 {
		t.Fatal("unauthorized team filter exposed rows or counts")
	}
	discoveryGET(t, server, "/api/v1/stacks?limit=25&search=%25", &page)
	if page.Total != 0 {
		t.Fatal("search treated a literal percent as an SQL wildcard")
	}
	for _, path := range []string{"/api/v1/stacks?limit=101", "/api/v1/stacks?offset=-1"} {
		if response := discoveryGET(t, server, path, nil); response.Code != http.StatusBadRequest {
			t.Fatal("unbounded collection request accepted", response.Code)
		}
	}
}

func TestAdminAuditIsScopedPagedAndSeparateFromExecutionLogs(t *testing.T) {
	store := testStore(t)
	executor, stack := fixtureExecutor(t, store)
	ctx := context.Background()
	other := stack
	other.ID, other.Name, other.Namespace, other.Team = "search", "search", "search-ns", "search"
	if _, err := store.PutStack(ctx, other, "search-admin"); err != nil {
		t.Fatal(err)
	}
	executor.Config.Tenants[other.Namespace] = other.Team
	for _, role := range []access.Role{access.Viewer, access.Operator, access.Approver} {
		server := discoveryServer(store, executor.Config, role)
		for _, path := range []string{"/api/v1/audit", "/api/v1/audit?stack=" + stack.ID, "/api/v1/audit?limit=1"} {
			if response := discoveryGET(t, server, path, nil); response.Code != http.StatusForbidden {
				t.Fatalf("non-admin %s could access %s", role, path)
			}
		}
	}
	server := discoveryServer(store, executor.Config, access.Admin)
	var page Page[Audit]
	discoveryGET(t, server, "/api/v1/audit?limit=1", &page)
	if page.Total != 1 || len(page.Items) != 1 || page.Items[0].StackID != stack.ID || page.Items[0].Action != "stack.configure" || page.Items[0].Sequence < 1 {
		t.Fatal("scoped administrator saw other-namespace evidence or lost structured fields")
	}
	if response := discoveryGET(t, server, "/api/v1/audit?stack=search&limit=1", nil); response.Code != http.StatusForbidden {
		t.Fatal("read permission substituted for administrator permission on another stack")
	}
	discoveryGET(t, server, "/api/v1/audit?limit=1&action=stack.configure&actor=search-admin", &page)
	if page.Total != 0 || len(page.Items) != 0 {
		t.Fatal("audit filters leaked an unauthorized actor's event count")
	}
	run := planFixture(t, executor, stack)
	viewer := discoveryServer(store, executor.Config, access.Viewer)
	var logs struct {
		Lines []string `json:"lines"`
	}
	discoveryGET(t, viewer, "/api/v1/runs/"+run.ID+"/logs", &logs)
	if len(logs.Lines) == 0 {
		t.Fatal("restricting audit broke ordinary structured execution logs")
	}
	var runs Page[Run]
	discoveryGET(t, viewer, "/api/v1/stacks/"+stack.ID+"/runs?limit=1", &runs)
	if len(runs.Items) != 1 || runs.Items[0].ID != run.ID || runs.Total != 1 {
		t.Fatal("bounded run history failed")
	}
	var legacy []Run
	discoveryGET(t, viewer, "/api/v1/stacks/"+stack.ID+"/runs", &legacy)
	if len(legacy) != 1 || legacy[0].ID != run.ID {
		t.Fatal("legacy CLI run-list response changed")
	}
}

func TestPlanHistoryAndSafeSavedPlanEvidence(t *testing.T) {
	store := testStore(t)
	executor, stack := fixtureExecutor(t, store)
	run := planFixture(t, executor, stack)
	viewer := discoveryServer(store, executor.Config, access.Viewer)
	var evidence PlanEvidence
	discoveryGET(t, viewer, "/api/v1/runs/"+run.ID+"/plan", &evidence)
	if evidence.RunID != run.ID || evidence.PlanDigest != run.PlanDigest || evidence.ResourceCount < 1 {
		t.Fatal("saved plan identity or resource inventory missing")
	}
	if evidence.PublishedPlan == nil || evidence.PublishedPlan.FormatVersion == "" || len(evidence.PublishedPlan.Resources) != evidence.ResourceCount {
		t.Fatal("saved plan omitted its redacted resource JSON")
	}
	if _, err := store.UpdateRun(context.Background(), run.ID, "test", "test.close-plan", func(r *Run, _ *Stack) error {
		r.Status = "Denied"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	drift, err := store.CreateRun(context.Background(), stack.ID, "drift", "test", run.ContextDigest)
	if err != nil {
		t.Fatal(err)
	}
	var plans Page[Run]
	discoveryGET(t, viewer, "/api/v1/stacks/"+stack.ID+"/runs?limit=1&kind=plan", &plans)
	if plans.Total != 1 || plans.LatestRun != run.ID || len(plans.Items) != 1 || plans.Items[0].Kind != "plan" {
		t.Fatal("newer automated drift hid the latest infrastructure plan")
	}
	discoveryGET(t, viewer, "/api/v1/stacks/"+stack.ID+"/runs?limit=1&offset=1&kind=plan", &plans)
	if len(plans.Items) != 0 || plans.LatestRun != run.ID {
		t.Fatal("history paging lost the latest plan identity")
	}
	if response := discoveryGET(t, viewer, "/api/v1/stacks/"+stack.ID+"/runs?kind=apply", nil); response.Code != http.StatusBadRequest {
		t.Fatal("unsupported run filter accepted")
	}
	if response := discoveryGET(t, viewer, "/api/v1/runs/"+drift.ID+"/plan", nil); response.Code != http.StatusConflict {
		t.Fatal("an unplanned run was presented as a saved plan")
	}
	viewer.Authorize = func(Actor, string, Stack, ...string) bool { return false }
	if response := discoveryGET(t, viewer, "/api/v1/runs/"+run.ID+"/plan", nil); response.Code != http.StatusNotFound {
		t.Fatal("saved plan inventory escaped stack authorization")
	}
}

func TestDatedRunLookupPreservesLatestIdentityAndScope(t *testing.T) {
	store := testStore(t)
	executor, stack := fixtureExecutor(t, store)
	ctx := context.Background()
	if _, err := store.PutStack(ctx, stack, "fixture"); err != nil {
		t.Fatal(err)
	}
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 35; i++ {
		run := Run{ID: fmt.Sprintf("dated-%02d", i), StackID: stack.ID, Kind: "plan", Status: "Succeeded", CreatedAt: start.Add(time.Duration(i) * time.Hour)}
		if i%5 == 0 {
			run.Kind = "drift"
		}
		body, err := json.Marshal(run)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.db.ExecContext(ctx, `INSERT INTO platform_runs(id,stack_id,document,created_at) VALUES($1,$2,$3,$4)`,
			run.ID, stack.ID, body, run.CreatedAt); err != nil {
			t.Fatal(err)
		}
	}
	server := discoveryServer(store, executor.Config, access.Viewer)
	path := "/api/v1/stacks/" + stack.ID + "/runs"
	var page Page[Run]
	// This offset timestamp is exactly 19:00 UTC, including the boundary run.
	discoveryGET(t, server, path+"?limit=5&kind=plan&before=2026-12-01T14%3A00%3A00-05%3A00", &page)
	if page.Total != 16 || len(page.Items) != 5 || page.Items[0].ID != "dated-19" || page.LatestRun != "dated-34" || !page.HasMore {
		t.Fatalf("dated page lost its boundary or real latest identity: %+v", page)
	}
	discoveryGET(t, server, path+"?limit=5&offset=15&kind=plan&before=2026-12-01T19:00:00Z", &page)
	if page.Total != 16 || len(page.Items) != 1 || page.Items[0].ID != "dated-01" || page.LatestRun != "dated-34" || page.HasMore {
		t.Fatal("date-filtered pagination changed membership or latest identity")
	}
	discoveryGET(t, server, path+"?limit=5&kind=plan&before=2026-11-30T00:00:00Z", &page)
	if page.Total != 0 || len(page.Items) != 0 || page.LatestRun != "dated-34" {
		t.Fatal("empty date lookup hid the actual latest plan")
	}
	for _, invalid := range []string{"", "yesterday", "2026-12-01", "2026-12-01T19:00:00", "0000-01-01T00:00:00Z", "2026-12-01T00:00:00Z&before=2026-12-02T00:00:00Z"} {
		if response := discoveryGET(t, server, path+"?before="+invalid, nil); response.Code != http.StatusBadRequest {
			t.Fatal("invalid or repeated timestamp accepted", invalid, response.Code)
		}
	}
	server.Authorize = func(Actor, string, Stack, ...string) bool { return false }
	if response := discoveryGET(t, server, path+"?kind=plan&before=2026-12-01T19:00:00Z", nil); response.Code != http.StatusNotFound {
		t.Fatal("dated lookup disclosed an out-of-scope stack", response.Code)
	}
}

func TestLiveManifestUsesBoundIdentityAndOmitsUnapprovedMaterial(t *testing.T) {
	store := testStore(t)
	executor, stack := fixtureExecutor(t, store)
	stack.Ownership = "git"
	var err error
	stack, err = store.PutStack(context.Background(), stack, "fixture")
	if err != nil {
		t.Fatal(err)
	}
	uid := "manifest-fixture"
	if err := store.SaveArtifactIdentity(context.Background(), stack.ID, uid); err != nil {
		t.Fatal(err)
	}
	obj := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "platform.infrakube.io/v1alpha1", "kind": "Stack",
		"metadata": map[string]any{"name": stack.Name, "namespace": stack.Namespace, "uid": uid,
			"annotations": map[string]any{"private": "fixture-unpublished-annotation"}},
		"spec": map[string]any{"team": stack.Team, "environment": stack.Environment, "account": stack.Account,
			"region": stack.Region, "engine": stack.Engine, "module": stack.Module, "release": stack.Release,
			"inputs": map[string]any{"size": "small"}, "ignored": "fixture-unapproved-field", "driftIntervalSeconds": int64(900)},
		"status": map[string]any{"detail": "fixture-controller-internals"},
	}}
	kube := fake.NewSimpleDynamicClient(runtime.NewScheme(), obj)
	gitops := &GitOps{Store: store, Config: executor.Config, Kube: kube}
	server := discoveryServer(store, executor.Config, access.Viewer)
	server.Manifest = gitops.Manifest
	var source StackSource
	discoveryGET(t, server, "/api/v1/stacks/"+stack.ID+"/source", &source)
	if source.Manifest.Language != "yaml" || !strings.Contains(source.Manifest.Content, "size: small") || strings.Contains(source.Manifest.Content, "fixture-") {
		t.Fatal("source did not reflect the safe live desired configuration")
	}
	var manifest map[string]any
	if err := yaml.Unmarshal([]byte(source.Manifest.Content), &manifest); err != nil {
		t.Fatal("manifest is not valid YAML", err)
	}
	if source.Module.Name != stack.Module || len(source.Locations) != 0 || !strings.Contains(source.Summary, "does not record") {
		t.Fatal("source invented a workstation/repository location")
	}
	obj.SetUID(types.UID("replacement"))
	if _, err := kube.Resource(StackResource).Namespace(stack.Namespace).Update(context.Background(), obj, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	response := discoveryGET(t, server, "/api/v1/stacks/"+stack.ID+"/source", nil)
	if response.Code != http.StatusServiceUnavailable || strings.Contains(response.Body.String(), "fixture-") {
		t.Fatal("replacement manifest identity was trusted or leaked source details")
	}
}
