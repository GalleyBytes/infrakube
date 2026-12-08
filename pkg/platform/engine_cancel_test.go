package platform

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestEngineCancellationAllowsCheckpointAndPersistsDiagnostics(t *testing.T) {
	store := testStore(t)
	executor, stack := fixtureExecutor(t, store)
	fingerprint, err := executor.Config.ContextDigest(stack)
	if err != nil {
		t.Fatal(err)
	}
	run, err := store.CreateRun(context.Background(), stack.ID, "plan", "alice", fingerprint)
	if err != nil {
		t.Fatal(err)
	}
	stack.LatestRun = run.ID
	directory := t.TempDir()
	script := filepath.Join(directory, "engine")
	source := "#!/bin/sh\ntrap 'printf checkpoint > checkpoint; printf controlled-secret-output >&2; exit 1' INT\ntouch ready\nwhile :; do sleep 0.05; done\n"
	if err := os.WriteFile(script, []byte(source), 0700); err != nil {
		t.Fatal(err)
	}
	executor.Config.EnginePaths["tofu"] = script
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	result := make(chan error, 1)
	go func() {
		_, err := executor.command(ctx, stack, directory, "apply")
		result <- err
	}()
	deadline := time.After(5 * time.Second)
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		if _, err := os.Stat(filepath.Join(directory, "ready")); err == nil {
			break
		}
		select {
		case <-deadline:
			cancel()
			<-result
			t.Fatal("engine never became ready")
		case <-ticker.C:
		}
	}
	cancel()
	if err := <-result; err == nil {
		t.Fatal("canceled execution reported success")
	}
	if _, err := os.Stat(filepath.Join(directory, "checkpoint")); err != nil {
		t.Fatal("engine was killed without a chance to persist its checkpoint", err)
	}
	failed, err := store.Run(context.Background(), run.ID)
	if err != nil || failed.FailureCategory != "execution-interrupted" {
		t.Fatal("interruption category was not durably recorded", err)
	}
	if err := store.ExportDiagnostics(context.Background(), run.ID, filepath.Join(directory, "restricted")); err != nil {
		t.Fatal("canceled request lost its restricted diagnostic evidence", err)
	}
}
