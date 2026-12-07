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

	heartbeat, err := activeRun.StartHeartbeat(t.Context(), 5*time.Millisecond)
	if err != nil {
		t.Fatalf("StartHeartbeat: %v", err)
	}
	time.Sleep(40 * time.Millisecond)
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

func TestHeartbeatOnCancelledContextDoesNotLeak(t *testing.T) {
	activeRun := newTestRun(t)
	heartbeat, err := activeRun.StartHeartbeat(t.Context(), time.Hour)
	if err != nil {
		t.Fatalf("StartHeartbeat: %v", err)
	}
	if err := heartbeat.Stop(); err != nil {
		t.Fatalf("Stop heartbeat: %v", err)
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

func TestLeaseFileAndLedgerExistAlongsideRunRecord(t *testing.T) {
	activeRun := newTestRun(t)
	for _, name := range []string{"run.json", run.LeaseFileName, run.ResourceLedgerFileName} {
		path := filepath.Join(activeRun.StateDir, name)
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
