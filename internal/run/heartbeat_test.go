package run_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/dhjohan/skewsim/internal/run"
)

// waitForGoroutineCount fails when the goroutine count does not return to the
// baseline within a bounded time, which is the observable proof that a
// heartbeat goroutine exited instead of leaking.
func waitForGoroutineCount(t *testing.T, baseline int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for runtime.NumGoroutine() > baseline {
		if time.Now().After(deadline) {
			t.Fatalf("goroutine count stayed at %d, above baseline %d", runtime.NumGoroutine(), baseline)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestHeartbeatExitsWhenParentContextIsCancelled(t *testing.T) {
	activeRun := newTestRun(t)
	parent, cancel := context.WithCancel(context.Background())
	defer cancel()
	baseline := runtime.NumGoroutine()

	heartbeat, err := activeRun.StartHeartbeat(parent, run.DefaultHeartbeatInterval)
	if err != nil {
		t.Fatalf("StartHeartbeat: %v", err)
	}
	if !activeRun.HasActiveHeartbeat() {
		t.Fatal("heartbeat was not registered after start")
	}

	// A real cancelled parent context, not Stop, must end the goroutine.
	cancel()
	waitForGoroutineCount(t, baseline)
	if activeRun.HasActiveHeartbeat() {
		t.Error("heartbeat stayed registered after its parent context was cancelled")
	}
	select {
	case failure := <-heartbeat.Failures():
		t.Errorf("cancellation reported a persistent failure: %v", failure)
	default:
	}
	if err := heartbeat.Stop(); err != nil {
		t.Fatalf("Stop after cancellation: %v", err)
	}
	if activeRun.HasActiveHeartbeat() {
		t.Error("heartbeat registered again after Stop")
	}
}

func TestHeartbeatFailureDeliveredOnceWrappingErrHeartbeatLost(t *testing.T) {
	activeRun := newTestRun(t)
	heartbeat, err := activeRun.StartHeartbeat(t.Context(), 10*time.Millisecond)
	if err != nil {
		t.Fatalf("StartHeartbeat: %v", err)
	}
	defer heartbeat.Stop()

	if err := os.Rename(
		filepath.Join(activeRun.StateDir(), run.LeaseFileName),
		filepath.Join(activeRun.StateDir(), run.LeaseFileName+".disabled"),
	); err != nil {
		t.Fatalf("disable lease file to force failure: %v", err)
	}

	var failure error
	select {
	case delivered, ok := <-heartbeat.Failures():
		if !ok || delivered == nil {
			t.Fatal("heartbeat failure channel closed without a failure")
		}
		failure = delivered
	case <-time.After(2 * time.Second):
		t.Fatal("heartbeat failure was not delivered")
	}
	if !errors.Is(failure, run.ErrHeartbeatLost) {
		t.Errorf("delivered failure %v does not wrap ErrHeartbeatLost", failure)
	}
	cause := errors.Unwrap(failure)
	if cause == nil {
		t.Fatal("delivered failure hides the underlying cause")
	}
	if !errors.Is(cause, os.ErrNotExist) {
		t.Errorf("delivered cause = %v, want the lease read failure", cause)
	}

	// Exactly once: the channel carries one value and is then closed.
	select {
	case second, ok := <-heartbeat.Failures():
		if ok {
			t.Errorf("second heartbeat failure delivered: %v", second)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("failure channel was not closed after the single delivery")
	}
	if err := heartbeat.Stop(); !errors.Is(err, run.ErrHeartbeatLost) {
		t.Errorf("Stop error = %v, want a wrap of ErrHeartbeatLost", err)
	}
}

func TestHeartbeatRejectsDuplicateStartUntilStopped(t *testing.T) {
	activeRun := newTestRun(t)
	ctx := t.Context()

	first, err := activeRun.StartHeartbeat(ctx, run.DefaultHeartbeatInterval)
	if err != nil {
		t.Fatalf("StartHeartbeat: %v", err)
	}
	if _, err := activeRun.StartHeartbeat(ctx, run.DefaultHeartbeatInterval); err == nil {
		t.Fatal("second heartbeat goroutine was allowed")
	}
	if err := first.Stop(); err != nil {
		t.Fatalf("Stop first: %v", err)
	}
	if activeRun.HasActiveHeartbeat() {
		t.Fatal("first heartbeat stayed registered after Stop")
	}

	second, err := activeRun.StartHeartbeat(ctx, run.DefaultHeartbeatInterval)
	if err != nil {
		t.Fatalf("StartHeartbeat after Stop: %v", err)
	}
	if err := second.Stop(); err != nil {
		t.Fatalf("Stop second: %v", err)
	}
}

func TestHeartbeatRejectsInvalidIntervals(t *testing.T) {
	activeRun := newTestRun(t)
	ctx := t.Context()

	invalid := map[string]time.Duration{
		"negative":  -1 * time.Second,
		"zero":      0,
		"below min": 1 * time.Millisecond,
		"above max": 10 * time.Minute,
	}
	for name, interval := range invalid {
		if _, err := activeRun.StartHeartbeat(ctx, interval); err == nil {
			t.Errorf("StartHeartbeat accepted the %s interval %s", name, interval)
		}
	}
	if activeRun.HasActiveHeartbeat() {
		t.Error("a rejected start registered a heartbeat")
	}

	// The bounds themselves are inclusive.
	for _, interval := range []time.Duration{10 * time.Millisecond, 5 * time.Minute} {
		heartbeat, err := activeRun.StartHeartbeat(ctx, interval)
		if err != nil {
			t.Fatalf("StartHeartbeat at %s: %v", interval, err)
		}
		if err := heartbeat.Stop(); err != nil {
			t.Fatalf("Stop at %s: %v", interval, err)
		}
	}
}

func TestStartHeartbeatRejectsTerminalLease(t *testing.T) {
	activeRun := newTestRun(t)
	ctx := t.Context()
	if err := activeRun.SetLeaseState(ctx, run.LeaseCancelled); err != nil {
		t.Fatalf("SetLeaseState cancelled: %v", err)
	}
	baseline := runtime.NumGoroutine()

	if _, err := activeRun.StartHeartbeat(ctx, run.DefaultHeartbeatInterval); !errors.Is(err, run.ErrLeaseTerminal) {
		t.Fatalf("StartHeartbeat with terminal lease = %v, want ErrLeaseTerminal", err)
	}
	if activeRun.HasActiveHeartbeat() {
		t.Error("a rejected terminal start registered a heartbeat")
	}
	waitForGoroutineCount(t, baseline)
}

func TestHeartbeatStartupRacesTerminalLeaseTransition(t *testing.T) {
	const iterations = 24
	baseline := runtime.NumGoroutine()

	for i := range iterations {
		activeRun := newTestRun(t)
		ctx := context.Background()
		started := make(chan *run.Heartbeat, 1)
		rejected := make(chan error, 1)

		go func() {
			heartbeat, err := activeRun.StartHeartbeat(ctx, 10*time.Millisecond)
			if err != nil {
				rejected <- err
				return
			}
			started <- heartbeat
		}()

		// Race a terminal transition against startup validation and the
		// initial durable write.
		_ = activeRun.SetLeaseState(ctx, run.LeaseCompleting)
		_ = activeRun.SetLeaseState(ctx, run.LeaseFailed)

		select {
		case err := <-rejected:
			if !errors.Is(err, run.ErrLeaseTerminal) {
				t.Fatalf("iteration %d: rejected start = %v, want ErrLeaseTerminal", i, err)
			}
			if activeRun.HasActiveHeartbeat() {
				t.Fatalf("iteration %d: rejected start left a registered heartbeat", i)
			}
		case heartbeat := <-started:
			if err := heartbeat.Stop(); err != nil {
				t.Fatalf("iteration %d: Stop: %v", i, err)
			}
			if activeRun.HasActiveHeartbeat() {
				t.Fatalf("iteration %d: heartbeat still registered after Stop", i)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("iteration %d: StartHeartbeat did not return", i)
		}

		waitForGoroutineCount(t, baseline)
	}
}

func TestCloseAfterHeartbeatCancellationReconcilesAndPersistsTerminalLease(t *testing.T) {
	activeRun := newTestRun(t)
	if err := activeRun.AddResource(t.Context(), run.Resource{
		Kind: run.ResourceContainer,
		Key:  "container-race",
		Name: "skewsim-base",
	}); err != nil {
		t.Fatalf("AddResource: %v", err)
	}

	var reconciled int
	activeRun.SetResourceCleanup(func(ctx context.Context, resource run.Resource) error {
		reconciled++
		return nil
	})

	// Simulate the heartbeat owner disappearing: the parent context dies and
	// the goroutine unregisters itself.
	parent, cancel := context.WithCancel(context.Background())
	baseline := runtime.NumGoroutine()
	heartbeat, err := activeRun.StartHeartbeat(parent, 10*time.Millisecond)
	if err != nil {
		t.Fatalf("StartHeartbeat: %v", err)
	}
	cancel()
	waitForGoroutineCount(t, baseline)
	if activeRun.HasActiveHeartbeat() {
		t.Fatal("heartbeat still registered after cancellation")
	}
	if err := heartbeat.Stop(); err != nil {
		t.Fatalf("Stop after cancellation: %v", err)
	}

	if err := activeRun.Close(t.Context(), run.LeaseCompleted); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if reconciled != 1 {
		t.Errorf("cleanup hook ran %d times, want exactly 1", reconciled)
	}

	lease, err := activeRun.Lease(t.Context())
	if err != nil {
		t.Fatalf("Lease: %v", err)
	}
	if lease.State != run.LeaseCompleted || !lease.State.Terminal() {
		t.Errorf("lease state = %q, want terminal completed", lease.State)
	}
	if lease.EndedAt == nil {
		t.Error("terminal lease has no EndedAt timestamp")
	}

	ledger, err := activeRun.ResourceLedger(t.Context())
	if err != nil {
		t.Fatalf("ResourceLedger: %v", err)
	}
	if len(ledger.Resources) != 1 || ledger.Resources[0].State != run.ResourceRemoved {
		t.Errorf("ledger = %+v, want the container recorded as removed", ledger.Resources)
	}
	if _, err := os.Stat(activeRun.WorkDir()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("work directory after Close: %v", err)
	}
}
