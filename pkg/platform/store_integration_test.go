package platform

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/galleybytes/infrakube/pkg/platform/access"
)

func testStore(t *testing.T) *Store {
	t.Helper()
	dsn := os.Getenv("INFRAKUBE_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set INFRAKUBE_TEST_DATABASE_URL to exercise PostgreSQL transactions")
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	root, err := OpenStore(context.Background(), dsn, key)
	if err != nil {
		t.Fatal(err)
	}
	schema := strings.ReplaceAll(newID("platform_test"), "-", "_")
	if _, err := root.db.Exec(`CREATE SCHEMA ` + schema); err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	store, err := OpenStore(context.Background(), u.String(), key)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		store.Close()
		if _, err := root.db.Exec(`DROP SCHEMA ` + schema + ` CASCADE`); err != nil {
			t.Error(err)
		}
		root.Close()
	})
	return store
}

func fixtureExecutor(t *testing.T, store *Store) (*Executor, Stack) {
	t.Helper()
	root, err := filepath.Abs(filepath.Join(".test-work", newID("executor")))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(root); err != nil {
			t.Error(err)
		}
		_ = os.Remove(filepath.Dir(root))
	})
	module := filepath.Join(root, "module")
	if err := os.Mkdir(module, 0700); err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{"main.tf", ".terraform.lock.hcl"} {
		if err := os.WriteFile(filepath.Join(module, file), []byte("# fixture"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	script := filepath.Join(root, "engine")
	source := `#!/bin/sh
set -eu
echo "$*" >> commands
case "$1" in
version) printf '%s' '{"terraform_version":"1.0.0"}';;
init) ;;
plan) for arg in "$@"; do case "$arg" in -out=*) printf 'EXACT-SAVED-PLAN' > "${arg#-out=}";; esac; done;;
show) case "$*" in *verification*) printf '%s' '{"format_version":"1.2","resource_changes":[]}';;
*) printf '%s' '{"format_version":"1.2","resource_changes":[{"address":"cache.example","mode":"managed","change":{"actions":["update"],"before":{"size":"small"},"after":{"size":"large"},"before_sensitive":false,"after_sensitive":false}}]}';; esac;;
apply) for last; do :; done; test "$(cat "$last")" = EXACT-SAVED-PLAN;;
*) exit 42;;
esac
`
	if err := os.WriteFile(script, []byte(source), 0700); err != nil {
		t.Fatal(err)
	}
	cfg := ExecutionConfig{DataDirectory: filepath.Join(root, "data"), EnginePaths: map[string]string{"tofu": script},
		EngineVersions: map[string]string{"tofu": "1.0.0"}, TimeoutSeconds: 30, ApprovalTTLMinutes: 30, SeparateApprover: true,
		Tenants: map[string]string{"cache-team": "catalog"},
		Modules: map[string]CatalogModule{"cache": {Module: Module{Release: "v1", Engines: []string{"tofu"}, Inputs: map[string]string{"size": "small"}},
			Directory: module, PublicAttributes: []string{"size"}}}}
	stack, err := store.PutStack(context.Background(), Stack{ID: "cache", Name: "cache", Namespace: "cache-team",
		Team: "catalog", Environment: "production", Account: "test", Region: "local", Engine: "tofu",
		Module: "cache", Release: "v1", Inputs: map[string]string{"size": "large"}, Ownership: "api"}, "admin")
	if err != nil {
		t.Fatal(err)
	}
	return &Executor{Store: store, Config: cfg, AuthorizeApproval: func(grant ApprovalGrant, run Run, stack Stack) error {
		if grant.ContextDigest != "authority-v1" {
			return errors.New("authority configuration changed")
		}
		return access.AuthorizeBindings([]access.Binding{{
			Group: "reviewers", Role: access.Approver, Teams: []string{"catalog"}, Namespaces: []string{"cache-team"},
		}}, access.Principal{Subject: grant.Subject, Groups: grant.Groups, ExpiresAt: grant.ExpiresAt},
			access.Approve, stack.Team, stack.Namespace, run.ApprovalRequester())
	}, Policy: func(context.Context, Stack, json.RawMessage) (PolicyResult, error) {
		return PolicyResult{Allowed: true, Digest: "policy-v1", Findings: []string{}}, nil
	}}, stack
}

func planFixture(t *testing.T, executor *Executor, stack Stack) Run {
	t.Helper()
	ctx := context.Background()
	fingerprint, err := executor.Config.ContextDigest(stack)
	if err != nil {
		t.Fatal(err)
	}
	run, err := executor.Store.CreateRun(ctx, stack.ID, "plan", "alice", fingerprint)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := executor.Store.UpdateRun(ctx, run.ID, "scheduler", "test.dispatch", func(r *Run, _ *Stack) error {
		r.Status = "Planning"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := executor.Execute(ctx, run.ID, "plan"); err != nil {
		t.Fatal(err)
	}
	run, err = executor.Store.Run(ctx, run.ID)
	if err != nil || run.Status != "AwaitingApproval" || run.PlanDigest == "" {
		t.Fatalf("plan not reviewable: %+v %v", run, err)
	}
	return run
}

func fixtureApprovalServer(executor *Executor, actor Actor) *Server {
	return &Server{Store: executor.Store, Config: executor.Config, Policy: executor.Policy, ApprovalContext: "authority-v1",
		Authenticate: func(*http.Request) (Actor, error) { return actor, nil },
		Authorize:    func(Actor, string, Stack, ...string) bool { return true }}
}

func decideFixture(server *Server, run Run, decision, planDigest string) *httptest.ResponseRecorder {
	body, _ := json.Marshal(DecisionRequest{PlanDigest: planDigest, Reason: "reviewed"})
	request := httptest.NewRequest(http.MethodPost, "/api/v1/runs/"+run.ID+"/"+decision, bytes.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	server.ServeHTTP(response, request)
	return response
}

func approveFixture(t *testing.T, executor *Executor, run Run, actor Actor) Run {
	t.Helper()
	response := decideFixture(fixtureApprovalServer(executor, actor), run, "approve", run.PlanDigest)
	if response.Code != http.StatusOK {
		t.Fatalf("approval failed: %d %s", response.Code, response.Body.String())
	}
	var approved Run
	if err := json.Unmarshal(response.Body.Bytes(), &approved); err != nil {
		t.Fatal(err)
	}
	return approved
}

func dispatchApplyFixture(t *testing.T, store *Store, run Run) Run {
	t.Helper()
	applying, err := store.UpdateRun(context.Background(), run.ID, "scheduler", "test.apply-dispatch", func(r *Run, _ *Stack) error {
		if r.Status != "Approved" {
			return ErrConflict
		}
		r.Status, r.WorkerClaim = "Applying", ""
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return applying
}

func TestDurableExactPlanApprovalAndApply(t *testing.T) {
	store := testStore(t)
	executor, stack := fixtureExecutor(t, store)
	run := planFixture(t, executor, stack)
	ctx := context.Background()
	if _, err := store.CreateRun(ctx, stack.ID, "plan", "alice", "different"); !errors.Is(err, ErrConflict) {
		t.Fatal("concurrent state writer accepted", err)
	}
	var ciphertext []byte
	if err := store.db.QueryRow(`SELECT content FROM platform_artifacts WHERE run_id=$1 AND kind='plan'`, run.ID).Scan(&ciphertext); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(ciphertext, []byte("EXACT-SAVED-PLAN")) {
		t.Fatal("plan persisted in plaintext")
	}
	if err := store.SaveArtifact(ctx, run.ID, "plan", []byte("TAMPERED")); err == nil {
		t.Fatal("immutable plan overwritten")
	}
	run = approveFixture(t, executor, run, Actor{Subject: "bob", Groups: []string{"reviewers"}, ExpiresAt: time.Now().Add(time.Hour)})
	grantJSON, err := store.Artifact(ctx, run.ID, "approval-grant")
	if err != nil {
		t.Fatal(err)
	}
	var grant ApprovalGrant
	if err := json.Unmarshal(grantJSON, &grant); err != nil || grant.Subject != "bob" ||
		grant.RunID != run.ID || grant.PlanDigest != run.PlanDigest || grant.ContextDigest != "authority-v1" {
		t.Fatalf("wrong sealed approval grant: %+v %v", grant, err)
	}
	if err := store.SaveArtifact(ctx, run.ID, "approval-grant", grantJSON); err == nil {
		t.Fatal("immutable approval grant overwritten")
	}
	if err := store.db.QueryRow(`SELECT content FROM platform_artifacts WHERE run_id=$1 AND kind='approval-grant'`, run.ID).Scan(&ciphertext); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(ciphertext, []byte("reviewers")) || bytes.Contains(ciphertext, []byte("authority-v1")) {
		t.Fatal("approval identity persisted in plaintext")
	}
	if response := decideFixture(fixtureApprovalServer(executor, Actor{Subject: "bob", ExpiresAt: time.Now().Add(time.Hour)}), run, "approve", run.PlanDigest); response.Code != http.StatusConflict {
		t.Fatalf("approval replay accepted: %d %s", response.Code, response.Body.String())
	}
	run = dispatchApplyFixture(t, store, run)
	if err := executor.Execute(ctx, run.ID, "apply"); err != nil {
		t.Fatal(err)
	}
	finished, err := store.Run(ctx, run.ID)
	if err != nil || finished.Status != "Succeeded" || finished.PlanDigest != run.PlanDigest {
		t.Fatalf("wrong execution result: %+v %v", finished, err)
	}
	dir, _ := executor.workspace(stack)
	commands, err := os.ReadFile(filepath.Join(dir, "commands"))
	if err != nil {
		t.Fatal(err)
	}
	applyAt := strings.Index(string(commands), "\napply ")
	if applyAt < 0 || !strings.Contains(string(commands)[applyAt:], ".approved.tfplan") {
		t.Fatal("saved artifact was not applied", string(commands))
	}
	if err := executor.Execute(ctx, run.ID, "apply"); err == nil {
		t.Fatal("worker replay accepted")
	}
	if _, err := store.db.Exec(`DELETE FROM platform_audit`); err == nil {
		t.Fatal("append-only audit permitted deletion")
	}
}

func TestAPIRejectsWrongDigestSelfApprovalAndStaleGeneration(t *testing.T) {
	store := testStore(t)
	executor, stack := fixtureExecutor(t, store)
	run := planFixture(t, executor, stack)
	subject := "alice"
	server := &Server{Store: store, Config: executor.Config, Policy: executor.Policy, ApprovalContext: "authority-v1",
		Authenticate: func(*http.Request) (Actor, error) {
			return Actor{Subject: subject, Groups: []string{"reviewers"}, ExpiresAt: time.Now().Add(time.Hour)}, nil
		},
		Authorize: func(Actor, string, Stack, ...string) bool { return true }}
	approve := func(plan string) int {
		body, _ := json.Marshal(DecisionRequest{PlanDigest: plan, Reason: "reviewed"})
		request := httptest.NewRequest(http.MethodPost, "/api/v1/runs/"+run.ID+"/approve", bytes.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		server.ServeHTTP(response, request)
		return response.Code
	}
	if got := approve(run.PlanDigest); got != http.StatusConflict {
		t.Fatal("self approval accepted", got)
	}
	server.Config.SeparateApprover = false
	if got := approve(run.PlanDigest); got != http.StatusConflict {
		t.Fatal("self approval accepted with optional separation flag disabled", got)
	}
	subject = "bob"
	if got := approve("wrong-digest"); got != http.StatusConflict {
		t.Fatal("wrong plan accepted", got)
	}
	stack.Inputs["size"] = "different"
	if _, err := store.PutStack(context.Background(), stack, "admin"); err != nil {
		t.Fatal(err)
	}
	if got := approve(run.PlanDigest); got != http.StatusConflict {
		t.Fatal("stale generation approved", got)
	}
	current, err := store.Run(context.Background(), run.ID)
	if err != nil || current.Status != "Stale" {
		t.Fatal("spec update did not invalidate plan", current, err)
	}
}

func TestApprovalGrantExpiryBoundedByIdentityAndReview(t *testing.T) {
	for _, lifetime := range []time.Duration{time.Minute, time.Hour} {
		t.Run(lifetime.String(), func(t *testing.T) {
			store := testStore(t)
			executor, stack := fixtureExecutor(t, store)
			run := planFixture(t, executor, stack)
			actorExpiry := time.Now().UTC().Add(lifetime)
			want := actorExpiry
			if run.ApprovalExpires.Before(want) {
				want = *run.ApprovalExpires
			}
			approved := approveFixture(t, executor, run, Actor{Subject: "bob", Groups: []string{"reviewers"}, ExpiresAt: actorExpiry})
			raw, err := store.Artifact(context.Background(), run.ID, "approval-grant")
			if err != nil {
				t.Fatal(err)
			}
			var grant ApprovalGrant
			if err := json.Unmarshal(raw, &grant); err != nil {
				t.Fatal(err)
			}
			if approved.ApprovalExpires == nil || !approved.ApprovalExpires.Equal(want) || !grant.ExpiresAt.Equal(want) {
				t.Fatalf("approval outlived authority: run=%v grant=%v want=%v", approved.ApprovalExpires, grant.ExpiresAt, want)
			}
		})
	}
}

func TestApprovalRequiresVerifiedIdentityExpiryAndAuthorityContext(t *testing.T) {
	store := testStore(t)
	executor, stack := fixtureExecutor(t, store)
	run := planFixture(t, executor, stack)
	for _, tt := range []struct {
		name, authority string
		expiry          time.Time
	}{
		{"missing expiry", "authority-v1", time.Time{}},
		{"expired identity", "authority-v1", time.Now().Add(-time.Hour)},
		{"missing authority", "", time.Now().Add(time.Hour)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			server := fixtureApprovalServer(executor, Actor{Subject: "bob", Groups: []string{"reviewers"}, ExpiresAt: tt.expiry})
			server.ApprovalContext = tt.authority
			response := decideFixture(server, run, "approve", run.PlanDigest)
			if response.Code != http.StatusForbidden {
				t.Fatalf("unverified approval accepted: %d %s", response.Code, response.Body.String())
			}
		})
	}
	var artifacts int
	if err := store.db.QueryRow(`SELECT count(*) FROM platform_artifacts WHERE run_id=$1 AND kind='approval-grant'`, run.ID).Scan(&artifacts); err != nil || artifacts != 0 {
		t.Fatalf("rejected approval created a grant: %d %v", artifacts, err)
	}
	// Denial is not a grant and must not require a reusable approver lifetime.
	server := fixtureApprovalServer(executor, Actor{Subject: "bob"})
	server.ApprovalContext = ""
	response := decideFixture(server, run, "deny", run.PlanDigest)
	if response.Code != http.StatusOK {
		t.Fatalf("denial incorrectly required an approval grant: %d %s", response.Code, response.Body.String())
	}
	current, err := store.Run(context.Background(), run.ID)
	if err != nil || current.Status != "Denied" {
		t.Fatalf("denial not retained: %+v %v", current, err)
	}
	if err := store.db.QueryRow(`SELECT count(*) FROM platform_artifacts WHERE run_id=$1 AND kind='approval-grant'`, run.ID).Scan(&artifacts); err != nil || artifacts != 0 {
		t.Fatal("denial created an approval grant", err)
	}
}

func TestApprovalGrantAndTransitionRollbackTogether(t *testing.T) {
	for _, failure := range []string{"artifact-conflict", "audit-unavailable"} {
		t.Run(failure, func(t *testing.T) {
			store := testStore(t)
			executor, stack := fixtureExecutor(t, store)
			run := planFixture(t, executor, stack)
			switch failure {
			case "artifact-conflict":
				if err := store.SaveArtifact(context.Background(), run.ID, "approval-grant", []byte("already sealed")); err != nil {
					t.Fatal(err)
				}
			case "audit-unavailable":
				if _, err := store.db.Exec(`
CREATE FUNCTION reject_approval_audit() RETURNS trigger LANGUAGE plpgsql AS
$$ BEGIN
 IF NEW.document->>'action' = 'run.approve' THEN
  RAISE EXCEPTION 'fixture audit unavailable';
 END IF;
 RETURN NEW;
END; $$;
CREATE TRIGGER reject_approval_audit BEFORE INSERT ON platform_audit
FOR EACH ROW EXECUTE FUNCTION reject_approval_audit();`); err != nil {
					t.Fatal(err)
				}
			}
			server := fixtureApprovalServer(executor, Actor{Subject: "bob", Groups: []string{"reviewers"}, ExpiresAt: time.Now().Add(time.Minute)})
			response := decideFixture(server, run, "approve", run.PlanDigest)
			if response.Code != http.StatusServiceUnavailable {
				t.Fatalf("non-atomic approval succeeded: %d %s", response.Code, response.Body.String())
			}
			current, err := store.Run(context.Background(), run.ID)
			if err != nil || current.Status != "AwaitingApproval" || current.ApprovedBy != "" ||
				current.ApprovalExpires == nil || !current.ApprovalExpires.Equal(*run.ApprovalExpires) {
				t.Fatalf("approval state partially committed: %+v %v", current, err)
			}
			currentStack, err := store.Stack(context.Background(), stack.ID)
			if err != nil || currentStack.Status != "AwaitingApproval" {
				t.Fatal("stack status partially committed", currentStack.Status, err)
			}
			var approvals int
			if err := store.db.QueryRow(`SELECT count(*) FROM platform_audit WHERE document->>'runId'=$1 AND document->>'action'='run.approve'`, run.ID).Scan(&approvals); err != nil || approvals != 0 {
				t.Fatal("approval audit partially committed", approvals, err)
			}
			raw, err := store.Artifact(context.Background(), run.ID, "approval-grant")
			if failure == "audit-unavailable" && !errors.Is(err, sql.ErrNoRows) {
				t.Fatal("grant survived rolled-back audit", string(raw), err)
			}
			if failure == "artifact-conflict" && (err != nil || string(raw) != "already sealed") {
				t.Fatal("existing immutable grant changed", err)
			}
		})
	}
}

func TestWorkerRevalidatesApprovalBeforePreparationAndApply(t *testing.T) {
	for _, failure := range []string{"missing-grant", "missing-callback", "config-changed", "bindings-removed", "config-changed-after-prepare", "expired-in-queue"} {
		t.Run(failure, func(t *testing.T) {
			store := testStore(t)
			executor, stack := fixtureExecutor(t, store)
			run := planFixture(t, executor, stack)
			actorExpiry := time.Now().Add(time.Hour)
			if failure == "expired-in-queue" {
				actorExpiry = time.Now().Add(2 * time.Second)
			}
			if failure == "missing-grant" {
				var err error
				run, err = store.UpdateRun(context.Background(), run.ID, "fixture", "test.legacy-approval", func(r *Run, _ *Stack) error {
					r.Status, r.ApprovedBy = "Approved", "bob"
					return nil
				})
				if err != nil {
					t.Fatal(err)
				}
			} else {
				run = approveFixture(t, executor, run, Actor{Subject: "bob", Groups: []string{"reviewers"}, ExpiresAt: actorExpiry})
			}
			run = dispatchApplyFixture(t, store, run)
			switch failure {
			case "missing-callback":
				executor.AuthorizeApproval = nil
			case "config-changed":
				executor.AuthorizeApproval = func(grant ApprovalGrant, _ Run, _ Stack) error {
					if grant.ContextDigest != "authority-v2" {
						return errors.New("authority configuration changed")
					}
					return nil
				}
			case "bindings-removed":
				executor.AuthorizeApproval = func(grant ApprovalGrant, current Run, stack Stack) error {
					return access.AuthorizeBindings(nil, access.Principal{Subject: grant.Subject, Groups: grant.Groups, ExpiresAt: grant.ExpiresAt},
						access.Approve, stack.Team, stack.Namespace, current.RequestedBy)
				}
			case "config-changed-after-prepare":
				authority := "authority-v1"
				original := executor.AuthorizeApproval
				executor.AuthorizeApproval = func(grant ApprovalGrant, current Run, stack Stack) error {
					if grant.ContextDigest != authority {
						return errors.New("authority configuration changed during preparation")
					}
					return original(grant, current, stack)
				}
				policy := executor.Policy
				executor.Policy = func(ctx context.Context, stack Stack, plan json.RawMessage) (PolicyResult, error) {
					authority = "authority-v2"
					return policy(ctx, stack, plan)
				}
			case "expired-in-queue":
				<-time.After(time.Until(actorExpiry) + 10*time.Millisecond)
			}
			dir, err := executor.workspace(stack)
			if err != nil {
				t.Fatal(err)
			}
			before, err := os.ReadFile(filepath.Join(dir, "commands"))
			if err != nil {
				t.Fatal(err)
			}
			if err := executor.Execute(context.Background(), run.ID, "apply"); err == nil {
				t.Fatal("worker applied an invalid approval grant")
			}
			after, err := os.ReadFile(filepath.Join(dir, "commands"))
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(after), "\napply ") {
				t.Fatal("engine apply executed despite revoked approval")
			}
			if failure != "config-changed-after-prepare" && !bytes.Equal(before, after) {
				t.Fatal("engine preparation ran before approval validation")
			}
			current, err := store.Run(context.Background(), run.ID)
			if err != nil || current.Status != "Blocked" {
				t.Fatalf("invalid approval did not fail closed: %+v %v", current, err)
			}
			if err := executor.Execute(context.Background(), run.ID, "apply"); err == nil {
				t.Fatal("failed approval validation allowed a process replay")
			}
		})
	}
}

func TestApprovalGrantRejectsReplayAndLifetimeExpansion(t *testing.T) {
	now := time.Now()
	expiry := now.Add(time.Hour)
	grant := ApprovalGrant{Subject: "bob", Groups: []string{"reviewers"}, ExpiresAt: expiry,
		ContextDigest: "authority-v1", RunID: "run-original", PlanDigest: "saved-plan", RequestedBy: "alice"}
	run := Run{ID: grant.RunID, PlanDigest: grant.PlanDigest, RequestedBy: "alice", ApprovedBy: "bob", ApprovalExpires: &expiry}
	for _, tt := range []struct {
		name   string
		change func(*ApprovalGrant, *Run)
	}{
		{"different run", func(g *ApprovalGrant, _ *Run) { g.RunID = "another-run" }},
		{"different plan", func(g *ApprovalGrant, _ *Run) { g.PlanDigest = "another-plan" }},
		{"different approver", func(g *ApprovalGrant, _ *Run) { g.Subject = "mallory" }},
		{"self approval", func(g *ApprovalGrant, r *Run) { g.Subject, r.ApprovedBy = "alice", "alice" }},
		{"missing requester binding", func(g *ApprovalGrant, _ *Run) { g.RequestedBy = "" }},
		{"machine requester without a human", func(_ *ApprovalGrant, r *Run) { r.RequestedBy = ManifestRequester }},
		{"machine review requester changed", func(_ *ApprovalGrant, r *Run) {
			r.RequestedBy, r.ReviewRequestedBy = ManifestRequester, "mallory"
		}},
		{"missing authority", func(g *ApprovalGrant, _ *Run) { g.ContextDigest = "" }},
		{"missing grant expiry", func(g *ApprovalGrant, _ *Run) { g.ExpiresAt = time.Time{} }},
		{"expired grant", func(g *ApprovalGrant, _ *Run) { g.ExpiresAt = now }},
		{"missing run expiry", func(_ *ApprovalGrant, r *Run) { r.ApprovalExpires = nil }},
		{"expired run approval", func(_ *ApprovalGrant, r *Run) { expiry := now; r.ApprovalExpires = &expiry }},
		{"expanded approval lifetime", func(_ *ApprovalGrant, r *Run) { later := expiry.Add(time.Minute); r.ApprovalExpires = &later }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			g, r := grant, run
			tt.change(&g, &r)
			if err := validateApprovalGrant(g, r, now); err == nil {
				t.Fatal("invalid or replayed approval accepted")
			}
		})
	}
	if err := validateApprovalGrant(grant, run, now); err != nil {
		t.Fatal("valid matching approval denied", err)
	}
	shorter := now.Add(time.Minute)
	run.ApprovalExpires = &shorter
	if err := validateApprovalGrant(grant, run, now); err != nil {
		t.Fatal("shortened approval lifetime denied", err)
	}
}
