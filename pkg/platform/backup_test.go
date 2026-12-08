package platform

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestGuardedBackupRefusesUnresolvedExecution(t *testing.T) {
	store := testStore(t)
	executor, stack := fixtureExecutor(t, store)
	run := planFixture(t, executor, stack)
	directory, err := executor.workspace(stack)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "terraform.tfstate"), []byte(`{"version":4}`), 0600); err != nil {
		t.Fatal(err)
	}
	var archive bytes.Buffer
	key := bytes.Repeat([]byte{9}, 32)
	if err := store.BackupStackState(context.Background(), &archive, stack.ID, executor.Config, key); err != nil {
		t.Fatal(err)
	}
	if archive.Len() == 0 {
		t.Fatal("no state archive written")
	}
	if _, err := store.UpdateRun(context.Background(), run.ID, "test", "test.block", func(run *Run, _ *Stack) error {
		run.Status = "Blocked"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	archive.Reset()
	if err := store.BackupStackState(context.Background(), &archive, stack.ID, executor.Config, key); err == nil || archive.Len() != 0 {
		t.Fatal("unresolved writer produced a success-shaped backup")
	}
}

func TestPreparationRemovesRetiredSources(t *testing.T) {
	store := testStore(t)
	executor, stack := fixtureExecutor(t, store)
	directory, err := executor.workspace(stack)
	if err != nil {
		t.Fatal(err)
	}
	retired := filepath.Join(directory, "retired.tf")
	if err := os.WriteFile(retired, []byte("# no longer in the approved catalog"), 0600); err != nil {
		t.Fatal(err)
	}
	planFixture(t, executor, stack)
	if _, err := os.Stat(retired); !os.IsNotExist(err) {
		t.Fatal("retired executable source remained in the workspace", err)
	}
}

func TestStateBackupAuthenticatesAndRefusesActiveDestination(t *testing.T) {
	key := bytes.Repeat([]byte{7}, 32)
	source := t.TempDir()
	state := []byte(`{"version":4,"secret":"must-not-be-plaintext"}`)
	if err := os.WriteFile(filepath.Join(source, "terraform.tfstate"), state, 0600); err != nil {
		t.Fatal(err)
	}

	var backup bytes.Buffer
	if err := BackupState(&backup, source, key); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(backup.Bytes(), []byte("must-not-be-plaintext")) {
		t.Fatal("state was not encrypted")
	}
	destination := filepath.Join(t.TempDir(), "restore")
	if err := RestoreState(bytes.NewReader(backup.Bytes()), destination, key); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(destination, "terraform.tfstate"))
	if err != nil || !bytes.Equal(got, state) {
		t.Fatal("restored state mismatch", err)
	}
	if err := RestoreState(bytes.NewReader(backup.Bytes()), destination, key); err == nil {
		t.Fatal("active state overwritten")
	}
	tampered := append([]byte(nil), backup.Bytes()...)
	tampered[len(tampered)-1] ^= 1
	if err := RestoreState(bytes.NewReader(tampered), t.TempDir(), key); err == nil {
		t.Fatal("tampered backup accepted")
	}
	if err := RestoreState(bytes.NewReader(backup.Bytes()), t.TempDir(), bytes.Repeat([]byte{8}, 32)); err == nil {
		t.Fatal("wrong key accepted")
	}
}
