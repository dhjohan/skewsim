package execution_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dhjohan/skewsim/internal/execution"
	"github.com/dhjohan/skewsim/internal/oci"
	"github.com/dhjohan/skewsim/internal/run"
)

func TestExecuteCompletesAndPersistsEvidence(t *testing.T) {
	f := newFixture(t)
	f.Runtime.logs = oci.ContainerLogs{
		Stdout: []byte("build output\n"),
		Stderr: []byte("build warning\n"),
	}

	result, err := execution.Execute(t.Context(), f.Request)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if result.Outcome != execution.OutcomeCompleted {
		t.Fatalf("outcome = %q, want %q", result.Outcome, execution.OutcomeCompleted)
	}
	if result.Evidence.Wait.ExitCode != 0 || !result.Evidence.Wait.OOMKnown {
		t.Errorf("wait evidence = %+v, want exit 0 with known OOM state", result.Evidence.Wait)
	}
	if result.Evidence.FailureKind != "" || result.Evidence.FailureErr != "" {
		t.Errorf("failure evidence = %q/%q, want none", result.Evidence.FailureKind, result.Evidence.FailureErr)
	}
	if result.Evidence.StartedAt.IsZero() || result.Evidence.FinishedAt.IsZero() {
		t.Error("evidence has no timestamps")
	}
	if result.Evidence.FinishedAt.Before(result.Evidence.StartedAt) {
		t.Error("finished timestamp precedes the started timestamp")
	}

	// The container lifecycle is driven exactly once, in order, and a completed
	// wait is never followed by a stop or a kill.
	wantOrder := []string{
		"probe", "ensure-image", "create-network", "create-container",
		"start-container", "wait-container", "read-container-logs",
	}
	if !equalStrings(f.Runtime.order, wantOrder) {
		t.Errorf("call order = %v, want %v", f.Runtime.order, wantOrder)
	}
	if len(f.Runtime.stopped) != 0 || len(f.Runtime.killed) != 0 {
		t.Errorf("a completed execution cleaned the container up: stopped=%v killed=%v", f.Runtime.stopped, f.Runtime.killed)
	}
	if !equalStrings(f.Runtime.started, []string{fakeContainerID}) || !equalStrings(f.Runtime.waited, []string{fakeContainerID}) {
		t.Errorf("lifecycle drove the wrong containers: started=%v waited=%v", f.Runtime.started, f.Runtime.waited)
	}
	if len(f.Runtime.logOptions) != 1 || f.Runtime.logOptions[0].MaxBytesPerStream != testLogLimit {
		t.Errorf("log options = %+v, want one read bounded by %d", f.Runtime.logOptions, testLogLimit)
	}
	if !f.Runtime.logCtxAlive {
		t.Error("log read used a context that was already dead")
	}
	if status := runStatus(t, f.Run); status != run.StateSandboxReady {
		t.Errorf("run status = %q, want %q", status, run.StateSandboxReady)
	}
}

func TestExecutePreservesNonZeroExit(t *testing.T) {
	f := newFixture(t)
	f.Runtime.waitFn = func(context.Context, string) (oci.ContainerResult, error) {
		return oci.ContainerResult{ExitCode: 7, OOMKnown: true}, nil
	}

	result, err := execution.Execute(t.Context(), f.Request)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if result.Outcome != execution.OutcomeNonZeroExit {
		t.Fatalf("outcome = %q, want %q", result.Outcome, execution.OutcomeNonZeroExit)
	}
	if result.Evidence.Wait.ExitCode != 7 {
		t.Errorf("exit code = %d, want 7", result.Evidence.Wait.ExitCode)
	}
	if result.Evidence.FailureKind != "" || result.Evidence.FailureErr != "" {
		t.Errorf("failure evidence = %q/%q, want none for an observed exit", result.Evidence.FailureKind, result.Evidence.FailureErr)
	}
	if len(f.Runtime.stopped) != 0 || len(f.Runtime.killed) != 0 {
		t.Errorf("a nonzero exit cleaned the container up: stopped=%v killed=%v", f.Runtime.stopped, f.Runtime.killed)
	}
	if !hasArtifact(t, f.Run, executionRecordFile) {
		t.Error("execution record was not persisted for a nonzero exit")
	}
}

func TestExecuteTimesOutAndStopsTheContainer(t *testing.T) {
	f := newFixture(t)
	f.Request.ExecutionTimeout = 150 * time.Millisecond
	f.Runtime.waitFn = blockingWait(oci.FailureContainerWait)

	result, err := execution.Execute(t.Context(), f.Request)
	if err == nil {
		t.Fatal("Execute returned no error for a timed-out execution")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("error = %v, want the wrapped execution deadline", err)
	}
	if result.Outcome != execution.OutcomeTimedOut {
		t.Fatalf("outcome = %q, want %q", result.Outcome, execution.OutcomeTimedOut)
	}
	if result.Evidence.Wait.ExitCode != 0 || result.Evidence.Wait.OOMKnown {
		t.Errorf("wait evidence = %+v, want no fabricated exit", result.Evidence.Wait)
	}
	// The wait's own classification is preserved.
	if result.Evidence.FailureKind != oci.FailureContainerWait {
		t.Errorf("failure kind = %q, want %q", result.Evidence.FailureKind, oci.FailureContainerWait)
	}
	if !equalStrings(f.Runtime.stopped, []string{fakeContainerID}) {
		t.Errorf("stopped = %v, want the timed-out container stopped once", f.Runtime.stopped)
	}
	if len(f.Runtime.stopGrants) != 1 || f.Runtime.stopGrants[0] != testStopGrace {
		t.Errorf("stop grace = %v, want [%s]", f.Runtime.stopGrants, testStopGrace)
	}
	if !f.Runtime.stopCtxAlive {
		t.Error("cleanup stop used the expired execution context")
	}
	// A stop that succeeds must not be followed by a kill.
	if len(f.Runtime.killed) != 0 {
		t.Errorf("killed = %v, want no kill after a successful stop", f.Runtime.killed)
	}
}

func TestExecuteTimeoutKillsWhenStopFailsAndKeepsTheOriginalCause(t *testing.T) {
	f := newFixture(t)
	f.Request.ExecutionTimeout = 150 * time.Millisecond
	f.Runtime.waitFn = blockingWait(oci.FailureContainerWait)
	f.Runtime.stopErr = oci.NewError(oci.FailureContainerStop, "stop container "+fakeContainerID, errors.New("daemon refused"))
	f.Runtime.killErr = oci.NewError(oci.FailureContainerKill, "kill container "+fakeContainerID, errors.New("daemon refused"))

	result, err := execution.Execute(t.Context(), f.Request)
	if err == nil {
		t.Fatal("Execute returned no error for a timed-out execution")
	}
	if result.Outcome != execution.OutcomeTimedOut {
		t.Fatalf("outcome = %q, want %q", result.Outcome, execution.OutcomeTimedOut)
	}
	// Cleanup failures must never replace the original cause.
	if result.Evidence.FailureKind != oci.FailureContainerWait {
		t.Errorf("failure kind = %q, want the preserved %q", result.Evidence.FailureKind, oci.FailureContainerWait)
	}
	if !equalStrings(f.Runtime.stopped, []string{fakeContainerID}) {
		t.Errorf("stopped = %v, want the stop attempt", f.Runtime.stopped)
	}
	if !equalStrings(f.Runtime.killed, []string{fakeContainerID}) {
		t.Errorf("killed = %v, want the kill after the stop failure", f.Runtime.killed)
	}
	if !f.Runtime.killCtxAlive {
		t.Error("cleanup kill used the expired execution context")
	}
	for _, want := range []string{
		string(oci.FailureContainerStop),
		string(oci.FailureContainerKill),
		"stop container " + fakeContainerID,
		"kill container " + fakeContainerID,
	} {
		if !strings.Contains(result.Evidence.FailureErr, want) {
			t.Errorf("failure text = %q, want it to record %q", result.Evidence.FailureErr, want)
		}
	}
	if !strings.Contains(result.Evidence.FailureErr, string(oci.FailureContainerWait)) {
		t.Errorf("failure text = %q, want the original wait failure first", result.Evidence.FailureErr)
	}
}

func TestExecuteTimeoutKillSucceedsAfterStopFailure(t *testing.T) {
	f := newFixture(t)
	f.Request.ExecutionTimeout = 150 * time.Millisecond
	f.Runtime.waitFn = blockingWait(oci.FailureContainerWait)
	f.Runtime.stopErr = oci.NewError(oci.FailureContainerStop, "stop container "+fakeContainerID, errors.New("daemon refused"))

	result, err := execution.Execute(t.Context(), f.Request)
	if err == nil {
		t.Fatal("Execute returned no error for a timed-out execution")
	}
	if result.Outcome != execution.OutcomeTimedOut {
		t.Fatalf("outcome = %q, want %q", result.Outcome, execution.OutcomeTimedOut)
	}
	if !equalStrings(f.Runtime.killed, []string{fakeContainerID}) {
		t.Errorf("killed = %v, want the kill after the stop failure", f.Runtime.killed)
	}
	if !strings.Contains(result.Evidence.FailureErr, string(oci.FailureContainerStop)) {
		t.Errorf("failure text = %q, want the stop failure recorded", result.Evidence.FailureErr)
	}
	if strings.Contains(result.Evidence.FailureErr, string(oci.FailureContainerKill)) {
		t.Errorf("failure text = %q, want no kill failure", result.Evidence.FailureErr)
	}
}

func TestExecuteParentCancellationCancelsAndStopsOnADetachedContext(t *testing.T) {
	f := newFixture(t)
	f.Runtime.waitFn = blockingWait(oci.FailureContainerWait)

	parent, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		time.Sleep(80 * time.Millisecond)
		cancel()
	}()

	result, err := execution.Execute(parent, f.Request)
	if err == nil {
		t.Fatal("Execute returned no error for a cancelled parent")
	}
	if !errors.Is(err, context.Canceled) {
		t.Errorf("error = %v, want the wrapped cancellation", err)
	}
	if result.Outcome != execution.OutcomeCancelled {
		t.Fatalf("outcome = %q, want %q", result.Outcome, execution.OutcomeCancelled)
	}
	if !equalStrings(f.Runtime.stopped, []string{fakeContainerID}) {
		t.Errorf("stopped = %v, want the cancelled run's container stopped", f.Runtime.stopped)
	}
	// The stop must run on a detached context: the parent is already cancelled,
	// so a derived context would have been dead before the call.
	if !f.Runtime.stopCtxAlive {
		t.Error("cleanup stop used the cancelled parent context")
	}
	if len(f.Runtime.killed) != 0 {
		t.Errorf("killed = %v, want no kill after a successful stop", f.Runtime.killed)
	}
	if f.Run.HasActiveHeartbeat() {
		t.Error("heartbeat stayed registered after Execute returned")
	}
}

func TestExecuteHeartbeatWriteFailureLosesTheRun(t *testing.T) {
	f := newFixture(t)
	f.Request.HeartbeatInterval = 10 * time.Millisecond
	f.Request.ExecutionTimeout = 5 * time.Second
	f.Runtime.waitFn = blockingWait(oci.FailureContainerWait)

	// The heartbeat starts inside Execute, so the lease file is removed while
	// the supervised wait is already in flight. The next refresh fails, the
	// watcher cancels runCtx, and the wait observes that cancellation.
	disableLeaseWritesAfter(60*time.Millisecond, f.Run)

	result, err := execution.Execute(t.Context(), f.Request)
	if err == nil {
		t.Fatal("Execute returned no error for a lost run lease")
	}
	if !errors.Is(err, run.ErrHeartbeatLost) {
		t.Errorf("error = %v, want a wrap of run.ErrHeartbeatLost", err)
	}
	if result.Outcome != execution.OutcomeHeartbeatLost {
		t.Fatalf("outcome = %q, want %q", result.Outcome, execution.OutcomeHeartbeatLost)
	}
	// The heartbeat loss outranks the wait failure it caused, so the recorded
	// text leads with the run package's own sentinel and carries the underlying
	// write cause as one bounded line.
	if !strings.HasPrefix(result.Evidence.FailureErr, run.ErrHeartbeatLost.Error()) {
		t.Errorf("failure text = %q, want it to lead with %q", result.Evidence.FailureErr, run.ErrHeartbeatLost.Error())
	}
	if strings.Contains(result.Evidence.FailureErr, "\n") || len(result.Evidence.FailureErr) > 512 {
		t.Errorf("failure text = %q, want one bounded line", result.Evidence.FailureErr)
	}
	// A lease write failure is not a daemon-connectivity failure, so no OCI
	// failure kind is invented for it.
	if result.Evidence.FailureKind != "" {
		t.Errorf("failure kind = %q, want none for a lease write failure", result.Evidence.FailureKind)
	}
	// The watcher cancelled runCtx, not the caller's context, so the wait was
	// cancelled rather than expired.
	if f.Runtime.lastWaitErr == nil || !errors.Is(f.Runtime.lastWaitErr, context.Canceled) {
		t.Errorf("wait error = %v, want a cancellation of the run context", f.Runtime.lastWaitErr)
	}
	if !equalStrings(f.Runtime.stopped, []string{fakeContainerID}) {
		t.Errorf("stopped = %v, want the container stopped so it is not left running", f.Runtime.stopped)
	}
	if f.Run.HasActiveHeartbeat() {
		t.Error("heartbeat stayed registered after Execute returned")
	}
}

func TestExecuteContainerStartFailureIsInfrastructureError(t *testing.T) {
	f := newFixture(t)
	startErr := oci.NewError(oci.FailureContainerStart, "start container "+fakeContainerID, errors.New("daemon refused"))
	f.Runtime.startErr = startErr

	result, err := execution.Execute(t.Context(), f.Request)
	if !errors.Is(err, startErr) {
		t.Fatalf("error = %v, want the classified start failure", err)
	}
	if result.Outcome != execution.OutcomeInfrastructureError {
		t.Fatalf("outcome = %q, want %q", result.Outcome, execution.OutcomeInfrastructureError)
	}
	if result.Evidence.FailureKind != oci.FailureContainerStart {
		t.Errorf("failure kind = %q, want %q", result.Evidence.FailureKind, oci.FailureContainerStart)
	}
	// A container that may have started must not be left running.
	if !equalStrings(f.Runtime.stopped, []string{fakeContainerID}) {
		t.Errorf("stopped = %v, want the cleanup attempt", f.Runtime.stopped)
	}
}

func TestExecuteTransitionFailureIsInfrastructureError(t *testing.T) {
	f := newFixture(t)
	runRecord := filepath.Join(f.Run.StateDir(), "run.json")
	if err := os.Rename(runRecord, runRecord+".disabled"); err != nil {
		t.Fatalf("remove run record: %v", err)
	}

	result, err := execution.Execute(t.Context(), f.Request)
	if err == nil {
		t.Fatal("Execute returned no error for an unusable run record")
	}
	if result.Outcome != execution.OutcomeInfrastructureError {
		t.Fatalf("outcome = %q, want %q", result.Outcome, execution.OutcomeInfrastructureError)
	}
	if result.Outcome == execution.OutcomeCompleted {
		t.Error("an infrastructure failure must never report completed")
	}
	// Nothing runtime-owned happened, and no heartbeat was ever registered.
	if f.Runtime.probeCalls != 0 || len(f.Runtime.containers) != 0 {
		t.Errorf("runtime was used: %v", f.Runtime.order)
	}
	if f.Run.HasActiveHeartbeat() {
		t.Error("a failed transition started a heartbeat")
	}
	// The failure is still auditable: the evidence record is written.
	if !hasArtifact(t, f.Run, executionRecordFile) {
		t.Error("execution record was not persisted for the failure")
	}
}

func TestExecutePrepareFailureClassifiesAndLeavesTheLedgerForClose(t *testing.T) {
	f := newFixture(t)
	createErr := oci.NewError(oci.FailureContainerCreate, "create container "+fakeContainerName, errors.New("daemon refused"))
	f.Runtime.containerErr = createErr

	result, err := execution.Execute(t.Context(), f.Request)
	if !errors.Is(err, createErr) {
		t.Fatalf("error = %v, want the classified create failure", err)
	}
	if result.Outcome != execution.OutcomeInfrastructureError {
		t.Fatalf("outcome = %q, want %q", result.Outcome, execution.OutcomeInfrastructureError)
	}
	if result.Evidence.FailureKind != oci.FailureContainerCreate {
		t.Errorf("failure kind = %q, want %q", result.Evidence.FailureKind, oci.FailureContainerCreate)
	}
	// Preparation never starts or waits on a container.
	if len(f.Runtime.started) != 0 || len(f.Runtime.waited) != 0 {
		t.Errorf("a failed preparation drove the container lifecycle: started=%v waited=%v", f.Runtime.started, f.Runtime.waited)
	}
	// Both planned resources stay outstanding until the caller closes the run.
	if got := outstandingKeys(t, f.Run); !equalStrings(got, []string{"network/network", "container/container"}) {
		t.Errorf("outstanding resources = %v, want the network and the planned container", got)
	}
}

func TestExecuteSandboxReadyTransitionFailureIsInfrastructureError(t *testing.T) {
	f := newFixture(t)
	// Break the run record between preparation and the SANDBOX_READY transition,
	// which is the last durable write before the container starts.
	runRecord := filepath.Join(f.Run.StateDir(), "run.json")
	disabled := runRecord + ".disabled"
	f.Runtime.afterCreateContainer = func() {
		if err := os.Rename(runRecord, disabled); err != nil {
			t.Errorf("disable run record: %v", err)
		}
	}

	result, err := execution.Execute(t.Context(), f.Request)
	if err == nil {
		t.Fatal("Execute returned no error for an unusable run record")
	}
	if result.Outcome != execution.OutcomeInfrastructureError {
		t.Fatalf("outcome = %q, want %q", result.Outcome, execution.OutcomeInfrastructureError)
	}
	// The container exists but was never started, so it is stopped.
	if len(f.Runtime.started) != 0 {
		t.Errorf("started = %v, want no start after a failed transition", f.Runtime.started)
	}
	if !equalStrings(f.Runtime.stopped, []string{fakeContainerID}) {
		t.Errorf("stopped = %v, want the cleanup attempt", f.Runtime.stopped)
	}
	if !hasArtifact(t, f.Run, executionRecordFile) {
		t.Error("execution record was not persisted for the failure")
	}
}

func TestExecuteEvidenceWriteFailureDegradesCompleted(t *testing.T) {
	f := newFixture(t)
	// Block the evidence record so a captured exit code cannot be reported as a
	// completed execution without its durable audit trail.
	if err := os.MkdirAll(filepath.Join(f.Run.StateDir(), executionRecordFile), 0o700); err != nil {
		t.Fatalf("block execution record: %v", err)
	}

	result, err := execution.Execute(t.Context(), f.Request)
	if err == nil {
		t.Fatal("Execute reported success although the evidence record could not be written")
	}
	if result.Outcome != execution.OutcomeInfrastructureError {
		t.Fatalf("outcome = %q, want %q", result.Outcome, execution.OutcomeInfrastructureError)
	}
	// The observed exit code survives; only the missing durable record degrades.
	if result.Evidence.Wait.ExitCode != 0 || !result.Evidence.Wait.OOMKnown {
		t.Errorf("wait evidence = %+v, want the preserved exit", result.Evidence.Wait)
	}
	if !strings.Contains(result.Evidence.FailureErr, executionRecordFile) {
		t.Errorf("failure text = %q, want the evidence write failure recorded", result.Evidence.FailureErr)
	}
	if result.Outcome == execution.OutcomeCompleted {
		t.Error("evidence loss must never report a completed execution")
	}
}

func TestExecutePreparationSurvivesParentCancellationAndIsAbandoned(t *testing.T) {
	f := newFixture(t)
	release := make(chan struct{})
	f.Runtime.blockCreateNetwork = release

	parent, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		time.Sleep(20 * time.Millisecond)
		cancel() // the caller gives up while the sandbox is being prepared
		time.Sleep(10 * time.Millisecond)
		close(release) // the detached preparation still finishes its ledger writes
	}()

	result, err := execution.Execute(parent, f.Request)
	if err == nil {
		t.Fatal("Execute reported success for a cancelled parent")
	}
	if !errors.Is(err, context.Canceled) {
		t.Errorf("error = %v, want the wrapped cancellation", err)
	}
	if result.Outcome != execution.OutcomeCancelled {
		t.Fatalf("outcome = %q, want %q", result.Outcome, execution.OutcomeCancelled)
	}
	// Preparation survived on the detached context, so both planned resources
	// exist, and the created container was never started.
	if len(f.Runtime.started) != 0 {
		t.Errorf("started = %v, want a cancelled run to never reach the runtime", f.Runtime.started)
	}
	if !equalStrings(f.Runtime.stopped, []string{fakeContainerID}) {
		t.Errorf("stopped = %v, want the abandoned container stopped", f.Runtime.stopped)
	}
	// The ledger keeps every planned resource for the caller to reconcile.
	if got := outstandingKeys(t, f.Run); !equalStrings(got, []string{"network/network", "container/container"}) {
		t.Errorf("outstanding resources = %v, want both planned resources", got)
	}
	if closeErr := closeRun(t, f.Run); closeErr != nil {
		t.Fatalf("Close: %v", closeErr)
	}
	if got := outstandingKeys(t, f.Run); len(got) != 0 {
		t.Errorf("outstanding resources after close = %v, want none", got)
	}
}

func TestExecuteRejectsUnreadyReadinessPolicyWithoutSideEffects(t *testing.T) {
	f := newFixture(t)
	// The readiness policy is caller-supplied, so an advisory-only policy is a
	// rejected request rather than a runtime observation.
	policy := oci.ReadinessPolicy{RequireRootless: true, MinAPIVersion: oci.MinimumAPIVersion}
	f.Request.Readiness = &policy

	result, err := execution.Execute(t.Context(), f.Request)
	if !oci.IsKind(err, oci.FailureSandboxPolicy) {
		t.Fatalf("error = %v, want a sandbox policy violation", err)
	}
	if result.Outcome != "" {
		t.Errorf("outcome = %q, want none for a rejected request", result.Outcome)
	}
	if f.Runtime.probeCalls != 0 || len(f.Runtime.containers) != 0 {
		t.Errorf("a rejected request reached the runtime: %v", f.Runtime.order)
	}
	if f.Run.HasActiveHeartbeat() {
		t.Error("a rejected request started a heartbeat")
	}
	if got := outstandingKeys(t, f.Run); len(got) != 0 {
		t.Errorf("outstanding resources = %v, want none", got)
	}
	if hasArtifact(t, f.Run, executionRecordFile) {
		t.Error("a rejected request persisted evidence")
	}
	if status := runStatus(t, f.Run); status != run.StateSnapshotReady {
		t.Errorf("run status = %q, want %q untouched", status, run.StateSnapshotReady)
	}
}

// equalStrings compares two string slices, treating nil and empty as equal.
func equalStrings(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}
