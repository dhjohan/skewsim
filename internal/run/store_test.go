package run_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/deployskew/skewsim/internal/run"
)

func TestStoreCreatesIsolatedRunsAndCleansUp(t *testing.T) {
	stateRoot := filepath.Join(t.TempDir(), "state")
	workRoot := filepath.Join(t.TempDir(), "work")
	if err := os.MkdirAll(stateRoot, 0o700); err != nil {
		t.Fatalf("create state root: %v", err)
	}
	if err := os.MkdirAll(workRoot, 0o700); err != nil {
		t.Fatalf("create work root: %v", err)
	}

	store, err := run.NewStore(run.StoreOptions{StateDir: stateRoot, WorkDir: workRoot})
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}

	runOne, err := store.Create(context.Background())
	if err != nil {
		t.Fatalf("Create first run: %v", err)
	}
	runTwo, err := store.Create(context.Background())
	if err != nil {
		t.Fatalf("Create second run: %v", err)
	}

	if runOne.ID == runTwo.ID {
		t.Fatal("store generated colliding run IDs")
	}
	for _, activeRun := range []*run.Run{runOne, runTwo} {
		if _, err := os.Stat(filepath.Join(activeRun.StateDir, "run.json")); err != nil {
			t.Fatalf("run record missing: %v", err)
		}
		if _, err := os.Stat(activeRun.WorkDir); err != nil {
			t.Fatalf("work directory missing: %v", err)
		}
	}

	if err := runOne.Cleanup(); err != nil {
		t.Fatalf("cleanup first run: %v", err)
	}
	if err := runTwo.Cleanup(); err != nil {
		t.Fatalf("cleanup second run: %v", err)
	}

	entries, err := os.ReadDir(workRoot)
	if err != nil {
		t.Fatalf("read work root after cleanup: %v", err)
	}
	if len(entries) != 0 {
		t.Errorf("work root is not empty after cleanup: %v", entries)
	}

	// Cleanup must be idempotent even if called again after success.
	if err := runOne.Cleanup(); err != nil {
		t.Fatalf("idempotent cleanup: %v", err)
	}
}

func TestTransitionPersistsStatus(t *testing.T) {
	store, err := run.NewStore(run.StoreOptions{StateDir: t.TempDir(), WorkDir: t.TempDir()})
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	activeRun, err := store.Create(context.Background())
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	defer activeRun.Cleanup()

	if err := activeRun.Transition(context.Background(), run.StateReported); err != nil {
		t.Fatalf("Transition: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(activeRun.StateDir, "run.json"))
	if err != nil {
		t.Fatalf("read run record: %v", err)
	}
	if !strings.Contains(string(data), run.StateReported) {
		t.Errorf("run record = %s, want status %s", data, run.StateReported)
	}
}
