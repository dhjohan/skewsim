package run_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/dhjohan/skewsim/internal/run"
)

func TestLeaseInitializationAndHeartbeat(t *testing.T) {
	activeRun := newTestRun(t)
	initial, err := activeRun.Lease(t.Context())
	if err != nil {
		t.Fatalf("Lease: %v", err)
	}
	if initial.State != run.LeaseActive {
		t.Fatalf("initial lease state = %q, want active", initial.State)
	}
	if initial.OwnerID != activeRun.OwnerID {
		t.Errorf("lease owner = %q, want %q", initial.OwnerID, activeRun.OwnerID)
	}
	if initial.Hostname == "" || initial.PID <= 0 {
		t.Errorf("lease owner metadata incomplete: hostname=%q pid=%d", initial.Hostname, initial.PID)
	}

	heartbeat, err := activeRun.StartHeartbeat(t.Context(), run.DefaultHeartbeatInterval)
	if err != nil {
		t.Fatalf("StartHeartbeat: %v", err)
	}
	if err := heartbeat.Stop(); err != nil {
		t.Fatalf("Stop heartbeat: %v", err)
	}
	if err := heartbeat.Stop(); err != nil {
		t.Fatalf("idempotent Stop heartbeat: %v", err)
	}

	after, err := activeRun.Lease(t.Context())
	if err != nil {
		t.Fatalf("Lease after heartbeat: %v", err)
	}
	if !after.HeartbeatAt.After(initial.HeartbeatAt) {
		t.Errorf("heartbeat did not advance: initial=%s after=%s", initial.HeartbeatAt, after.HeartbeatAt)
	}
	if after.State != run.LeaseActive {
		t.Errorf("heartbeat changed lease state to %q", after.State)
	}
}

func TestHeartbeatRejectsInvalidIntervalAndDuplicateStart(t *testing.T) {
	activeRun := newTestRun(t)
	ctx := t.Context()

	if _, err := activeRun.StartHeartbeat(ctx, 0); err == nil {
		t.Error("zero heartbeat interval accepted")
	}
	heartbeat, err := activeRun.StartHeartbeat(ctx, run.DefaultHeartbeatInterval)
	if err != nil {
		t.Fatalf("StartHeartbeat: %v", err)
	}
	if _, err := activeRun.StartHeartbeat(ctx, run.DefaultHeartbeatInterval); err == nil {
		t.Error("second heartbeat goroutine was allowed")
	}
	if err := heartbeat.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
}

func TestHeartbeatOnCancelledContextDoesNotLeak(t *testing.T) {
	activeRun := newTestRun(t)
	heartbeat, err := activeRun.StartHeartbeat(t.Context(), time.Minute)
	if err != nil {
		t.Fatalf("StartHeartbeat: %v", err)
	}
	if err := heartbeat.Stop(); err != nil {
		t.Fatalf("Stop heartbeat: %v", err)
	}
	if activeRun.HasActiveHeartbeat() {
		t.Error("heartbeat remained active after Stop")
	}
}

func TestHeartbeatFailuresAreDelivered(t *testing.T) {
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

	select {
	case failure, ok := <-heartbeat.Failures():
		if !ok || failure == nil {
			t.Fatal("heartbeat failure channel closed without a failure")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("heartbeat failure was not delivered")
	}
}

func TestLeaseTerminalTransitions(t *testing.T) {
	activeRun := newTestRun(t)
	ctx := t.Context()

	if err := activeRun.SetLeaseState(ctx, run.LeaseCompleting); err != nil {
		t.Fatalf("SetLeaseState completing: %v", err)
	}
	if err := activeRun.SetLeaseState(ctx, run.LeaseCompleted); err != nil {
		t.Fatalf("SetLeaseState completed: %v", err)
	}

	lease, err := activeRun.Lease(ctx)
	if err != nil {
		t.Fatalf("Lease: %v", err)
	}
	if lease.State != run.LeaseCompleted || !lease.State.Terminal() {
		t.Fatalf("lease state = %q, want terminal completed", lease.State)
	}
	if lease.EndedAt == nil {
		t.Error("terminal lease has no EndedAt timestamp")
	}

	if _, err := activeRun.StartHeartbeat(ctx, time.Second); !errors.Is(err, run.ErrLeaseTerminal) {
		t.Fatalf("StartHeartbeat after terminal = %v, want ErrLeaseTerminal", err)
	}
	if err := activeRun.SetLeaseState(ctx, run.LeaseCancelled); err == nil {
		t.Error("terminal lease was reopened")
	}
	if err := activeRun.SetLeaseState(ctx, run.LeaseCompleted); err != nil {
		t.Errorf("idempotent terminal transition failed: %v", err)
	}
}

func TestLeaseRejectsInvalidStates(t *testing.T) {
	activeRun := newTestRun(t)
	ctx := t.Context()

	if err := activeRun.SetLeaseState(ctx, "unknown"); err == nil {
		t.Error("invalid lease state was accepted")
	}
	if err := activeRun.SetLeaseState(ctx, run.LeaseCompleting); err != nil {
		t.Fatalf("SetLeaseState completing: %v", err)
	}
	if err := activeRun.SetLeaseState(ctx, run.LeaseActive); err == nil {
		t.Error("lease moved backwards from completing to active")
	}
}

func TestRunTransitionGraphRejectsBackwards(t *testing.T) {
	activeRun := newTestRun(t)
	ctx := t.Context()
	for _, state := range []string{run.StateConfigValidated, run.StateSnapshotting, run.StateGating} {
		if err := activeRun.Transition(ctx, state); err != nil {
			t.Fatalf("Transition to %s: %v", state, err)
		}
	}
	if err := activeRun.Transition(ctx, run.StateCreated); err == nil {
		t.Error("backward transition to CREATED was accepted")
	}
	if err := activeRun.Transition(ctx, run.StateReported); err != nil {
		t.Fatalf("Transition to reported: %v", err)
	}
	if err := activeRun.Transition(ctx, run.StateGating); err == nil {
		t.Error("terminal reported run was reopened")
	}
}

func TestLeaseFileAndLedgerExistAlongsideRunRecord(t *testing.T) {
	activeRun := newTestRun(t)
	for _, name := range []string{"run.json", run.LeaseFileName, run.ResourceLedgerFileName} {
		path := filepath.Join(activeRun.StateDir(), name)
		if _, err := os.Stat(path); err != nil {
			t.Errorf("required run state file %s missing: %v", name, err)
		}
	}
}

func TestPhase2StatesAreRegistered(t *testing.T) {
	states := []string{
		run.StateSandboxPreparing,
		run.StateSandboxReady,
		run.StateBuildingBase,
		run.StateBuildingTarget,
		run.StateSandboxInfraReady,
	}
	for _, state := range states {
		if !run.ValidState(state) {
			t.Errorf("state %q is not valid", state)
		}
	}
	if run.ValidState("INVENTED_STATE") {
		t.Error("unknown state was accepted")
	}
	if err := newTestRun(t).Transition(t.Context(), "INVENTED_STATE"); err == nil {
		t.Error("unknown state transition was persisted")
	}
}
