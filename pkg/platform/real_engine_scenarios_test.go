package platform

import (
	"bytes"
	"context"
	"crypto/rand"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/galleybytes/infrakube/pkg/platform/access"
	"github.com/galleybytes/infrakube/pkg/platform/policy"
)

func realEngineLifecycle(t *testing.T, f *realEngineFixture) {
	stack := f.stack(t, "lifecycle", "tenant-a", "local-data")
	run := f.run(t, stack, "operator", "plan", "AwaitingApproval")
	if len(run.Changes) != 1 || strings.Join(run.Changes[0].Actions, ",") != "create" {
		t.Fatal("real initial plan did not contain exactly one resource creation")
	}
	private, err := f.store.Artifact(context.Background(), run.ID, "plan-json")
	if err != nil || !bytes.Contains(private, []byte(f.secret)) {
		t.Fatal("sensitive fixture did not reach the encrypted private plan", err)
	}
	var ciphertext []byte
	if err := f.store.db.QueryRow(`SELECT content FROM platform_artifacts WHERE run_id=$1 AND kind='plan-json'`, run.ID).Scan(&ciphertext); err != nil ||
		bytes.Contains(ciphertext, []byte(f.secret)) {
		t.Fatal("private plan was not encrypted at rest", err)
	}
	for _, path := range []string{"/runs/" + run.ID, "/runs/" + run.ID + "/plan", "/runs/" + run.ID + "/logs"} {
		f.call(t, "viewer", "GET", path, nil, 200, nil)
		f.call(t, "outsider", "GET", path, nil, 404, nil)
	}
	for _, user := range []string{"viewer", "operator"} {
		f.call(t, user, "POST", "/runs/"+run.ID+"/approve", DecisionRequest{PlanDigest: run.PlanDigest}, 403, nil)
	}
	f.call(t, "reviewer", "POST", "/runs/"+run.ID+"/approve", DecisionRequest{PlanDigest: strings.Repeat("0", 64)}, 409, nil)
	approved := f.approve(t, "reviewer", run)
	finished := f.apply(t, stack, approved, "Succeeded")
	if finished.PlanDigest != run.PlanDigest || finished.ApprovalMode != "independent" {
		t.Fatal("applied plan lost its immutable digest or independent approval")
	}
	binary, err := f.store.Artifact(context.Background(), run.ID, "plan")
	if err != nil || digest(binary) != run.PlanDigest {
		t.Fatal("saved native plan no longer matches approved bytes", err)
	}
	if _, count := f.state(t, stack); count != 1 {
		t.Fatal("real engine did not create its native-state resource")
	}
	f.call(t, "reviewer", "POST", "/runs/"+run.ID+"/approve", DecisionRequest{PlanDigest: run.PlanDigest}, 409, nil)
	if err := f.workers[stack.Namespace].Execute(context.Background(), run.ID, "apply"); err == nil {
		t.Fatal("completed native apply was replayed")
	}

	stack.Inputs["value"] = "updated"
	stack = f.configure(t, stack)
	update := f.run(t, stack, "operator", "plan", "AwaitingApproval")
	if len(update.Changes) != 1 || strings.Join(update.Changes[0].Actions, ",") != "update" {
		t.Fatal("real input change did not produce an update")
	}
	f.apply(t, stack, f.approve(t, "reviewer", update), "Succeeded")
	noop := f.run(t, stack, "operator", "plan", "AwaitingApproval")
	if len(noop.Changes) != 0 {
		t.Fatal("converged native state did not yield an empty plan")
	}
	var evidence PlanEvidence
	f.call(t, "viewer", "GET", "/runs/"+noop.ID+"/plan", nil, 200, &evidence)
	if evidence.ResourceCount != 1 || len(evidence.UnchangedResources) != 1 {
		t.Fatal("no-op plan lost its actual resource inventory")
	}
	f.apply(t, stack, f.approve(t, "reviewer", noop), "Succeeded")
	drift := f.run(t, stack, "operator", "drift", "Succeeded")
	f.noApply(t, drift)
	before, _ := f.state(t, stack)
	stack.Inputs["value"] = "desired-but-not-applied"
	stack = f.configure(t, stack)
	drift = f.run(t, stack, "operator", "drift", "Drifted")
	f.noApply(t, drift)
	after, _ := f.state(t, stack)
	if !bytes.Equal(before, after) {
		t.Fatal("read-only drift detection mutated native state")
	}
	f.call(t, "reviewer", "POST", "/runs/"+drift.ID+"/approve", DecisionRequest{PlanDigest: drift.PlanDigest}, 409, nil)
}

func realEnginePermissions(t *testing.T, f *realEngineFixture) {
	first := f.stack(t, "scope-a", "tenant-a", "local-data")
	second := f.stack(t, "scope-b", "tenant-b", "other-data")
	f.module(t, "admin", "local-data", func(settings *ModuleSettings) {
		settings.OwnerGroups, settings.EditorGroups = []string{"module-owners"}, []string{"module-editors"}
	})
	for _, test := range []struct {
		user              string
		read, operate     bool
		module, configure bool
	}{
		{"admin", true, true, true, true},
		{"scoped-admin", true, true, false, false},
		{"viewer", true, false, false, false},
		{"operator", true, true, false, false},
		{"reviewer", true, false, false, false},
		{"dual-role", true, true, false, false},
		{"owner", false, false, true, false},
		{"editor", false, false, true, false},
		{"outsider", false, false, false, false},
		{"lookalike", false, false, false, false},
	} {
		t.Run(test.user, func(t *testing.T) {
			status := 404
			if test.read {
				status = 200
			}
			var visible struct {
				Stack
				Capabilities StackCapabilities `json:"capabilities"`
			}
			f.call(t, test.user, "GET", "/stacks/"+first.ID, nil, status, &visible)
			if test.read && visible.Capabilities.Operate != test.operate {
				t.Fatal("server action capability differs from expected role")
			}
			var fleet Page[Stack]
			f.call(t, test.user, "GET", "/stacks?limit=1&offset=0&team=team-a", nil, 200, &fleet)
			if test.read && fleet.Total != 1 || !test.read && fleet.Total != 0 {
				t.Fatal("fleet pagination exposed another identity's scope")
			}
			status = 404
			if test.configure {
				status = 200
			}
			f.call(t, test.user, "GET", "/stacks/"+second.ID, nil, status, nil)
			status = 403
			if test.module {
				status = 200
			}
			f.call(t, test.user, "GET", "/modules/local-data/settings", nil, status, nil)
			status = 403
			if test.configure {
				status = 200
			}
			f.call(t, test.user, "GET", "/admin/settings", nil, status, nil)
			if !test.operate {
				status = 403
				if !test.read {
					status = 404
				}
				f.call(t, test.user, "POST", "/stacks/"+first.ID+"/runs", CreateRunRequest{}, status, nil)
			}
		})
	}
	for _, user := range []string{"", "expired", "wrong-audience", "forged"} {
		f.call(t, user, "GET", "/me", nil, 401, nil)
	}
	worker := f.workers[first.Namespace].Store
	if _, err := worker.Stack(context.Background(), second.ID); err != ErrNotFound {
		t.Fatal("real engine worker role could read another namespace", err)
	}
	for _, statement := range []string{
		`UPDATE platform_administration SET revision=revision+1`,
		`UPDATE platform_module_administration SET revision=revision+1`,
	} {
		if _, err := worker.db.Exec(statement); err == nil {
			t.Fatal("real worker database role could modify authorization")
		}
	}
}

func realEngineApprovals(t *testing.T, f *realEngineFixture) {
	stack := f.stack(t, "self-approval", "tenant-a", "local-data")
	run := f.run(t, stack, "dual-role", "plan", "AwaitingApproval")
	f.call(t, "dual-role", "POST", "/runs/"+run.ID+"/approve", DecisionRequest{PlanDigest: run.PlanDigest}, 403, nil)
	f.global(t, func(settings *AdministrationSettings) {
		settings.ApprovalRules = []ApprovalRule{{Name: "staging-only", Groups: []string{"reviewers", "operators", "viewers"},
			Modules: []string{"local-data"}, Environments: []string{"production"}, Teams: []string{"team-a"}, Namespaces: []string{"tenant-a"}}}
	})
	f.call(t, "dual-role", "POST", "/runs/"+run.ID+"/approve", DecisionRequest{PlanDigest: run.PlanDigest}, 403, nil)
	f.global(t, func(settings *AdministrationSettings) { settings.ApprovalRules[0].Environments = []string{"staging"} })
	for _, user := range []string{"operator", "viewer"} {
		f.call(t, user, "POST", "/runs/"+run.ID+"/approve", DecisionRequest{PlanDigest: run.PlanDigest}, 403, nil)
	}
	approved := f.approve(t, "dual-role", run)
	if approved.ApprovalMode != "policy" {
		t.Fatal("exact scoped self-approval exception was not recorded")
	}
	f.apply(t, stack, approved, "Succeeded")
	for _, user := range []string{"admin", "scoped-admin"} {
		plan := f.run(t, stack, user, "plan", "AwaitingApproval")
		approved := f.approve(t, user, plan)
		if approved.ApprovalMode != "administrator" {
			t.Fatal("administrator self-approval did not retain its mode")
		}
		f.apply(t, stack, approved, "Succeeded")
	}
}

func realEngineModulePolicy(t *testing.T, f *realEngineFixture) {
	stack := f.stack(t, "module-policy", "tenant-a", "local-data")
	f.module(t, "admin", "local-data", func(settings *ModuleSettings) {
		settings.OwnerGroups, settings.EditorGroups = []string{"module-owners"}, []string{"module-editors"}
	})
	var editor ModuleAdministrationView
	f.call(t, "editor", "GET", "/modules/local-data/settings", nil, 200, &editor)
	editor.OwnerGroups = []string{"module-editors"}
	body := struct {
		ModuleSettings
		GlobalRevision int64 `json:"globalRevision"`
	}{editor.ModuleSettings, editor.GlobalRevision}
	f.call(t, "editor", "PUT", "/modules/local-data/settings", body, 403, nil)
	f.call(t, "owner", "GET", "/modules/other-data/settings", nil, 403, nil)
	f.module(t, "editor", "local-data", func(settings *ModuleSettings) {
		settings.PlanPolicy = &policy.Config{AllowedEngines: []string{stack.Engine}, AllowedModules: []string{stack.Module}, MaxChanges: 0}
	})
	denied := f.run(t, stack, "operator", "plan", "Denied")
	if !strings.Contains(strings.Join(denied.PolicyFindings, " "), "Module policy:") {
		t.Fatal("real plan did not report its module-specific rejection")
	}
	f.noApply(t, denied)
	f.module(t, "owner", "local-data", func(settings *ModuleSettings) { settings.PlanPolicy.MaxChanges = 3 })
	allowed := f.run(t, stack, "operator", "plan", "AwaitingApproval")
	f.apply(t, stack, f.approve(t, "reviewer", allowed), "Succeeded")

	for _, test := range []struct {
		name   string
		change func(*policy.Config)
	}{
		{"global-change-limit", func(p *policy.Config) { p.MaxChanges = 0 }},
		{"global-required-tags", func(p *policy.Config) { p.RequiredTags = map[string]string{"owner": "required"} }},
		{"global-module-allowlist", func(p *policy.Config) { p.AllowedModules = []string{"other-data"} }},
		{"global-engine-allowlist", func(p *policy.Config) {
			other := "tofu"
			if stack.Engine == "tofu" {
				other = "terraform"
			}
			p.AllowedEngines = []string{other}
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			f.global(t, func(settings *AdministrationSettings) {
				settings.PlanPolicy = f.admin.PlanPolicy
				test.change(&settings.PlanPolicy)
			})
			stack.Inputs["value"] = test.name
			stack = f.configure(t, stack)
			run := f.run(t, stack, "operator", "plan", "Denied")
			f.noApply(t, run)
		})
	}
	f.global(t, func(settings *AdministrationSettings) { settings.PlanPolicy = f.admin.PlanPolicy })
	f.module(t, "owner", "local-data", func(settings *ModuleSettings) { settings.PlanPolicy = nil })
	run := f.run(t, stack, "operator", "plan", "AwaitingApproval")
	f.apply(t, stack, f.approve(t, "reviewer", run), "Succeeded")
}

func realEngineModuleIsolation(t *testing.T, f *realEngineFixture) {
	first := f.stack(t, "module-a", "tenant-a", "local-data")
	second := f.stack(t, "module-b", "tenant-b", "other-data")
	var before ModuleAdministrationView
	f.call(t, "admin", "GET", "/modules/local-data/settings", nil, 200, &before)
	f.module(t, "admin", "local-data", func(settings *ModuleSettings) { settings.OwnerGroups = []string{"module-owners"} })
	stale := struct {
		ModuleSettings
		GlobalRevision int64 `json:"globalRevision"`
	}{before.ModuleSettings, before.GlobalRevision}
	f.call(t, "admin", "PUT", "/modules/local-data/settings", stale, 409, nil)
	var current ModuleAdministrationView
	f.call(t, "owner", "GET", "/modules/local-data/settings", nil, 200, &current)
	f.global(t, func(settings *AdministrationSettings) {
		settings.ApprovalRules = []ApprovalRule{}
	})
	// A new global revision also fences an unchanged module form.
	f.call(t, "owner", "PUT", "/modules/local-data/settings", struct {
		ModuleSettings
		GlobalRevision int64 `json:"globalRevision"`
	}{current.ModuleSettings, current.GlobalRevision}, 409, nil)
	firstPlan := f.approve(t, "reviewer", f.run(t, first, "operator", "plan", "AwaitingApproval"))
	secondPlan := f.approve(t, "admin", f.run(t, second, "admin", "plan", "AwaitingApproval"))
	f.module(t, "owner", "local-data", func(settings *ModuleSettings) { settings.EditorGroups = []string{"module-editors"} })
	f.apply(t, first, firstPlan, "Blocked")
	f.noApply(t, firstPlan)
	f.apply(t, second, secondPlan, "Succeeded")
	var global AdministrationSnapshot
	f.call(t, "admin", "GET", "/admin/settings", nil, 200, &global)
	if global.Revision != current.GlobalRevision+1 {
		t.Fatal("module edits unexpectedly changed the global revision")
	}
}

func realEngineConcurrentDecisions(t *testing.T, f *realEngineFixture) {
	stack := f.stack(t, "concurrent-review", "tenant-a", "local-data")
	run := f.run(t, stack, "operator", "plan", "AwaitingApproval")
	results := make(chan int, 2)
	for _, user := range []string{"reviewer", "dual-role"} {
		go func() {
			status, _ := f.request(t, user, "POST", "/runs/"+run.ID+"/approve", DecisionRequest{PlanDigest: run.PlanDigest})
			results <- status
		}()
	}
	statuses := []int{}
	for range 2 {
		select {
		case status := <-results:
			statuses = append(statuses, status)
		case <-time.After(15 * time.Second):
			t.Fatal("concurrent approval did not complete")
		}
	}
	sort.Ints(statuses)
	if statuses[0] != 200 || statuses[1] != 409 {
		t.Fatal("concurrent reviews did not produce exactly one atomic approval", statuses)
	}
	var approved Run
	f.call(t, "admin", "GET", "/runs/"+run.ID, nil, 200, &approved)
	f.apply(t, stack, approved, "Succeeded")
	before, _ := f.state(t, stack)
	denied := f.run(t, stack, "operator", "plan", "AwaitingApproval")
	f.call(t, "reviewer", "POST", "/runs/"+denied.ID+"/deny", DecisionRequest{PlanDigest: denied.PlanDigest, Reason: "Explicit release review denial"}, 200, &denied)
	if denied.Status != "Denied" {
		t.Fatal("reviewer denial did not become terminal")
	}
	f.noApply(t, denied)
	f.call(t, "reviewer", "POST", "/runs/"+denied.ID+"/approve", DecisionRequest{PlanDigest: denied.PlanDigest}, 409, nil)
	after, _ := f.state(t, stack)
	if !bytes.Equal(before, after) {
		t.Fatal("explicit denial mutated native state")
	}
}

func realEngineDeletion(t *testing.T, f *realEngineFixture) {
	stack := f.stack(t, "deletions", "tenant-a", "local-data")
	initial := f.run(t, stack, "operator", "plan", "AwaitingApproval")
	f.apply(t, stack, f.approve(t, "reviewer", initial), "Succeeded")
	f.call(t, "admin", "DELETE", "/stacks/"+stack.ID, nil, 404, nil)
	f.call(t, "operator", "POST", "/stacks/"+stack.ID+"/runs", CreateRunRequest{Kind: "destroy"}, 400, nil)
	stack.Inputs["items"] = "0"
	stack = f.configure(t, stack)
	denied := f.run(t, stack, "operator", "plan", "Denied")
	if len(denied.Changes) != 1 || strings.Join(denied.Changes[0].Actions, ",") != "delete" {
		t.Fatal("deletion scenario did not exercise a real native resource delete")
	}
	f.noApply(t, denied)
	f.global(t, func(settings *AdministrationSettings) { settings.PlanPolicy.AllowDeletes = true })
	f.module(t, "admin", stack.Module, func(settings *ModuleSettings) {
		settings.PlanPolicy = &policy.Config{AllowedEngines: []string{stack.Engine}, AllowedModules: []string{stack.Module}, MaxChanges: 3}
	})
	denied = f.run(t, stack, "operator", "plan", "Denied")
	f.noApply(t, denied)
	if _, count := f.state(t, stack); count != 1 {
		t.Fatal("denied deletes or API metadata deletion removed a native resource")
	}
	f.module(t, "admin", stack.Module, func(settings *ModuleSettings) { settings.PlanPolicy.AllowDeletes = true })
	deletion := f.run(t, stack, "operator", "plan", "AwaitingApproval")
	f.apply(t, stack, f.approve(t, "reviewer", deletion), "Succeeded")
	if _, count := f.state(t, stack); count != 0 {
		t.Fatal("approved native delete did not remove the resource from real state")
	}
	stack.Inputs["items"] = "1"
	stack = f.configure(t, stack)
	create := f.run(t, stack, "operator", "plan", "AwaitingApproval")
	f.apply(t, stack, f.approve(t, "reviewer", create), "Succeeded")
	stack.Inputs["replace_key"] = "replacement"
	stack = f.configure(t, stack)
	replacement := f.run(t, stack, "operator", "plan", "Denied")
	if len(replacement.Changes) != 1 || len(replacement.Changes[0].Actions) != 2 {
		t.Fatal("replacement scenario did not exercise native destroy/create")
	}
	f.noApply(t, replacement)
	f.global(t, func(settings *AdministrationSettings) { settings.PlanPolicy.AllowReplacements = true })
	replacement = f.run(t, stack, "operator", "plan", "Denied")
	f.noApply(t, replacement)
	f.module(t, "admin", stack.Module, func(settings *ModuleSettings) { settings.PlanPolicy.AllowReplacements = true })
	replacement = f.run(t, stack, "operator", "plan", "AwaitingApproval")
	f.apply(t, stack, f.approve(t, "reviewer", replacement), "Succeeded")
	if _, count := f.state(t, stack); count != 1 {
		t.Fatal("approved replacement did not leave exactly one native resource")
	}
}

func realEngineRevocation(t *testing.T, original *realEngineFixture) {
	var engine, path string
	for engine, path = range original.config.EnginePaths {
	}
	for _, test := range []struct {
		name     string
		change   func(*testing.T, *realEngineFixture, Run)
		expected string
	}{
		{"global-policy", func(t *testing.T, f *realEngineFixture, _ Run) {
			f.global(t, func(s *AdministrationSettings) { s.PlanPolicy.MaxChanges = 0 })
		}, "Blocked"},
		{"module-policy", func(t *testing.T, f *realEngineFixture, _ Run) {
			f.module(t, "admin", "local-data", func(s *ModuleSettings) {
				s.PlanPolicy = &policy.Config{AllowedEngines: []string{engine}, AllowedModules: []string{"local-data"}, MaxChanges: 0}
			})
		}, "Blocked"},
		{"module-delegation", func(t *testing.T, f *realEngineFixture, _ Run) {
			f.module(t, "admin", "local-data", func(s *ModuleSettings) { s.OwnerGroups = []string{"new-owner"} })
		}, "Blocked"},
		{"approver-role", func(t *testing.T, f *realEngineFixture, _ Run) {
			f.global(t, func(s *AdministrationSettings) {
				for index := range s.Bindings {
					if s.Bindings[index].Group == "reviewers" {
						s.Bindings[index].Role = access.Viewer
					}
				}
			})
		}, "Blocked"},
		{"secret-version", func(_ *testing.T, f *realEngineFixture, _ Run) { f.secretVersion = "rotated" }, "Blocked"},
		{"catalog-source", func(t *testing.T, f *realEngineFixture, _ Run) {
			source := filepath.Join(f.config.Modules["local-data"].Directory, "main.tf")
			file, err := os.OpenFile(source, os.O_APPEND|os.O_WRONLY, 0600)
			if err != nil {
				t.Fatal(err)
			}
			_, writeErr := file.WriteString("\n# catalog content changed after approval\n")
			closeErr := file.Close()
			if writeErr != nil || closeErr != nil {
				t.Fatal("could not update fixture catalog", writeErr, closeErr)
			}
		}, "Stale"},
		{"expired-approval", func(t *testing.T, f *realEngineFixture, run Run) {
			_, err := f.store.UpdateRun(context.Background(), run.ID, "fixture", "test.expire", func(r *Run, _ *Stack) error {
				expired := time.Now().Add(-time.Hour)
				r.ApprovalExpires = &expired
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
		}, "Blocked"},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newRealEngineFixture(t, engine, path)
			stack := f.stack(t, "revocation", "tenant-a", "local-data")
			run := f.run(t, stack, "operator", "plan", "AwaitingApproval")
			run = f.approve(t, "reviewer", run)
			test.change(t, f, run)
			f.apply(t, stack, run, test.expected)
			f.noApply(t, run)
			if _, count := f.state(t, stack); count != 0 {
				t.Fatal("revoked approval still created a native resource")
			}
			if test.expected == "Blocked" {
				f.call(t, "operator", "POST", "/stacks/"+stack.ID+"/runs", CreateRunRequest{}, 409, nil)
			}
		})
	}
}

func realEngineTampering(t *testing.T, f *realEngineFixture) {
	stack := f.stack(t, "tampering", "tenant-a", "local-data")
	run := f.run(t, stack, "operator", "plan", "AwaitingApproval")
	run = f.approve(t, "reviewer", run)
	var ciphertext []byte
	if err := f.store.db.QueryRow(`SELECT content FROM platform_artifacts WHERE run_id=$1 AND kind='plan'`, run.ID).Scan(&ciphertext); err != nil || len(ciphertext) == 0 {
		t.Fatal("native plan ciphertext unavailable", err)
	}
	ciphertext[len(ciphertext)-1] ^= 1
	if _, err := f.store.db.Exec(`UPDATE platform_artifacts SET content=$1 WHERE run_id=$2 AND kind='plan'`, ciphertext, run.ID); err != nil {
		t.Fatal(err)
	}
	f.apply(t, stack, run, "Blocked")
	f.noApply(t, run)
}

func realEngineInvalidInput(t *testing.T, f *realEngineFixture) {
	stack := f.stack(t, "invalid-input", "tenant-a", "local-data")
	stack.Inputs["items"] = "not-a-number"
	stack = f.configure(t, stack)
	run := f.run(t, stack, "operator", "plan", "Failed")
	if run.FailureCategory != "input-validation-failed" {
		t.Fatal("native validation error was not safely classified", run.FailureCategory)
	}
	f.noApply(t, run)
	f.call(t, "viewer", "GET", "/runs/"+run.ID+"/logs", nil, 200, nil)
	stack.Inputs["items"] = "1"
	stack = f.configure(t, stack)
	run = f.run(t, stack, "operator", "plan", "AwaitingApproval")
	f.apply(t, stack, f.approve(t, "reviewer", run), "Succeeded")
}

func realEngineBackupRecovery(t *testing.T, f *realEngineFixture) {
	stack := f.stack(t, "backup-recovery", "tenant-a", "local-data")
	run := f.run(t, stack, "operator", "plan", "AwaitingApproval")
	run = f.apply(t, stack, f.approve(t, "reviewer", run), "Succeeded")
	state, count := f.state(t, stack)
	if count != 1 {
		t.Fatal("backup fixture has no real native resource")
	}
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	var archive bytes.Buffer
	if err := f.store.BackupStackState(context.Background(), &archive, stack.ID, f.config, key); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(archive.Bytes(), []byte(f.secret)) {
		t.Fatal("native state backup exposed the fixture secret")
	}
	restore := filepath.Join(t.TempDir(), "restored")
	if err := RestoreState(bytes.NewReader(archive.Bytes()), restore, key); err != nil {
		t.Fatal(err)
	}
	restored, err := os.ReadFile(filepath.Join(restore, "terraform.tfstate"))
	if err != nil || !bytes.Equal(restored, state) {
		t.Fatal("actual native state did not survive encrypted backup/restore", err)
	}
	if err := RestoreState(bytes.NewReader(archive.Bytes()), restore, key); err == nil {
		t.Fatal("restore overwrote an existing native state destination")
	}
	corrupt := append([]byte(nil), archive.Bytes()...)
	corrupt[len(corrupt)-1] ^= 1
	if err := RestoreState(bytes.NewReader(corrupt), filepath.Join(t.TempDir(), "corrupt"), key); err == nil {
		t.Fatal("tampered native state archive was accepted")
	}
	_, err = f.store.UpdateRun(context.Background(), run.ID, "fixture", "test.interrupted-after-native-apply", func(r *Run, _ *Stack) error {
		r.Status = "Blocked"
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	f.call(t, "operator", "POST", "/stacks/"+stack.ID+"/runs", CreateRunRequest{}, 409, nil)
	f.call(t, "viewer", "POST", "/runs/"+run.ID+"/recover", map[string]any{}, 403, nil)
	f.call(t, "admin", "POST", "/runs/"+run.ID+"/recover", map[string]any{}, 400, nil)
	f.call(t, "admin", "POST", "/runs/"+run.ID+"/recover", map[string]any{
		"oldWriterStopped": true, "credentialsRevoked": true, "remoteOperationChecked": true, "stateLockChecked": true,
		"reason": "Synchronous local fixture has stopped; inspect actual native state without replay.",
	}, 200, nil)
	if err := f.workers[stack.Namespace].Execute(context.Background(), run.ID, "recover"); err != nil {
		t.Fatal("read-only recovery could not verify the actual completed apply", err)
	}
	var current Run
	f.call(t, "admin", "GET", "/runs/"+run.ID, nil, 200, &current)
	if current.Status != "Succeeded" {
		t.Fatal("read-only recovery did not prove completion")
	}
	var applies int
	if err := f.store.db.QueryRow(`SELECT count(*) FROM platform_audit WHERE document->>'runId'=$1 AND document->>'action'='engine.apply.started'`, run.ID).Scan(&applies); err != nil || applies != 1 {
		t.Fatal("read-only recovery replayed native apply", applies, err)
	}
}

func realEngineRateLimit(t *testing.T, f *realEngineFixture) {
	limited := false
	// An unknown write route exercises mutation throttling without changing state.
	for count := 0; count < 90; count++ {
		status, _ := f.request(t, "viewer", "POST", "/rate-limit-probe", nil)
		if status == 429 {
			limited = true
			break
		}
		if status != 404 {
			t.Fatal("rate fixture failed for an unrelated reason", status)
		}
	}
	if !limited {
		t.Fatal("identity request budget was not enforced")
	}
	f.call(t, "viewer", "GET", "/me", nil, 200, nil)
	time.Sleep(400 * time.Millisecond)
	f.call(t, "viewer", "POST", "/rate-limit-probe", nil, 404, nil)
}
