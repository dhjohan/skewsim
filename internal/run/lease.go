package run

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// LeaseFileName stores the run's ownership and heartbeat state.
const LeaseFileName = "lease.json"

// LeaseSchemaVersion changes only with a compatibility decision.
const LeaseSchemaVersion = 1

// DefaultHeartbeatInterval is short enough for crash detection without making
// filesystem writes a meaningful part of run latency.
const DefaultHeartbeatInterval = 5 * time.Second

// ErrLeaseTerminal means a heartbeat was requested after the run reached a
// terminal lease state.
var ErrLeaseTerminal = errors.New("run lease is terminal")

// LeaseState is the durable liveness state used by the future reaper.
type LeaseState string

const (
	LeaseActive     LeaseState = "active"
	LeaseCompleting LeaseState = "completing"
	LeaseCompleted  LeaseState = "completed"
	LeaseFailed     LeaseState = "failed"
	LeaseCancelled  LeaseState = "cancelled"
)

func (s LeaseState) Valid() bool {
	switch s {
	case LeaseActive, LeaseCompleting, LeaseCompleted, LeaseFailed, LeaseCancelled:
		return true
	default:
		return false
	}
}

// Terminal reports whether cleanup/reconciliation may act on this run without
// a live-heartbeat grace period.
func (s LeaseState) Terminal() bool {
	return s == LeaseCompleted || s == LeaseFailed || s == LeaseCancelled
}

// Lease is the persisted ownership and liveness record for one run.
type Lease struct {
	SchemaVersion int        `json:"schemaVersion"`
	RunID         string     `json:"runId"`
	OwnerID       string     `json:"ownerId"`
	State         LeaseState `json:"state"`
	Hostname      string     `json:"hostname"`
	PID           int        `json:"pid"`
	StartedAt     time.Time  `json:"startedAt"`
	HeartbeatAt   time.Time  `json:"heartbeatAt"`
	UpdatedAt     time.Time  `json:"updatedAt"`
	EndedAt       *time.Time `json:"endedAt,omitempty"`
}

func (r *Run) initializeLease(ctx context.Context, now time.Time) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	lease := Lease{
		SchemaVersion: LeaseSchemaVersion,
		RunID:         r.ID,
		OwnerID:       r.OwnerID,
		State:         LeaseActive,
		Hostname:      r.Hostname,
		PID:           r.PID,
		StartedAt:     now,
		HeartbeatAt:   now,
		UpdatedAt:     now,
	}
	return r.writeLease(&lease)
}

// Lease returns the current durable lease state.
func (r *Run) Lease(ctx context.Context) (Lease, error) {
	if err := ctx.Err(); err != nil {
		return Lease{}, err
	}
	r.leaseMu.Lock()
	defer r.leaseMu.Unlock()
	return r.readLease()
}

// SetLeaseState writes a validated lease transition. Repeated writes of the
// same state are idempotent; terminal states cannot be reopened.
func (r *Run) SetLeaseState(ctx context.Context, next LeaseState) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !next.Valid() {
		return fmt.Errorf("invalid lease state %q", next)
	}

	r.leaseMu.Lock()
	defer r.leaseMu.Unlock()

	lease, err := r.readLease()
	if err != nil {
		return err
	}
	if lease.State == next {
		return nil
	}
	if !validLeaseTransition(lease.State, next) {
		return fmt.Errorf("invalid lease transition %s -> %s", lease.State, next)
	}

	now := time.Now().UTC()
	lease.State = next
	lease.HeartbeatAt = now
	lease.UpdatedAt = now
	if next.Terminal() {
		lease.EndedAt = &now
	}
	return r.writeLease(&lease)
}

// Heartbeat refreshes the liveness timestamp. Heartbeats are ignored after the
// lease reaches a terminal state.
func (r *Run) Heartbeat(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	r.leaseMu.Lock()
	defer r.leaseMu.Unlock()

	lease, err := r.readLease()
	if err != nil {
		return err
	}
	if lease.State.Terminal() {
		return nil
	}

	now := time.Now().UTC()
	lease.HeartbeatAt = now
	lease.UpdatedAt = now
	return r.writeLease(&lease)
}

// Heartbeat runs an independent ticker until Stop is called or the supplied
// context is cancelled. The heartbeat goroutine never owns cleanup or terminal
// lease transitions; those remain with the main run lifecycle.
type Heartbeat struct {
	cancel context.CancelFunc
	done   chan struct{}
	once   sync.Once
	err    error
}

// StartHeartbeat writes an immediate heartbeat, then refreshes it at interval.
func (r *Run) StartHeartbeat(ctx context.Context, interval time.Duration) (*Heartbeat, error) {
	if interval <= 0 {
		return nil, fmt.Errorf("heartbeat interval must be positive")
	}
	lease, err := r.Lease(ctx)
	if err != nil {
		return nil, err
	}
	if lease.State.Terminal() {
		return nil, ErrLeaseTerminal
	}
	if err := r.Heartbeat(ctx); err != nil {
		return nil, err
	}

	child, cancel := context.WithCancel(ctx)
	heartbeat := &Heartbeat{
		cancel: cancel,
		done:   make(chan struct{}),
	}
	go heartbeat.run(child, r, interval)
	return heartbeat, nil
}

// Stop is idempotent and waits for the heartbeat goroutine to exit.
func (h *Heartbeat) Stop() error {
	if h == nil {
		return nil
	}
	h.once.Do(func() {
		h.cancel()
		<-h.done
	})
	return h.err
}

func (h *Heartbeat) run(ctx context.Context, activeRun *Run, interval time.Duration) {
	defer close(h.done)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if err := activeRun.Heartbeat(ctx); err != nil {
				if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
					return
				}
				h.err = fmt.Errorf("write run heartbeat: %w", err)
				return
			}
		}
	}
}

func validLeaseTransition(from, to LeaseState) bool {
	if from == to {
		return true
	}
	if !from.Valid() || !to.Valid() {
		return false
	}
	if from.Terminal() {
		return false
	}
	switch to {
	case LeaseCompleting, LeaseCompleted, LeaseFailed, LeaseCancelled:
		return true
	default:
		return false
	}
}

func (r *Run) leasePath() string {
	return filepath.Join(r.StateDir, LeaseFileName)
}

func (r *Run) readLease() (Lease, error) {
	var lease Lease
	data, err := os.ReadFile(r.leasePath())
	if err != nil {
		return lease, fmt.Errorf("read run lease: %w", err)
	}
	if err := json.Unmarshal(data, &lease); err != nil {
		return lease, fmt.Errorf("decode run lease: %w", err)
	}
	if lease.SchemaVersion != LeaseSchemaVersion {
		return lease, fmt.Errorf("unsupported lease schema %d", lease.SchemaVersion)
	}
	if lease.RunID != r.ID {
		return lease, fmt.Errorf("lease belongs to run %q, expected %q", lease.RunID, r.ID)
	}
	return lease, nil
}

func (r *Run) writeLease(lease *Lease) error {
	if lease == nil {
		return errors.New("run lease is nil")
	}
	return writeJSON(r.leasePath(), lease)
}
