package run

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"time"
)

// Close reconciles all outstanding resources, stops heartbeat, removes transient
// work, and persists a terminal lease even when the caller context was
// cancelled. terminal must be one of LeaseCompleted, LeaseFailed, or
// LeaseCancelled.
func (r *Run) Close(ctx context.Context, terminal LeaseState) error {
	if !terminal.Valid() || !terminal.Terminal() {
		return fmt.Errorf("close requires terminal lease state %q", terminal)
	}

	closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()

	r.mu.Lock()
	cleanup := r.cleanupHook
	r.mu.Unlock()

	var errs []error

	lease, err := r.Lease(closeCtx)
	switch {
	case err != nil:
		errs = append(errs, fmt.Errorf("read run lease during close: %w", err))
	case lease.State.Terminal():
		// Keep the first terminal state; a close worker may still need to
		// reconcile resources that were discovered after it was written.
	default:
		if err := r.SetLeaseState(closeCtx, LeaseCompleting); err != nil {
			errs = append(errs, fmt.Errorf("mark run completing: %w", err))
		}
	}

	if cleanup != nil {
		if err := r.reconcileResources(closeCtx, cleanup); err != nil {
			errs = append(errs, err)
		}
	}

	if err := r.stopHeartbeat(); err != nil {
		errs = append(errs, err)
	}

	if err := r.Cleanup(); err != nil {
		errs = append(errs, fmt.Errorf("remove run work directory: %w", err))
	}

	// Cleanup or heartbeat failures must never be masked by a completed lease.
	if len(errs) > 0 {
		terminal = LeaseFailed
	}
	if err := r.SetLeaseState(closeCtx, terminal); err != nil {
		errs = append(errs, fmt.Errorf("mark run lease terminal: %w", err))
	}

	return errors.Join(errs...)
}

func (r *Run) reconcileResources(ctx context.Context, cleanup ResourceCleanupFunc) error {
	resources, err := r.OutstandingResources(ctx)
	if err != nil {
		return fmt.Errorf("read outstanding resources: %w", err)
	}

	var errs []error
	for _, resource := range cleanupOrder(resources) {
		kind := resource.Kind
		if err := r.MarkResourceRemovalStarted(ctx, kind, resource.Key); err != nil {
			errs = append(errs, fmt.Errorf("record cleanup start %s %s: %w", resource.Kind, resource.Key, err))
			continue
		}
		if err := cleanup(ctx, resource); err != nil {
			errs = append(errs, fmt.Errorf("remove %s %s: %w", resource.Kind, resource.Key, err))
			if markErr := r.MarkResourceCleanupFailed(ctx, kind, resource.Key, err.Error()); markErr != nil {
				errs = append(errs, fmt.Errorf("record cleanup failure %s %s: %w", resource.Kind, resource.Key, markErr))
			}
			continue
		}
		if err := r.MarkResourceRemoved(ctx, kind, resource.Key); err != nil {
			errs = append(errs, fmt.Errorf("record cleanup verification %s %s: %w", resource.Kind, resource.Key, err))
		}
	}
	return errors.Join(errs...)
}

// cleanupOrder returns resources in dependency order. Runtime-owned objects
// are dependencies, not peers: a container must be removed before its network,
// and a network before any volume that only it exposed to that container.
// Within a dependency class, the newest ledger entry is reconciled first so a
// layered or retried dependency releases the most recently acquired object.
func cleanupOrder(resources []Resource) []Resource {
	ordered := slices.Clone(resources)
	slices.Reverse(ordered)
	slices.SortStableFunc(ordered, func(a, b Resource) int {
		return cmp.Compare(cleanupKindPriority(a.Kind), cleanupKindPriority(b.Kind))
	})
	return ordered
}

func cleanupKindPriority(kind ResourceKind) int {
	switch kind {
	case ResourceContainer:
		return 0
	case ResourceNetwork:
		return 1
	case ResourceVolume:
		return 2
	case ResourceImage:
		return 3
	default:
		return 4
	}
}

func (r *Run) stopHeartbeat() error {
	r.heartbeatMu.Lock()
	heartbeat := r.heartbeat
	r.heartbeat = nil
	r.heartbeatMu.Unlock()

	if heartbeat == nil {
		return nil
	}
	if err := heartbeat.Stop(); err != nil {
		return fmt.Errorf("stop run heartbeat: %w", err)
	}
	return nil
}

func (r *Run) unregisterHeartbeat(heartbeat *Heartbeat) {
	r.heartbeatMu.Lock()
	defer r.heartbeatMu.Unlock()
	if r.heartbeat == heartbeat {
		r.heartbeat = nil
	}
}
