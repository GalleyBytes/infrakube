package platform

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPlanSummaryNeverPublishesUndeclaredOrSensitiveValues(t *testing.T) {
	raw := []byte(`{"format_version":"1.2","resource_changes":[
{"address":"cache.example","change":{"actions":["update"],"before":{"size":"small","password":"old","nested":{"token":"old"},"private":"old"},"after":{"size":"large","password":"new","nested":{"token":"new"},"private":"new"},"before_sensitive":{"nested":{"token":true}},"after_sensitive":{"nested":{"token":true}}}},
{"address":"unchanged.example","change":{"actions":["no-op"],"before_sensitive":false,"after_sensitive":false}}
]}`)
	changes, err := summarize(raw, []string{"size", "password", "nested"})
	if err != nil {
		t.Fatal(err)
	}

	if len(changes) != 1 || string(changes[0].After) != `{"size":"large"}` {
		t.Fatalf("unexpected public summary: %+v", changes)
	}
	serialized, _ := json.Marshal(changes)
	for _, private := range []string{"token", "password", "private"} {
		if strings.Contains(string(serialized), private) {
			t.Fatalf("sensitive field %s escaped", private)
		}
	}
	if _, err := summarize([]byte(`{}`), nil); err == nil {
		t.Fatal("malformed plan accepted")
	}
}

func TestPlanSummaryRedactsUnmarkedDerivedSecretsAndNestedPrivateFields(t *testing.T) {
	raw := []byte(`{"format_version":"1.2","resource_changes":[
{"address":"terraform_data.item","change":{"actions":["update"],
"before":{"output":{"value":"old","secret":"retired-private-value"},"connection":"prefix-current-\"private\"-value-suffix","safe":"small"},
"after":{"output":[{"password":"unmarked"}],"connection":["current-\"private\"-value"],"safe":"large"},
"before_sensitive":false,"after_sensitive":false}}
]}`)
	changes, err := summarize(raw, []string{"output", "connection", "safe"}, `current-"private"-value`)
	if err != nil || len(changes) != 1 || string(changes[0].Before) != `{"safe":"small"}` || string(changes[0].After) != `{"safe":"large"}` {
		t.Fatal("derived secrets escaped without native sensitivity markers", err)
	}
}

func TestCatalogContextBindsSourceInputsAndGeneration(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "main.tf")
	if err := os.WriteFile(filepath.Join(dir, ".terraform.lock.hcl"), []byte("# pinned"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("resource \"terraform_data\" \"cache\" {}"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := ExecutionConfig{Modules: map[string]CatalogModule{"cache": {Directory: dir}}, EngineVersions: map[string]string{"tofu": "1.13.11"}}
	stack := Stack{ID: "cache", Module: "cache", Engine: "tofu", Generation: 1, Inputs: map[string]string{"size": "small"}}
	original, err := cfg.ContextDigest(stack)
	if err != nil {
		t.Fatal(err)
	}
	stack.Inputs["size"] = "large"
	changed, err := cfg.ContextDigest(stack)
	if err != nil || original == changed {
		t.Fatal("input change did not invalidate context")
	}
	stack.Inputs["size"] = "small"
	module := cfg.Modules["cache"]
	module.Inputs = map[string]string{"size": "changed-default"}
	cfg.Modules["cache"] = module
	changed, err = cfg.ContextDigest(stack)
	if err != nil || original == changed {
		t.Fatal("catalog default change did not invalidate context")
	}
	module.Inputs = nil
	cfg.Modules["cache"] = module
	if err := os.WriteFile(path, []byte("resource \"terraform_data\" \"different\" {}"), 0600); err != nil {
		t.Fatal(err)
	}
	changed, err = cfg.ContextDigest(stack)
	if err != nil || original == changed {
		t.Fatal("module source change did not invalidate context")
	}
	if err := os.Symlink(filepath.Join(t.TempDir(), "outside.tf"), filepath.Join(dir, "alias.tf")); err != nil {
		t.Fatal(err)
	}
	if _, err := cfg.ContextDigest(stack); err == nil {
		t.Fatal("catalog link outside its approved directory accepted")
	}
}

func TestProjectedCatalogHasSameDigestAsOrdinaryFiles(t *testing.T) {
	plain, projected := t.TempDir(), t.TempDir()
	data := filepath.Join(projected, "..2026_test")
	if err := os.Mkdir(data, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("..2026_test", filepath.Join(projected, "..data")); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"main.tf", ".terraform.lock.hcl"} {
		for _, directory := range []string{plain, data} {
			if err := os.WriteFile(filepath.Join(directory, name), []byte("# approved source"), 0600); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Symlink(filepath.Join("..data", name), filepath.Join(projected, name)); err != nil {
			t.Fatal(err)
		}
	}
	want, err := moduleDigest(plain, ".terraform.lock.hcl")
	if err != nil {
		t.Fatal(err)
	}
	got, err := moduleDigest(projected, ".terraform.lock.hcl")
	if err != nil || got != want {
		t.Fatalf("projected source digest differs: %s %s %v", got, want, err)
	}
}

func TestSecretBindingsAreValidatedWithoutPlainInputs(t *testing.T) {
	cfg := ExecutionConfig{
		EnginePaths:    map[string]string{"tofu": "/usr/local/bin/tofu"},
		Tenants:        map[string]string{"catalog": "catalog"},
		AllowedSecrets: map[string][]string{"catalog": {"approved"}},
		Modules: map[string]CatalogModule{"cache": {
			Module:          Module{Release: "v1", Engines: []string{"tofu"}},
			SecretVariables: []string{"password"},
		}},
	}
	stack := Stack{ID: "cache", Name: "cache", Team: "catalog", Namespace: "catalog",
		Module: "cache", Release: "v1", Engine: "tofu", Ownership: "git",
		Environment: "prod", Account: "test", Region: "local",
		SecretInputs: map[string]SecretKeyReference{"password": {Name: "unapproved", Key: "password"}},
	}
	if err := cfg.ValidateStack(stack); err == nil {
		t.Fatal("unapproved secret accepted when plain inputs were empty")
	}
	stack.SecretInputs["password"] = SecretKeyReference{Name: "approved", Key: "password"}
	if err := cfg.ValidateStack(stack); err != nil {
		t.Fatal(err)
	}
	stack.SecretInputs["namespace"] = SecretKeyReference{Name: "approved", Key: "password"}
	if err := cfg.ValidateStack(stack); err == nil {
		t.Fatal("unapproved secret variable accepted")
	}
}

func TestEngineLockSelectionUsesCanonicalWorkspaceName(t *testing.T) {
	directory := t.TempDir()
	for name, content := range map[string]string{
		"main.tf": "# shared root", ".terraform.lock.hcl": "# terraform", ".tofu.lock.hcl": "# opentofu",
	} {
		if err := os.WriteFile(filepath.Join(directory, name), []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	files, err := moduleFiles(directory, ".tofu.lock.hcl")
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 2 || files[0].name != ".terraform.lock.hcl" {
		t.Fatal("engine lock was not mapped to its canonical workspace name")
	}
	body, err := os.ReadFile(files[0].path)
	if err != nil || string(body) != "# opentofu" {
		t.Fatal("wrong engine provider lock selected", err)
	}
}

func TestWorkerIsIsolatedAndNeverRetries(t *testing.T) {
	cfg := ExecutionConfig{Image: "infrakube:test", Namespace: "control", ServiceAccount: "stack-worker",
		DataDirectory: "/data", TimeoutSeconds: 300, VolumeClaim: "state", ConfigMap: "config", Secret: "worker"}
	job := (&Scheduler{Config: cfg}).Job(Run{ID: "run-123"}, "apply", Stack{ID: "cache", Namespace: "team-cache"})
	if job.Namespace != "team-cache" || *job.Spec.BackoffLimit != 0 || job.Spec.Template.Spec.RestartPolicy != "Never" {
		t.Fatal("worker isolation or replay protection missing")
	}
	pod := job.Spec.Template.Spec
	if !*pod.SecurityContext.RunAsNonRoot || pod.ServiceAccountName != "stack-worker" ||
		*pod.Containers[0].SecurityContext.AllowPrivilegeEscalation ||
		!*pod.Containers[0].SecurityContext.ReadOnlyRootFilesystem {
		t.Fatal("worker security context is unsafe")
	}
}
