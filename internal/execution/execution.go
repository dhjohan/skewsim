// Package execution runs one command inside one hardened sandbox, supervises
// the run heartbeat, collects bounded evidence, and returns a stable outcome.
//
// The package has no compatibility vocabulary. OutcomeCompleted reports that a
// container ran to completion and its exit status was observed; that is
// execution evidence and nothing more. Infrastructure failure, heartbeat loss,
// timeout, and cancellation are separate outcomes so no downstream layer can
// present an unavailable runtime, a lost lease, or an interrupted wait as a
// workload result.
//
// Execute never closes the run. The caller owns Run.Close, which reconciles the
// durable resource ledger, stops the heartbeat, and persists the terminal lease;
// every failure path here deliberately leaves the ledger intact for exactly that
// reason.
package execution

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/dhjohan/skewsim/internal/oci"
	"github.com/dhjohan/skewsim/internal/run"
	"github.com/dhjohan/skewsim/internal/sandbox"
)

// Request is the complete trusted input for one supervised execution. Every
// value is supplied by the orchestrator; nothing is silently defaulted, because
// a default could quietly weaken the execution contract.
type Request struct {
	// Runtime is the container runtime boundary. It is required so execution
	// can never fall back to a host process.
	Runtime oci.Runtime
	// ActiveRun is the durable run record that owns every created resource.
	ActiveRun *run.Run
	// Spec compiles into the hardened container the command runs in.
	Spec sandbox.SandboxSpec
	// ToolVersion is recorded on every run-scoped resource label.
	ToolVersion string
	// Readiness is the runtime capability policy enforced before preparation.
	Readiness *oci.ReadinessPolicy
	// HeartbeatInterval is the run-lease refresh interval. It must be positive
	// and inside the bounds internal/run enforces.
	HeartbeatInterval time.Duration
	// ExecutionTimeout bounds start and wait of the command's container.
	ExecutionTimeout time.Duration
	// StopGrace is the graceful stop period requested during cleanup.
	StopGrace time.Duration
	// LogLimit bounds each of the stdout and stderr captures. It must be
	// positive so evidence collection can never request an unbounded read.
	LogLimit int64
	// PersistLogs writes the bounded streams as owner-only run artifacts.
	PersistLogs bool
}

// Outcome is the stable classification of one supervised execution. The values
// are a taxonomy, not a verdict: "completed" means the container ran and its
// exit status was observed.
type Outcome string

const (
	// OutcomeCompleted reports a container that exited with status zero.
	OutcomeCompleted Outcome = "completed"
	// OutcomeNonZeroExit reports a container that exited with a nonzero status.
	// The exit code is preserved in Evidence.Wait.
	OutcomeNonZeroExit Outcome = "nonzero-exit"
	// OutcomeTimedOut reports an execution that exceeded ExecutionTimeout.
	OutcomeTimedOut Outcome = "timed-out"
	// OutcomeCancelled reports a parent context that was cancelled.
	OutcomeCancelled Outcome = "cancelled"
	// OutcomeHeartbeatLost reports a run lease that could no longer be kept
	// fresh. It outranks every other observation.
	OutcomeHeartbeatLost Outcome = "heartbeat-lost"
	// OutcomeInfrastructureError reports a runtime, ledger, or evidence failure
	// that is not a workload result.
	OutcomeInfrastructureError Outcome = "infrastructure-error"
)

// Evidence is the bounded record of one execution. It deliberately carries no
// verdict field: exit status, OOM state, captured streams, and failure text are
// observations, never conclusions.
type Evidence struct {
	// StartedAt marks the beginning of the supervised run.
	StartedAt time.Time
	// FinishedAt is recorded after the wait and after any stop or kill attempt.
	FinishedAt time.Time
	// Wait is the preserved runtime wait result. A successful wait survives
	// into every path, including evidence failures.
	Wait oci.ContainerResult
	// Logs holds the bounded, stream-separated container output.
	Logs oci.ContainerLogs
	// LogFiles names the persisted log artifacts, when they were requested.
	LogFiles []string
	// FailureKind is the stable classification of the primary failure, if any.
	FailureKind oci.FailureKind
	// FailureErr is the sanitized, bounded failure text, supplemental cleanup
	// and evidence failures included.
	FailureErr string
}

// Result pairs one outcome with its evidence. Callers that need a compatibility
// conclusion must derive it elsewhere; this package never supplies one.
type Result struct {
	Outcome  Outcome
	Evidence Evidence
}

// Execute runs one command inside one hardened sandbox.
//
// The supervision sequence is: validate, enter SANDBOX_PREPARING, start the run
// heartbeat, prepare the sandbox on a detached-but-bounded context, enter
// SANDBOX_READY, start the container, wait for it, then collect bounded
// evidence. Outcome precedence is mandatory and is documented on decide.
//
// The returned error is non-nil for every outcome except OutcomeCompleted and
// OutcomeNonZeroExit: those two are observed executions, while the other four
// describe a run that did not produce a usable result. Request validation
// failures return a zero Result and no side effects at all.
//
// Execute never calls Run.Close. The caller owns reconciliation.
func Execute(ctx context.Context, req Request) (Result, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	// Validation is the only step that may reject a request without side
	// effects: no transition, no heartbeat, no ledger entry, no artifact.
	if err := req.validate(); err != nil {
		return Result{}, err
	}

	runCtx, cancelRun := context.WithCancel(ctx)
	execCtx, cancelExec := context.WithTimeout(runCtx, req.ExecutionTimeout)
	defer cancelRun()
	defer cancelExec()

	x := &execution{
		req:       req,
		parent:    ctx,
		exec:      execCtx,
		watch:     newHeartbeatWatch(),
		startedAt: time.Now().UTC(),
	}

	// 1. The run enters SANDBOX_PREPARING before any runtime object exists.
	if err := req.ActiveRun.Transition(ctx, run.StateSandboxPreparing); err != nil {
		return x.terminate(ctx, &failure{
			operation: "transition run to " + run.StateSandboxPreparing,
			err:       err,
		})
	}

	// 2. The heartbeat is started exactly once. Duplicate starts are rejected
	// by internal/run, and a second attempt would either fail or race this one,
	// so a rejected start ends the execution instead of retrying.
	heartbeat, err := req.ActiveRun.StartHeartbeat(runCtx, req.HeartbeatInterval)
	if err != nil {
		return x.terminate(ctx, &failure{operation: "start run heartbeat", err: err})
	}
	defer heartbeat.Stop()

	watchDone := watchHeartbeat(heartbeat, x.watch, cancelRun)
	defer stopHeartbeatWatch(x.watch, watchDone)

	// 3. Preparation runs on a detached-but-bounded context: a parent cancelled
	// mid-preparation must still let the ledger record every resource so Close
	// can reconcile them instead of leaking unowned objects.
	prepared, err := x.prepare(ctx)
	if err != nil {
		return x.terminate(ctx, &failure{
			kind:      failureKind(err),
			operation: "prepare sandbox",
			err:       err,
		})
	}
	x.container = prepared.Container.ID
	if x.container == "" {
		return x.terminate(ctx, &failure{
			operation: "prepare sandbox",
			err:       errors.New("prepared sandbox has no container runtime identity"),
		})
	}

	// A parent cancelled during preparation must not reach the runtime even
	// though preparation itself survived on the detached context.
	if ctxErr := ctx.Err(); ctxErr != nil {
		return x.terminate(ctx, &failure{
			operation: "start sandbox container " + x.container,
			err:       ctxErr,
		})
	}

	// 4. The sandbox infrastructure is ready; the container is still not started.
	if err := req.ActiveRun.Transition(ctx, run.StateSandboxReady); err != nil {
		return x.terminate(ctx, &failure{
			operation: "transition run to " + run.StateSandboxReady,
			err:       err,
		})
	}

	// 5. Start and wait are the only runtime calls that carry the execution
	// budget, so the workload's own clock, not the orchestrator's, applies.
	if err := req.Runtime.StartContainer(execCtx, x.container); err != nil {
		return x.terminate(ctx, &failure{
			kind:      failureKind(err),
			operation: "start container " + x.container,
			err:       err,
		})
	}

	wait, err := req.Runtime.WaitContainer(execCtx, x.container)
	if err != nil {
		return x.terminate(ctx, &failure{
			kind:      failureKind(err),
			operation: "wait for container " + x.container,
			err:       err,
		})
	}
	x.hasResult = true
	x.wait = wait

	// 6. Bounded evidence is collected after the container exits, on a detached
	// context: the workload is finished, so the caller's clock no longer applies,
	// but an unresponsive daemon must not hang the run forever.
	logs, logErr := x.readLogs(ctx)
	x.logs = logs

	var primary *failure
	if logErr != nil {
		kind, classified := oci.KindOf(logErr)
		if !classified {
			// Evidence loss must be classified even when the runtime returned
			// an unclassified error.
			kind = oci.FailureContainerLogs
		}
		primary = &failure{
			kind:      kind,
			operation: "read container logs for " + x.container,
			err:       logErr,
		}
	}

	return x.terminate(ctx, primary)
}

// execution is the mutable state of one supervised execution. It is owned by
// the goroutine running Execute; only heartbeatWatch is shared with the
// supervision goroutine, and that field is mutex-protected.
type execution struct {
	req    Request
	parent context.Context
	exec   context.Context
	watch  *heartbeatWatch

	// container is the runtime identity returned by sandbox preparation.
	container string
	// startedAt and finished bound the supervised run.
	startedAt time.Time
	finished  time.Time

	// hasResult reports whether a trustworthy wait result exists.
	hasResult bool
	wait      oci.ContainerResult
	// logsRead reports whether a bounded log capture was attempted, which only
	// happens after a valid wait exit.
	logsRead bool
	logs     oci.ContainerLogs

	// primaryKind/primaryOp/primaryErr are the first cause worth reporting.
	// Supplemental cleanup and evidence problems are appended to notes and
	// never replace them.
	primaryKind oci.FailureKind
	primaryOp   string
	primaryErr  error
	notes       []string

	// logFiles names the log artifacts that were actually written.
	logFiles []string
}

// failure is one classified reason the run did not produce a usable result.
type failure struct {
	kind      oci.FailureKind
	operation string
	err       error
}

// failureKind reports the stable classification carried by err, if any.
func failureKind(err error) oci.FailureKind {
	kind, _ := oci.KindOf(err)
	return kind
}

// validate rejects an untenable request before any side effect happens. A
// rejected request is a policy decision about the caller's input, never a
// daemon failure, and it leaves the run record, lease, ledger, and artifact set
// untouched.
//
// The heartbeat interval bounds internal/run enforces (10ms..5m) are
// deliberately not duplicated here: an interval the run package refuses is
// reported as an infrastructure error by the start step rather than as a second,
// drifting copy of that rule.
func (r Request) validate() error {
	switch {
	case r.Runtime == nil:
		return policyError("validate execution request", errors.New("runtime is required"))
	case r.ActiveRun == nil:
		return policyError("validate execution request", errors.New("active run is required"))
	case r.Readiness == nil:
		return policyError("validate execution request", errors.New("readiness policy is required"))
	case strings.TrimSpace(r.ToolVersion) == "":
		return policyError("validate execution request", errors.New("tool version is required"))
	case r.HeartbeatInterval <= 0:
		return policyError("validate execution request", fmt.Errorf("heartbeat interval %s must be positive", r.HeartbeatInterval))
	case r.ExecutionTimeout <= 0:
		return policyError("validate execution request", fmt.Errorf("execution timeout %s must be positive", r.ExecutionTimeout))
	case r.StopGrace <= 0:
		return policyError("validate execution request", fmt.Errorf("stop grace %s must be positive", r.StopGrace))
	case r.LogLimit <= 0:
		return policyError("validate execution request", fmt.Errorf("log limit %d must be positive", r.LogLimit))
	}
	if err := validateReadinessPolicy(*r.Readiness); err != nil {
		return policyError("validate readiness policy", err)
	}
	// Compilation is the sandbox layer's own policy decision and is already
	// classified, so its error is propagated unchanged.
	if _, err := r.Spec.Compile(); err != nil {
		return err
	}
	return nil
}

// prepare creates the sandbox on a detached-but-bounded context.
func (x *execution) prepare(ctx context.Context) (sandbox.PreparedSandbox, error) {
	prepareCtx, cancel := detached(ctx, x.req.ExecutionTimeout+prepareGrace)
	defer cancel()

	return sandbox.Prepare(prepareCtx, sandbox.PrepareOptions{
		Runtime:     x.req.Runtime,
		Run:         x.req.ActiveRun,
		Spec:        x.req.Spec,
		ToolVersion: x.req.ToolVersion,
		Readiness:   x.req.Readiness,
	})
}

// readLogs captures the bounded streams after the container exits.
func (x *execution) readLogs(ctx context.Context) (oci.ContainerLogs, error) {
	logCtx, cancel := detached(ctx, evidenceGrace)
	defer cancel()

	logs, err := x.req.Runtime.ReadContainerLogs(logCtx, x.container, oci.LogOptions{
		MaxBytesPerStream: x.req.LogLimit,
	})
	x.logsRead = true
	return logs, err
}

// abandonContainer stops a container that may still be running. The stop and any
// following kill run on detached bounded contexts so a cancelled or expired
// parent cannot strand the container; both failures are recorded as
// supplemental evidence and never replace the primary classification.
func (x *execution) abandonContainer(ctx context.Context) {
	stopCtx, cancelStop := detached(ctx, x.req.StopGrace+stopCleanupMargin)
	defer cancelStop()

	if err := x.req.Runtime.StopContainer(stopCtx, x.container, x.req.StopGrace); err != nil {
		x.note("stop container "+x.container, err)

		killCtx, cancelKill := detached(ctx, x.req.StopGrace+killCleanupMargin)
		defer cancelKill()
		if killErr := x.req.Runtime.KillContainer(killCtx, x.container); killErr != nil {
			x.note("kill container "+x.container, killErr)
		}
	}
}

// recordFailure keeps the first cause worth reporting. Cleanup and evidence
// problems discovered later are notes, because rewriting the cause would hide
// why the run failed in the first place.
func (x *execution) recordFailure(f failure) {
	if x.primaryErr != nil {
		return
	}
	x.primaryKind = f.kind
	x.primaryOp = f.operation
	x.primaryErr = f.err
}

// note appends supplemental failure text. It never replaces the classification.
func (x *execution) note(operation string, err error) {
	if err == nil {
		return
	}
	text := oneLine(err.Error())
	if operation != "" && !strings.HasPrefix(text, operation) {
		text = operation + ": " + text
	}
	x.notes = append(x.notes, text)
}

// terminate finalizes one execution: it stops a container that may still be
// running, records the outcome, persists bounded evidence, and returns the
// stable result. primary may be nil when the execution itself succeeded.
func (x *execution) terminate(ctx context.Context, primary *failure) (Result, error) {
	// A lost run lease is the most specific failure this layer can report, and
	// it usually caused the wait failure that would otherwise be primary.
	if loss := x.watch.loss(); loss != nil {
		primary = &failure{
			kind:      heartbeatFailureKind(loss),
			operation: "supervise run heartbeat",
			err:       loss,
		}
	}
	if primary != nil {
		x.recordFailure(*primary)
	}

	// A container that may still be running is stopped before evidence is
	// finalized. A valid wait result means it already exited, so stopping it
	// would be meaningless.
	if x.container != "" && !x.hasResult {
		x.abandonContainer(ctx)
	}
	x.finished = time.Now().UTC()

	var problems []error
	// Log artifacts are only written when output was actually captured: a run
	// that never produced a trustworthy exit must not leave empty evidence
	// files behind that imply a capture happened.
	if x.req.PersistLogs && x.logsRead {
		if err := x.persistLogs(); err != nil {
			problems = append(problems, err)
		}
	}

	outcome := x.decide()
	if err := x.writeRecord(outcome); err != nil {
		problems = append(problems, err)
	}
	if len(problems) > 0 {
		degraded := degradeEvidence(outcome)
		if degraded != outcome {
			outcome = degraded
			x.recordFailure(failure{
				operation: "persist execution evidence",
				err:       errors.Join(problems...),
			})
			// The durable record must agree with the outcome the caller gets,
			// so a degraded outcome is written once more, best effort.
			if err := x.writeRecord(outcome); err != nil {
				x.note("rewrite execution record", err)
			}
		} else {
			x.note("persist execution evidence", errors.Join(problems...))
		}
	}

	return Result{Outcome: outcome, Evidence: x.evidence()}, x.resultError(outcome)
}

// decide applies the mandatory outcome precedence. It is a pure function of the
// state collected by Execute so the precedence is auditable in one place.
//
//  1. heartbeat lost       -> heartbeat-lost  (outranks everything)
//  2. parent cancelled     -> cancelled
//  3. execution deadline   -> timed-out
//  4. a known nonzero exit -> nonzero-exit    (the exit code is the signal)
//  5. any other failure    -> infrastructure-error, kind preserved
//  6. exit zero, no failure-> completed
//
// A valid wait result never outranks a lost lease or a cancelled parent: the
// evidence of a run whose orchestration failed is not a workload result.
func (x *execution) decide() Outcome {
	switch {
	case x.watch.loss() != nil:
		return OutcomeHeartbeatLost
	case x.parent.Err() != nil:
		return OutcomeCancelled
	case errors.Is(x.exec.Err(), context.DeadlineExceeded), errors.Is(x.primaryErr, context.DeadlineExceeded):
		return OutcomeTimedOut
	case x.hasResult && x.wait.ExitCode != 0:
		return OutcomeNonZeroExit
	case x.primaryErr != nil:
		return OutcomeInfrastructureError
	case x.hasResult:
		return OutcomeCompleted
	default:
		// Unreachable: every path either records a failure or a wait result.
		// Failing closed keeps a gap from ever reading as success.
		return OutcomeInfrastructureError
	}
}

// degradeEvidence reports the outcome after evidence loss. A known exit code is
// the primary signal and survives; only an outcome the caller could mistake for
// success degrades, because evidence loss is not a workload exit.
func degradeEvidence(outcome Outcome) Outcome {
	if outcome == OutcomeCompleted {
		return OutcomeInfrastructureError
	}
	return outcome
}

// resultError maps an outcome to the error callers must handle. An observed
// execution, including a nonzero exit, is not a Go error.
func (x *execution) resultError(outcome Outcome) error {
	switch outcome {
	case OutcomeCompleted, OutcomeNonZeroExit:
		return nil
	default:
		if x.primaryErr != nil {
			return x.primaryErr
		}
		return fmt.Errorf("execution outcome %q without a recorded cause", outcome)
	}
}
