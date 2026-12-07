package run_test

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/dhjohan/skewsim/internal/run"
)

func newTestRun(t *testing.T) *run.Run {
	t.Helper()

	stateRoot := t.TempDir()
	workRoot := t.TempDir()
	t.Cleanup(func() {
		removeAllWithRetry(t, stateRoot)
		removeAllWithRetry(t, workRoot)
	})

	store, err := run.NewStore(run.StoreOptions{
		StateDir: stateRoot,
		WorkDir:  workRoot,
	})
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	activeRun, err := store.Create(t.Context())
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() {
		if err := activeRun.Cleanup(); err != nil {
			t.Errorf("cleanup run: %v", err)
		}
		if err := store.Shutdown(); err != nil {
			t.Errorf("shutdown store: %v", err)
		}
	})
	return activeRun
}

func TestResourceLedgerLifecycle(t *testing.T) {
	activeRun := newTestRun(t)
	ctx := t.Context()

	resource := run.Resource{
		Kind:      run.ResourceContainer,
		ID:        "container-abc",
		Name:      "skewsim-build",
		Component: "build-base",
	}
	if err := activeRun.AddResource(ctx, resource); err != nil {
		t.Fatalf("AddResource: %v", err)
	}

	ledger, err := activeRun.ResourceLedger(ctx)
	if err != nil {
		t.Fatalf("ResourceLedger: %v", err)
	}
	if len(ledger.Resources) != 1 {
		t.Fatalf("resources = %d, want 1", len(ledger.Resources))
	}
	if ledger.Resources[0].State != run.ResourcePlanned {
		t.Errorf("initial state = %q, want planned", ledger.Resources[0].State)
	}
	if ledger.RunID != activeRun.ID || ledger.OwnerID != activeRun.OwnerID {
		t.Errorf("ledger identity = run %q owner %q", ledger.RunID, ledger.OwnerID)
	}

	outstanding, err := activeRun.OutstandingResources(ctx)
	if err != nil {
		t.Fatalf("OutstandingResources: %v", err)
	}
	if len(outstanding) != 1 {
		t.Fatalf("outstanding = %d, want 1", len(outstanding))
	}

	if err := activeRun.MarkResourceCreated(ctx, run.ResourceContainer, "container-abc"); err != nil {
		t.Fatalf("MarkResourceCreated: %v", err)
	}
	if err := activeRun.MarkResourceCreated(ctx, run.ResourceContainer, "container-abc"); err != nil {
		t.Fatalf("idempotent MarkResourceCreated: %v", err)
	}
	if err := activeRun.MarkResourceRemovalStarted(ctx, run.ResourceContainer, "container-abc"); err != nil {
		t.Fatalf("MarkResourceRemovalStarted: %v", err)
	}
	if err := activeRun.MarkResourceCleanupFailed(ctx, run.ResourceContainer, "container-abc", "daemon unavailable\x1b[31m"); err != nil {
		t.Fatalf("MarkResourceCleanupFailed: %v", err)
	}

	ledger, err = activeRun.ResourceLedger(ctx)
	if err != nil {
		t.Fatalf("ResourceLedger after failure: %v", err)
	}
	resourceState := ledger.Resources[0]
	if resourceState.State != run.ResourceCleanupFailed {
		t.Errorf("state = %q, want cleanup-failed", resourceState.State)
	}
	if strings.ContainsRune(resourceState.CleanupError, 0x1b) {
		t.Errorf("cleanup error retained ANSI escape: %q", resourceState.CleanupError)
	}

	if err := activeRun.MarkResourceRemovalStarted(ctx, run.ResourceContainer, "container-abc"); err != nil {
		t.Fatalf("retry removal start: %v", err)
	}
	if err := activeRun.MarkResourceRemoved(ctx, run.ResourceContainer, "container-abc"); err != nil {
		t.Fatalf("MarkResourceRemoved: %v", err)
	}
	if err := activeRun.MarkResourceRemoved(ctx, run.ResourceContainer, "container-abc"); err != nil {
		t.Fatalf("idempotent MarkResourceRemoved: %v", err)
	}

	outstanding, err = activeRun.OutstandingResources(ctx)
	if err != nil {
		t.Fatalf("OutstandingResources after removal: %v", err)
	}
	if len(outstanding) != 0 {
		t.Errorf("outstanding = %+v, want none", outstanding)
	}

	data, err := os.ReadFile(filepath.Join(activeRun.StateDir, run.ResourceLedgerFileName))
	if err != nil {
		t.Fatalf("read ledger file: %v", err)
	}
	if !strings.Contains(string(data), `"state": "removed"`) {
		t.Errorf("ledger file does not record removal:\n%s", data)
	}
}

func TestResourceLedgerRecordsIntentBeforeCreation(t *testing.T) {
	activeRun := newTestRun(t)
	ctx := t.Context()

	if err := activeRun.AddResource(ctx, run.Resource{
		Kind:      run.ResourceNetwork,
		ID:        "network-1",
		Component: "sandbox-network",
	}); err != nil {
		t.Fatalf("AddResource: %v", err)
	}

	// The intent record exists before MarkResourceCreated is called. This is
	// what lets reconciliation find a resource if the create call is interrupted.
	ledger, err := activeRun.ResourceLedger(ctx)
	if err != nil {
		t.Fatalf("ResourceLedger: %v", err)
	}
	if len(ledger.Resources) != 1 || ledger.Resources[0].State != run.ResourcePlanned {
		t.Fatalf("ledger = %+v, want one planned resource", ledger)
	}
}

func TestResourceLedgerRejectsDuplicatesAndInvalidInput(t *testing.T) {
	activeRun := newTestRun(t)
	ctx := t.Context()

	resource := run.Resource{Kind: run.ResourceVolume, ID: "volume-1"}
	if err := activeRun.AddResource(ctx, resource); err != nil {
		t.Fatalf("AddResource: %v", err)
	}
	if err := activeRun.AddResource(ctx, resource); !errors.Is(err, run.ErrResourceAlreadyExists) {
		t.Fatalf("duplicate error = %v, want ErrResourceAlreadyExists", err)
	}
	if err := activeRun.AddResource(ctx, run.Resource{Kind: "pod", ID: "x"}); err == nil {
		t.Error("invalid resource kind was accepted")
	}
	if err := activeRun.AddResource(ctx, run.Resource{Kind: run.ResourceContainer, ID: ""}); err == nil {
		t.Error("empty resource ID was accepted")
	}
	if err := activeRun.AddResource(ctx, run.Resource{Kind: run.ResourceContainer, ID: "bad\x00id"}); err == nil {
		t.Error("control character resource ID was accepted")
	}
}

func TestResourceLedgerConcurrentAddsAreSerialized(t *testing.T) {
	activeRun := newTestRun(t)
	ctx := t.Context()

	const count = 32
	var wait sync.WaitGroup
	errs := make(chan error, count)
	for i := 0; i < count; i++ {
		wait.Add(1)
		go func(i int) {
			defer wait.Done()
			errs <- activeRun.AddResource(ctx, run.Resource{
				Kind:      run.ResourceContainer,
				ID:        fmt.Sprintf("container-%02d", i),
				Component: "concurrent-test",
			})
		}(i)
	}
	wait.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent AddResource: %v", err)
		}
	}

	ledger, err := activeRun.ResourceLedger(ctx)
	if err != nil {
		t.Fatalf("ResourceLedger: %v", err)
	}
	if len(ledger.Resources) != count {
		t.Fatalf("resources = %d, want %d", len(ledger.Resources), count)
	}
}

func TestResourceLabelsContainOwnershipAndComponent(t *testing.T) {
	activeRun := newTestRun(t)
	labels := activeRun.ResourceLabels("build-target", "0.1.0-phase1")

	expected := map[string]string{
		run.LabelRunID:     activeRun.ID,
		run.LabelOwnerID:   activeRun.OwnerID,
		run.LabelComponent: "build-target",
		run.LabelVersion:   "0.1.0-phase1",
	}
	for key, want := range expected {
		if labels[key] != want {
			t.Errorf("label %s = %q, want %q", key, labels[key], want)
		}
	}
	if labels[run.LabelCreatedAt] == "" {
		t.Error("created-at label is empty")
	}
}

func TestLedgerWritesUsePrivateFileMode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows does not expose POSIX file modes")
	}
	activeRun := newTestRun(t)
	info, err := os.Stat(filepath.Join(activeRun.StateDir, run.ResourceLedgerFileName))
	if err != nil {
		t.Fatalf("stat ledger: %v", err)
	}
	if info.Mode().Perm()&0o077 != 0 {
		t.Errorf("ledger permissions = %o, want no group/other access", info.Mode().Perm())
	}
}

func TestNewTestRunCleanupDoesNotLeaveWorkDirs(t *testing.T) {
	activeRun := newTestRun(t)
	if err := activeRun.Cleanup(); err != nil {
		t.Fatalf("Cleanup: %v", err)
	}
	if _, err := os.Stat(activeRun.WorkDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("work dir still exists after cleanup: %v", err)
	}
}
