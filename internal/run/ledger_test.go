package run_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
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
		Key:       "container-abc",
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

	if err := activeRun.MarkResourceCreated(ctx, run.ResourceContainer, "container-abc", "runtime-container-1"); err != nil {
		t.Fatalf("MarkResourceCreated: %v", err)
	}
	if err := activeRun.MarkResourceCreated(ctx, run.ResourceContainer, "container-abc", "runtime-container-1"); err != nil {
		t.Fatalf("idempotent MarkResourceCreated: %v", err)
	}
	if err := activeRun.MarkResourceCreated(ctx, run.ResourceContainer, "container-abc", "runtime-container-2"); err == nil {
		t.Error("runtime ID mutation was accepted")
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
	if resourceState.RuntimeID != "runtime-container-1" {
		t.Errorf("runtime ID = %q, want runtime-container-1", resourceState.RuntimeID)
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

	data, err := os.ReadFile(filepath.Join(activeRun.StateDir(), run.ResourceLedgerFileName))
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

	// The planned key exists before Docker returns any runtime identity.
	if err := activeRun.AddResource(ctx, run.Resource{
		Kind:      run.ResourceNetwork,
		Key:       "network-key-1",
		Name:      "network-name-1",
		Component: "sandbox-network",
	}); err != nil {
		t.Fatalf("AddResource: %v", err)
	}

	ledger, err := activeRun.ResourceLedger(ctx)
	if err != nil {
		t.Fatalf("ResourceLedger: %v", err)
	}
	if len(ledger.Resources) != 1 || ledger.Resources[0].State != run.ResourcePlanned {
		t.Fatalf("ledger = %+v, want one planned resource", ledger)
	}
	if ledger.Resources[0].Key != "network-key-1" {
		t.Errorf("ledger key = %q", ledger.Resources[0].Key)
	}
}

func TestResourceLedgerRejectsDuplicatesAndInvalidInput(t *testing.T) {
	activeRun := newTestRun(t)
	ctx := t.Context()

	resource := run.Resource{Kind: run.ResourceVolume, Key: "volume-key-1", Name: "volume-name-1"}
	if err := activeRun.AddResource(ctx, resource); err != nil {
		t.Fatalf("AddResource: %v", err)
	}
	if err := activeRun.AddResource(ctx, resource); !errors.Is(err, run.ErrResourceAlreadyExists) {
		t.Fatalf("duplicate error = %v, want ErrResourceAlreadyExists", err)
	}
	if err := activeRun.AddResource(ctx, run.Resource{Kind: run.ResourceVolume, Key: "volume-key-2", Name: "volume-name-1"}); !errors.Is(err, run.ErrResourceAlreadyExists) {
		t.Fatalf("duplicate name error = %v, want ErrResourceAlreadyExists", err)
	}
	if err := activeRun.AddResource(ctx, run.Resource{Kind: "pod", Key: "x"}); err == nil {
		t.Error("invalid resource kind was accepted")
	}
	if err := activeRun.AddResource(ctx, run.Resource{Kind: run.ResourceContainer, Key: ""}); err == nil {
		t.Error("empty resource key was accepted")
	}
	if err := activeRun.AddResource(ctx, run.Resource{Kind: run.ResourceContainer, Key: "bad\x00id"}); err == nil {
		t.Error("control character resource key was accepted")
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
				Key:       fmt.Sprintf("container-%02d", i),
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
	info, err := os.Stat(filepath.Join(activeRun.StateDir(), run.ResourceLedgerFileName))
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
	if _, err := os.Stat(activeRun.WorkDir()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("work dir still exists after cleanup: %v", err)
	}
}

func TestRunWriteJSONRejectsPathEscape(t *testing.T) {
	activeRun := newTestRun(t)
	for _, name := range []string{"../escaped.json", "/tmp/escaped.json", `dir\file.json`, "..", "."} {
		if err := activeRun.WriteJSON(name, map[string]string{"bad": "true"}); err == nil {
			t.Errorf("WriteJSON accepted unsafe name %q", name)
		}
	}
	if err := activeRun.WriteJSON("allowed.json", map[string]string{"ok": "true"}); err != nil {
		t.Fatalf("WriteJSON safe name: %v", err)
	}
}

func TestRunWorkPathRejectsTraversal(t *testing.T) {
	activeRun := newTestRun(t)
	for _, parts := range [][]string{
		{".."},
		{"../outside"},
		{"safe", "..", "outside"},
	} {
		if path := activeRun.Path(parts...); path != "" {
			t.Errorf("Path(%q) = %q, want empty", parts, path)
		}
	}

	workPath, err := activeRun.WorkPath("source", "nested")
	if err != nil {
		t.Fatalf("WorkPath: %v", err)
	}
	if !strings.HasPrefix(workPath, activeRun.WorkDir()) {
		t.Errorf("work path %q escapes %q", workPath, activeRun.WorkDir())
	}
}

func TestCloseReconcilesDependenciesBeforeDependents(t *testing.T) {
	activeRun := newTestRun(t)
	ctx := t.Context()
	resources := []run.Resource{
		{Kind: run.ResourceNetwork, Key: "network-one"},
		{Kind: run.ResourceContainer, Key: "container-one"},
		{Kind: run.ResourceNetwork, Key: "network-two"},
	}
	for _, resource := range resources {
		if err := activeRun.AddResource(ctx, resource); err != nil {
			t.Fatalf("AddResource %s: %v", resource.Key, err)
		}
	}

	var removed []string
	activeRun.SetResourceCleanup(func(_ context.Context, resource run.Resource) error {
		removed = append(removed, string(resource.Kind)+"/"+resource.Key)
		return nil
	})

	if err := activeRun.Close(ctx, run.LeaseCompleted); err != nil {
		t.Fatalf("Close: %v", err)
	}

	want := []string{
		"container/container-one",
		"network/network-two",
		"network/network-one",
	}
	if !slices.Equal(removed, want) {
		t.Errorf("cleanup order = %v, want %v", removed, want)
	}
}

func TestCloseReconcilesOutstandingResources(t *testing.T) {
	activeRun := newTestRun(t)
	ctx := t.Context()
	if err := activeRun.AddResource(ctx, run.Resource{Kind: run.ResourceContainer, Key: "container-one"}); err != nil {
		t.Fatalf("AddResource one: %v", err)
	}
	if err := activeRun.AddResource(ctx, run.Resource{Kind: run.ResourceNetwork, Key: "network-one"}); err != nil {
		t.Fatalf("AddResource two: %v", err)
	}

	var removed []string
	activeRun.SetResourceCleanup(func(_ context.Context, resource run.Resource) error {
		removed = append(removed, string(resource.Kind)+"/"+resource.Key)
		return nil
	})

	if err := activeRun.Close(ctx, run.LeaseCompleted); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if len(removed) != 2 {
		t.Fatalf("removed = %v, want both resources", removed)
	}

	ledger, err := activeRun.ResourceLedger(context.Background())
	if err != nil {
		t.Fatalf("ResourceLedger after close: %v", err)
	}
	for _, resource := range ledger.Resources {
		if resource.State != run.ResourceRemoved {
			t.Errorf("resource %s state = %q, want removed", resource.Key, resource.State)
		}
	}

	lease, err := activeRun.Lease(context.Background())
	if err != nil {
		t.Fatalf("Lease after close: %v", err)
	}
	if lease.State != run.LeaseCompleted || lease.EndedAt == nil {
		t.Errorf("terminal lease = %+v", lease)
	}
}

func TestOpenRunReconcilesAfterSimulatedCrash(t *testing.T) {
	stateRoot := t.TempDir()
	workRoot := t.TempDir()
	t.Cleanup(func() {
		removeAllWithRetry(t, stateRoot)
		removeAllWithRetry(t, workRoot)
	})

	store, err := run.NewStore(run.StoreOptions{StateDir: stateRoot, WorkDir: workRoot})
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	defer func() {
		if err := store.Shutdown(); err != nil {
			t.Errorf("Shutdown: %v", err)
		}
	}()

	original, err := store.Create(t.Context())
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	runID := original.ID
	if err := original.AddResource(t.Context(), run.Resource{Kind: run.ResourceContainer, Key: "container-crash"}); err != nil {
		t.Fatalf("AddResource: %v", err)
	}
	// Simulate a crash after planned-resource persistence and before create is
	// marked or cleanup begins.
	if err := original.Cleanup(); err != nil {
		t.Fatalf("Cleanup after simulated crash: %v", err)
	}

	reopened, err := store.Open(context.Background(), runID)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if reopened.ID != runID || reopened.OwnerID != original.OwnerID {
		t.Fatalf("reopened run = %q/%q", reopened.ID, reopened.OwnerID)
	}

	var removed []string
	reopened.SetResourceCleanup(func(context.Context, run.Resource) error {
		return nil
	})
	reopened.SetResourceCleanup(func(_ context.Context, resource run.Resource) error {
		removed = append(removed, resource.Key)
		return nil
	})
	if err := reopened.Close(context.Background(), run.LeaseCompleted); err != nil {
		t.Fatalf("Close after reopen: %v", err)
	}
	if len(removed) != 1 || removed[0] != "container-crash" {
		t.Fatalf("removed = %v, want container-crash", removed)
	}
}

func TestCloseCleanupFailureOverridesCompletedLease(t *testing.T) {
	activeRun := newTestRun(t)
	ctx := t.Context()
	if err := activeRun.AddResource(ctx, run.Resource{Kind: run.ResourceNetwork, Key: "network-one"}); err != nil {
		t.Fatalf("AddResource: %v", err)
	}
	activeRun.SetResourceCleanup(func(context.Context, run.Resource) error {
		return errors.New("network removal denied")
	})

	if err := activeRun.Close(ctx, run.LeaseCompleted); err == nil {
		t.Fatal("Close succeeded despite resource cleanup failure")
	}

	lease, err := activeRun.Lease(context.Background())
	if err != nil {
		t.Fatalf("Lease: %v", err)
	}
	if lease.State != run.LeaseFailed {
		t.Errorf("lease state = %q, want failed after cleanup failure", lease.State)
	}

	ledger, readErr := activeRun.ResourceLedger(context.Background())
	if readErr != nil {
		t.Fatalf("read ledger: %v", readErr)
	}
	if ledger.Resources[0].State != run.ResourceCleanupFailed {
		t.Errorf("resource state = %q, want cleanup-failed", ledger.Resources[0].State)
	}
}

func TestCleanupFailurePersistsUntilVerifiedRemoval(t *testing.T) {
	activeRun := newTestRun(t)
	ctx := t.Context()
	if err := activeRun.AddResource(ctx, run.Resource{Kind: run.ResourceVolume, Key: "volume-one"}); err != nil {
		t.Fatalf("AddResource: %v", err)
	}
	if err := activeRun.MarkResourceCreated(ctx, run.ResourceVolume, "volume-one", "runtime-volume-1"); err != nil {
		t.Fatalf("MarkResourceCreated: %v", err)
	}
	if err := activeRun.MarkResourceRemovalStarted(ctx, run.ResourceVolume, "volume-one"); err != nil {
		t.Fatalf("first MarkResourceRemovalStarted: %v", err)
	}
	if err := activeRun.MarkResourceCleanupFailed(ctx, run.ResourceVolume, "volume-one", "removal denied"); err != nil {
		t.Fatalf("MarkResourceCleanupFailed: %v", err)
	}
	if err := activeRun.MarkResourceRemovalStarted(ctx, run.ResourceVolume, "volume-one"); err != nil {
		t.Fatalf("second MarkResourceRemovalStarted: %v", err)
	}

	ledger, err := activeRun.ResourceLedger(ctx)
	if err != nil {
		t.Fatalf("ResourceLedger after retry: %v", err)
	}
	if ledger.Resources[0].CleanupError != "removal denied" {
		t.Errorf("CleanupError = %q, want retained failure", ledger.Resources[0].CleanupError)
	}

	if err := activeRun.MarkResourceRemoved(ctx, run.ResourceVolume, "volume-one"); err != nil {
		t.Fatalf("MarkResourceRemoved: %v", err)
	}
	ledger, err = activeRun.ResourceLedger(ctx)
	if err != nil {
		t.Fatalf("ResourceLedger after removal: %v", err)
	}
	if ledger.Resources[0].CleanupError != "" {
		t.Errorf("CleanupError = %q, want cleared after verified removal", ledger.Resources[0].CleanupError)
	}
}

func TestRunPhaseHistoryIsAuthoritative(t *testing.T) {
	activeRun := newTestRun(t)
	ctx := t.Context()
	for _, state := range []string{run.StateConfigValidated, run.StateSnapshotting, run.StateGating} {
		if err := activeRun.Transition(ctx, state); err != nil {
			t.Fatalf("Transition %s: %v", state, err)
		}
	}

	data, err := os.ReadFile(filepath.Join(activeRun.StateDir(), "run.json"))
	if err != nil {
		t.Fatalf("read run.json: %v", err)
	}
	var decoded struct {
		Status string `json:"status"`
		Phases []struct {
			Status string `json:"status"`
		} `json:"phases"`
	}
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("decode run.json: %v", err)
	}
	if decoded.Status != run.StateGating {
		t.Errorf("status = %q, want %q", decoded.Status, run.StateGating)
	}
	if len(decoded.Phases) < 4 {
		t.Fatalf("phase count = %d, want authoritative history", len(decoded.Phases))
	}
	if _, err := os.Stat(filepath.Join(activeRun.StateDir(), "events.jsonl")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("unexpected events.jsonl state: %v", err)
	}
}

func TestCloseMarksCleanupFailures(t *testing.T) {
	activeRun := newTestRun(t)
	ctx := t.Context()
	if err := activeRun.AddResource(ctx, run.Resource{Kind: run.ResourceVolume, Key: "volume-one"}); err != nil {
		t.Fatalf("AddResource: %v", err)
	}
	activeRun.SetResourceCleanup(func(context.Context, run.Resource) error {
		return errors.New("removal denied")
	})

	err := activeRun.Close(ctx, run.LeaseFailed)
	if err == nil {
		t.Fatal("Close succeeded despite cleanup failure")
	}

	ledger, readErr := activeRun.ResourceLedger(context.Background())
	if readErr != nil {
		t.Fatalf("read ledger: %v", readErr)
	}
	state := ledger.Resources[0].State
	if state != run.ResourceCleanupFailed {
		t.Errorf("resource state = %q, want cleanup-failed", state)
	}
	lease, leaseErr := activeRun.Lease(context.Background())
	if leaseErr != nil {
		t.Fatalf("read lease: %v", leaseErr)
	}
	if lease.State != run.LeaseFailed {
		t.Errorf("lease state = %q, want failed", lease.State)
	}
}
