package execution

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/dhjohan/skewsim/internal/oci"
	"github.com/dhjohan/skewsim/internal/run"
)

// detached returns a bounded context that survives cancellation of parent. It is
// used wherever a run must finish a step it has already committed to: sandbox
// preparation's ledger writes, container cleanup, and evidence collection. The
// bound is mandatory so an unresponsive daemon cannot hang the supervised run.
func detached(parent context.Context, limit time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(parent), limit)
}

// policyError classifies a rejected request. It is the single place this layer
// decides that the caller supplied an untenable request rather than the daemon
// failing.
func policyError(operation string, err error) error {
	return oci.NewError(oci.FailureSandboxPolicy, operation, err)
}

// validateReadinessPolicy enforces the non-negotiable sandbox capabilities
// before preparation is attempted, mirroring the rule internal/sandbox applies
// so an untenable policy is rejected without reaching the daemon.
// RequireHostLinux and RequireRootless are caller-supplied policy choices and
// are validated by the readiness check itself, not here.
func validateReadinessPolicy(policy oci.ReadinessPolicy) error {
	var missing []string
	if !policy.RequireLinux {
		missing = append(missing, "RequireLinux")
	}
	if !policy.RequireSeccomp {
		missing = append(missing, "RequireSeccomp")
	}
	if !policy.RequirePidsLimit {
		missing = append(missing, "RequirePidsLimit")
	}
	if !policy.RequireMemoryLimit {
		missing = append(missing, "RequireMemoryLimit")
	}
	if len(missing) > 0 {
		return errors.New("readiness policy must require " + strings.Join(missing, ", "))
	}
	return nil
}

// heartbeatFailureKind reports the stable classification for a lost run lease.
//
// A daemon-connectivity cause is FailureRuntimeUnavailable. Any other cause
// keeps an empty kind: internal/run's lease sentinels have no OCI analogue and
// this package must not invent a failure kind, so the sentinel-matching text in
// Evidence.FailureErr is the complete record.
func heartbeatFailureKind(loss error) oci.FailureKind {
	if kind, ok := oci.KindOf(loss); ok {
		return kind
	}
	cause := errors.Unwrap(loss)
	if cause == nil {
		return ""
	}
	// NewError normalizes a daemon-connectivity cause to FailureRuntimeUnavailable
	// regardless of the operation that observed it, so probing the cause through
	// the exported classifier asks exactly that question.
	probe := oci.NewError(oci.FailureContainerInspect, "classify heartbeat cause", cause)
	if kind, ok := oci.KindOf(probe); ok && kind == oci.FailureRuntimeUnavailable {
		return oci.FailureRuntimeUnavailable
	}
	return ""
}

// heartbeatWatch records the first persistent heartbeat failure. It is the only
// state shared between the supervision goroutine and Execute, so it is
// mutex-protected; joining the watcher before reading keeps the access
// race-free as well.
type heartbeatWatch struct {
	done chan struct{}
	mu   sync.Mutex
	lost error
}

func newHeartbeatWatch() *heartbeatWatch {
	return &heartbeatWatch{done: make(chan struct{})}
}

func (w *heartbeatWatch) observe(err error) {
	if err == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.lost == nil {
		w.lost = err
	}
}

func (w *heartbeatWatch) loss() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.lost
}

// watchHeartbeat supervises the run lease for the whole execution. It returns a
// channel that is closed when the watcher exits, so termination is joinable and
// deterministic rather than left to garbage collection.
//
// A delivered failure wraps run.ErrHeartbeatLost. Cancelling runCtx starves
// every dependency derived from it, including the in-flight wait, so the run
// does not continue while its lease silently goes stale.
func watchHeartbeat(heartbeat *run.Heartbeat, watch *heartbeatWatch, cancelRun context.CancelFunc) <-chan struct{} {
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		select {
		case failure, ok := <-heartbeat.Failures():
			if !ok {
				return
			}
			watch.observe(failure)
			cancelRun()
		case <-watch.done:
			// The supervised work finished first; a failure delivered after
			// this point is surfaced by Run.Close, which owns the terminal
			// lease state.
		}
	}()
	return finished
}

// stopHeartbeatWatch releases the watcher and waits for it to exit.
func stopHeartbeatWatch(watch *heartbeatWatch, finished <-chan struct{}) {
	close(watch.done)
	<-finished
}
