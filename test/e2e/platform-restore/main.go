package main

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/galleybytes/infrakube/pkg/platform"
)

func main() {
	expected := flag.Int("stacks", 0, "Expected stack count from the backup manifest")
	flag.Parse()
	if err := verify(*expected); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func verify(expected int) error {
	if expected < 1 {
		return fmt.Errorf("positive expected stack count required")
	}
	key, err := base64.StdEncoding.DecodeString(os.Getenv("INFRAKUBE_ARTIFACT_KEY"))
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	store, err := platform.OpenStore(ctx, os.Getenv("INFRAKUBE_DATABASE_URL"), key)
	if err != nil {
		return err
	}
	defer store.Close()
	stacks, err := store.Stacks(ctx)
	if err != nil {
		return err
	}
	if len(stacks) != expected {
		return fmt.Errorf("restored stack count differs from the backup manifest")
	}
	plans := 0
	for _, stack := range stacks {
		runs, err := store.Runs(ctx, stack.ID)
		if err != nil {
			return err
		}
		for _, run := range runs {
			if run.PlanDigest == "" {
				continue
			}
			body, err := store.Artifact(ctx, run.ID, "plan")
			if err != nil {
				return err
			}
			sum := sha256.Sum256(body)
			if hex.EncodeToString(sum[:]) != run.PlanDigest {
				return fmt.Errorf("restored saved-plan digest mismatch for %s", run.ID)
			}
			plans++
		}
	}
	if plans == 0 {
		return fmt.Errorf("no saved-plan evidence was restored")
	}
	fmt.Printf("Restored %d stacks and authenticated %d exact saved plans.\n", len(stacks), plans)
	return nil
}
