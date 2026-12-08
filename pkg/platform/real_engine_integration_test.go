package platform

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/galleybytes/infrakube/pkg/platform/access"
	"github.com/galleybytes/infrakube/pkg/platform/policy"
)

type realEngineFixture struct {
	store         *Store
	admin         *Administration
	config        ExecutionConfig
	workers       map[string]*Executor
	api           *httptest.Server
	tokens        map[string]string
	secret        string
	secretVersion string
}

func TestRealEngineReadiness(t *testing.T) {
	if os.Getenv("INFRAKUBE_TEST_REAL_ENGINES") != "1" {
		t.Skip("run python3 hack/platform-readiness.py to exercise both real engines")
	}
	if os.Getenv("INFRAKUBE_TEST_DATABASE_URL") == "" {
		t.Fatal("real-engine readiness requires its isolated PostgreSQL fixture")
	}
	for _, engine := range []string{"terraform", "tofu"} {
		t.Run(engine, func(t *testing.T) {
			path := os.Getenv("INFRAKUBE_TEST_" + strings.ToUpper(engine))
			if !filepath.IsAbs(path) {
				t.Fatal("readiness requires an absolute real engine path for", engine)
			}
			for _, scenario := range []struct {
				name string
				run  func(*testing.T, *realEngineFixture)
			}{
				{"create-update-noop-and-drift", realEngineLifecycle},
				{"signed-identities-and-permission-matrix", realEnginePermissions},
				{"independent-and-scoped-self-approval", realEngineApprovals},
				{"delegated-module-policy-and-global-boundary", realEngineModulePolicy},
				{"module-revision-isolation-and-conflicts", realEngineModuleIsolation},
				{"concurrent-approval-and-explicit-denial", realEngineConcurrentDecisions},
				{"deletion-and-replacement-safeguards", realEngineDeletion},
				{"approval-revocation-before-apply", realEngineRevocation},
				{"artifact-tampering-blocks-apply", realEngineTampering},
				{"invalid-input-and-safe-retry", realEngineInvalidInput},
				{"native-state-backup-restore-and-recovery", realEngineBackupRecovery},
				{"request-rate-enforcement", realEngineRateLimit},
			} {
				t.Run(scenario.name, func(t *testing.T) {
					scenario.run(t, newRealEngineFixture(t, engine, path))
				})
			}
		})
	}
}

func newRealEngineFixture(t *testing.T, engine, path string) *realEngineFixture {
	t.Helper()
	store := testStore(t)
	moduleDirectory := t.TempDir()
	for _, name := range []string{"main.tf", ".terraform.lock.hcl"} {
		body, err := os.ReadFile(filepath.Join("testdata", "local-data", name))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(moduleDirectory, name), body, 0600); err != nil {
			t.Fatal(err)
		}
	}
	versionCommand := exec.Command(path, "version", "-json")
	versionCommand.Env = append(os.Environ(), "CHECKPOINT_DISABLE=1")
	versionJSON, err := versionCommand.Output()
	var version struct {
		Version string `json:"terraform_version"`
	}
	if err != nil || json.Unmarshal(versionJSON, &version) != nil || version.Version == "" {
		t.Fatal("cannot verify real engine version", engine, err)
	}
	module := CatalogModule{Module: Module{Release: "fixture-v1", Engines: []string{"terraform", "tofu"},
		Inputs: map[string]string{"items": "1", "value": "initial", "replace_key": "initial"}},
		Directory: moduleDirectory, PublicAttributes: []string{"input", "output", "triggers_replace"},
		SecretVariables: []string{"fixture_secret"}, PublicSourceFiles: []string{"main.tf"}}
	f := &realEngineFixture{store: store, secret: newID("private-fixture"), secretVersion: "version-1",
		tokens: map[string]string{}, workers: map[string]*Executor{},
		config: ExecutionConfig{DataDirectory: t.TempDir(), EnginePaths: map[string]string{engine: path},
			EngineVersions: map[string]string{engine: version.Version}, TimeoutSeconds: 60, ApprovalTTLMinutes: 30,
			MaxConcurrentRuns: 2, SeparateApprover: true,
			Modules: map[string]CatalogModule{"local-data": module, "other-data": module},
			Tenants: map[string]string{"tenant-a": "team-a", "tenant-b": "team-b"},
			Destinations: map[string]Destination{
				"tenant-a": {Environment: "staging", Account: "local", Region: "local"},
				"tenant-b": {Environment: "production", Account: "local", Region: "local"}},
			AllowedSecrets:      map[string][]string{"tenant-a": {"fixture-secret"}, "tenant-b": {"fixture-secret"}},
			WorkerDatabaseRoles: map[string]string{}}}
	if err := f.config.Validate(); err != nil {
		t.Fatal(err)
	}
	issuer, tokens := realEngineIdentities(t)
	f.tokens = tokens
	f.admin = &Administration{Store: store, Config: f.config, Authority: issuer + ":readiness-client",
		Bindings: []access.Binding{
			{Group: "platform-admins", Role: access.Admin, Teams: []string{"*"}, Namespaces: []string{"*"}},
			{Group: "viewers", Role: access.Viewer, Teams: []string{"team-a"}, Namespaces: []string{"tenant-a"}},
			{Group: "operators", Role: access.Operator, Teams: []string{"team-a"}, Namespaces: []string{"tenant-a"}},
			{Group: "reviewers", Role: access.Approver, Teams: []string{"team-a"}, Namespaces: []string{"tenant-a"}},
			{Group: "scoped-admins", Role: access.Admin, Teams: []string{"team-a"}, Namespaces: []string{"tenant-a"},
				Environments: []string{"staging"}, Modules: []string{"local-data"}},
		},
		PlanPolicy: policy.Config{AllowedEngines: []string{engine}, AllowedModules: []string{"local-data", "other-data"}, MaxChanges: 3}}
	if err := f.admin.Initialize(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, namespace := range []string{"tenant-a", "tenant-b"} {
		worker, role, _ := isolationWorker(t, store, namespace)
		f.config.WorkerDatabaseRoles[namespace] = role
		authority := *f.admin
		authority.Store = worker
		f.workers[namespace] = &Executor{Store: worker, Config: f.config, Policy: authority.Check,
			AuthorizeApproval: func(grant ApprovalGrant, run Run, stack Stack) error {
				return authority.AuthorizeApproval(context.Background(), grant, run, stack)
			}, ResolveSecret: func(_ context.Context, actualNamespace string, ref SecretKeyReference) (string, string, error) {
				if actualNamespace != namespace || ref.Name != "fixture-secret" || ref.Key != "value" {
					return "", "", fmt.Errorf("fixture secret crossed its namespace or reference")
				}
				return f.secret, f.secretVersion, nil
			}}
	}
	auth, err := access.New(context.Background(), access.Config{Issuer: issuer, ClientID: "readiness-client",
		RedirectURL: "http://127.0.0.1:8080/auth/callback", AllowInsecureLoopback: true})
	if err != nil {
		t.Fatal(err)
	}
	server := &Server{Store: store, Config: f.config, Administration: f.admin, Policy: f.admin.Check,
		Authenticate: func(r *http.Request) (Actor, error) {
			principal, err := auth.Authenticate(r)
			return Actor{Subject: principal.Subject, Groups: principal.Groups, ExpiresAt: principal.ExpiresAt}, err
		},
		// Workers in this fixture execute synchronously and have no remote operations.
		RecoverySafe: func(context.Context, Run, Stack) error { return nil }}
	f.api = httptest.NewServer(server)
	t.Cleanup(f.api.Close)
	return f
}

func realEngineIdentities(t *testing.T) (string, map[string]string) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	var issuer *httptest.Server
	issuer = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			writeJSON(w, 200, map[string]any{"issuer": issuer.URL, "authorization_endpoint": issuer.URL + "/authorize",
				"token_endpoint": issuer.URL + "/token", "jwks_uri": issuer.URL + "/keys",
				"id_token_signing_alg_values_supported": []string{"RS256"}})
		case "/keys":
			writeJSON(w, 200, map[string]any{"keys": []map[string]string{{"kty": "RSA", "use": "sig", "alg": "RS256",
				"kid": "readiness", "n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()), "e": "AQAB"}}})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(issuer.Close)
	tokens := map[string]string{}
	for user, groups := range map[string][]string{
		"admin": {"platform-admins"}, "scoped-admin": {"scoped-admins"}, "viewer": {"viewers"},
		"operator": {"operators"}, "reviewer": {"reviewers"}, "dual-role": {"operators", "reviewers"},
		"owner": {"module-owners"}, "editor": {"module-editors"}, "outsider": {"unassigned"},
		"lookalike": {"org:platform-admins"}, "expired": {"platform-admins"}, "wrong-audience": {"platform-admins"},
	} {
		expiry := time.Now().Add(time.Hour)
		audience := "readiness-client"
		if user == "expired" {
			expiry = time.Now().Add(-time.Hour)
		}
		if user == "wrong-audience" {
			audience = "different-client"
		}
		claims, err := json.Marshal(map[string]any{"iss": issuer.URL, "aud": audience, "sub": user,
			"exp": expiry.Unix(), "iat": time.Now().Add(-2 * time.Hour).Unix(), "groups": groups})
		if err != nil {
			t.Fatal(err)
		}
		body := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","kid":"readiness"}`)) + "." +
			base64.RawURLEncoding.EncodeToString(claims)
		hash := sha256.Sum256([]byte(body))
		signature, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, hash[:])
		if err != nil {
			t.Fatal(err)
		}
		tokens[user] = body + "." + base64.RawURLEncoding.EncodeToString(signature)
	}
	tokens["forged"] = tokens["admin"] + "invalid"
	return issuer.URL, tokens
}

func (f *realEngineFixture) request(t *testing.T, user, method, path string, body any) (int, []byte) {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	request, err := http.NewRequest(method, f.api.URL+"/api/v1"+path, bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	if user != "" {
		token, ok := f.tokens[user]
		if !ok {
			t.Fatal("unknown fixture identity", user)
		}
		request.Header.Set("Authorization", "Bearer "+token)
	}
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-Actor", "admin")
	request.Header.Set("X-Groups", "platform-admins")
	client := *f.api.Client()
	client.Timeout = 10 * time.Second
	response, err := client.Do(request)
	if err != nil {
		t.Fatal("fixture HTTP request failed", err)
	}
	defer response.Body.Close()
	out, err := io.ReadAll(io.LimitReader(response.Body, 2<<20))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(out, []byte(f.secret)) {
		t.Fatal("fixture secret escaped through a public API response", method, path)
	}
	return response.StatusCode, out
}

func (f *realEngineFixture) call(t *testing.T, user, method, path string, body any, status int, out any) []byte {
	t.Helper()
	got, raw := f.request(t, user, method, path, body)
	if got != status {
		t.Fatalf("%s %s as %s returned %d, want %d: %s", method, path, user, got, status, raw)
	}
	if out != nil {
		if err := json.Unmarshal(raw, out); err != nil {
			t.Fatal("invalid fixture API response", err)
		}
	}
	return raw
}

func (f *realEngineFixture) stack(t *testing.T, id, namespace, module string) Stack {
	t.Helper()
	destination := f.config.Destinations[namespace]
	var engine string
	for name := range f.config.EnginePaths {
		engine = name
	}
	stack := Stack{ID: id, Name: id, Namespace: namespace, Team: f.config.Tenants[namespace],
		Environment: destination.Environment, Account: destination.Account, Region: destination.Region,
		Engine: engine, Module: module, Release: "fixture-v1", Ownership: "api", Inputs: map[string]string{},
		SecretInputs: map[string]SecretKeyReference{"fixture_secret": {Name: "fixture-secret", Key: "value"}}}
	return f.configure(t, stack)
}

func (f *realEngineFixture) configure(t *testing.T, stack Stack) Stack {
	t.Helper()
	var out Stack
	f.call(t, "admin", "POST", "/stacks", stack, 201, &out)
	return out
}

func (f *realEngineFixture) run(t *testing.T, stack Stack, user, kind, expected string) Run {
	t.Helper()
	var run Run
	f.call(t, user, "POST", "/stacks/"+stack.ID+"/runs", CreateRunRequest{Kind: kind}, 201, &run)
	_, err := f.store.UpdateRun(context.Background(), run.ID, "fixture-scheduler", "test.dispatch", func(r *Run, _ *Stack) error {
		if r.Status != "Queued" {
			return ErrConflict
		}
		r.Status = "Planning"
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	executionErr := f.workers[stack.Namespace].Execute(context.Background(), run.ID, "plan")
	f.call(t, "admin", "GET", "/runs/"+run.ID, nil, 200, &run)
	if run.Status != expected || executionErr != nil && expected != "Failed" {
		t.Fatalf("real engine planning: status %s, expected %s, error %v, category %s", run.Status, expected, executionErr, run.FailureCategory)
	}
	return run
}

func (f *realEngineFixture) approve(t *testing.T, user string, run Run) Run {
	t.Helper()
	var out Run
	f.call(t, user, "POST", "/runs/"+run.ID+"/approve", DecisionRequest{PlanDigest: run.PlanDigest}, 200, &out)
	return out
}

func (f *realEngineFixture) apply(t *testing.T, stack Stack, run Run, expected string) Run {
	t.Helper()
	dispatchApplyFixture(t, f.store, run)
	err := f.workers[stack.Namespace].Execute(context.Background(), run.ID, "apply")
	var current Run
	f.call(t, "admin", "GET", "/runs/"+run.ID, nil, 200, &current)
	if current.Status != expected || err != nil && expected == "Succeeded" {
		t.Fatalf("real engine apply: status %s, expected %s, error %v", current.Status, expected, err)
	}
	return current
}

func (f *realEngineFixture) global(t *testing.T, change func(*AdministrationSettings)) AdministrationSnapshot {
	t.Helper()
	var document AdministrationSnapshot
	f.call(t, "admin", "GET", "/admin/settings", nil, 200, &document)
	change(&document.AdministrationSettings)
	f.call(t, "admin", "PUT", "/admin/settings", document.AdministrationSettings, 200, &document)
	return document
}

func (f *realEngineFixture) module(t *testing.T, user, module string, change func(*ModuleSettings)) ModuleAdministrationView {
	t.Helper()
	var document ModuleAdministrationView
	f.call(t, user, "GET", "/modules/"+module+"/settings", nil, 200, &document)
	change(&document.ModuleSettings)
	f.call(t, user, "PUT", "/modules/"+module+"/settings", struct {
		ModuleSettings
		GlobalRevision int64 `json:"globalRevision"`
	}{document.ModuleSettings, document.GlobalRevision}, 200, &document)
	return document
}

func (f *realEngineFixture) state(t *testing.T, stack Stack) ([]byte, int) {
	t.Helper()
	path := filepath.Join(f.config.DataDirectory, "stacks", stack.ID, "terraform.tfstate")
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil, 0
	}
	if err != nil {
		t.Fatal(err)
	}
	var state struct {
		Resources []struct {
			Instances []json.RawMessage `json:"instances"`
		} `json:"resources"`
	}
	if err := json.Unmarshal(raw, &state); err != nil {
		t.Fatal("invalid native engine state", err)
	}
	count := 0
	for _, resource := range state.Resources {
		count += len(resource.Instances)
	}
	return raw, count
}

func (f *realEngineFixture) noApply(t *testing.T, run Run) {
	t.Helper()
	var count int
	if err := f.store.db.QueryRow(`SELECT count(*) FROM platform_audit WHERE document->>'runId'=$1 AND document->>'action'='engine.apply.started'`, run.ID).Scan(&count); err != nil || count != 0 {
		t.Fatal("a blocked or read-only run reached native apply", count, err)
	}
}
