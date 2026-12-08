package platform

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestRestrictedDiagnosticsExportIsPrivateAndAudited(t *testing.T) {
	store := testStore(t)
	executor, stack := fixtureExecutor(t, store)
	run := planFixture(t, executor, stack)
	raw := []byte("restricted raw provider output")
	if err := store.SaveArtifact(context.Background(), run.ID, "diagnostic-stage-test", raw); err != nil {
		t.Fatal(err)
	}
	directory := filepath.Join(t.TempDir(), "diagnostics")
	if err := store.ExportDiagnostics(context.Background(), run.ID, directory); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(directory, "diagnostic-stage-test.txt")
	body, err := os.ReadFile(path)
	if err != nil || string(body) != string(raw) {
		t.Fatal("restricted diagnostics did not round trip", err)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("restricted diagnostic file is not private", err)
	}
	events, err := store.Audit(context.Background(), stack.ID)
	if err != nil || events[0].Action != "diagnostics.export-requested" {
		t.Fatal("restricted access was not audited", err)
	}
	if err := store.ExportDiagnostics(context.Background(), run.ID, directory); err == nil {
		t.Fatal("existing diagnostic files overwritten")
	}
}
