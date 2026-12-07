package run

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
	"unicode/utf8"

	"github.com/dhjohan/skewsim/internal/sanitize"
)

// ResourceLedgerFileName is the durable record of OCI resources owned by a run.
const ResourceLedgerFileName = "resources.json"

// ResourceLedgerSchemaVersion changes only with a compatibility decision.
const ResourceLedgerSchemaVersion = 1

// Resource labels are applied to every OCI resource. They allow safe orphan
// reconciliation without trusting mutable container state.
const (
	LabelRunID     = "skewsim.run_id"
	LabelOwnerID   = "skewsim.owner_id"
	LabelCreatedAt = "skewsim.created_at"
	LabelComponent = "skewsim.component"
	LabelVersion   = "skewsim.version"
)

var (
	// ErrResourceAlreadyExists prevents two resources with the same runtime
	// identity from being represented as distinct owners.
	ErrResourceAlreadyExists = errors.New("resource already exists in ledger")
	// ErrResourceNotFound means cleanup referenced a resource not recorded for
	// this run.
	ErrResourceNotFound = errors.New("resource not found in ledger")
	// ErrInvalidResourceTransition means cleanup tried to move a resource
	// backwards through its lifecycle.
	ErrInvalidResourceTransition = errors.New("invalid resource state transition")
)

// ResourceKind identifies the OCI object type.
type ResourceKind string

const (
	ResourceContainer ResourceKind = "container"
	ResourceNetwork   ResourceKind = "network"
	ResourceVolume    ResourceKind = "volume"
	ResourceImage     ResourceKind = "image"
)

func (k ResourceKind) valid() bool {
	switch k {
	case ResourceContainer, ResourceNetwork, ResourceVolume, ResourceImage:
		return true
	default:
		return false
	}
}

// ResourceState tracks whether the orchestrator has proven cleanup.
type ResourceState string

const (
	// ResourcePlanned is persisted before the runtime creation call. If the
	// process crashes after this write, reconciliation can still look for the
	// named resource.
	ResourcePlanned ResourceState = "planned"
	// ResourceCreated means the runtime returned a resource identity.
	ResourceCreated ResourceState = "created"
	// ResourceRemoving means cleanup is in progress.
	ResourceRemoving ResourceState = "removing"
	// ResourceRemoved means cleanup was verified.
	ResourceRemoved ResourceState = "removed"
	// ResourceCleanupFailed means cleanup was attempted but not completed.
	ResourceCleanupFailed ResourceState = "cleanup-failed"
)

// Resource is one OCI object owned by a run.
//
// Key is the stable orchestrator-selected identity and is never reassigned.
// RuntimeID is optional until the container runtime returns one; it is advisory
// and must not be used for ledger transitions because a crash between create and
// mark would leave the planned key unlinked from the runtime object.
type Resource struct {
	Kind         ResourceKind  `json:"kind"`
	Key          string        `json:"key"`
	RuntimeID    string        `json:"runtimeId,omitempty"`
	Name         string        `json:"name,omitempty"`
	Component    string        `json:"component,omitempty"`
	State        ResourceState `json:"state"`
	CreatedAt    time.Time     `json:"createdAt"`
	UpdatedAt    time.Time     `json:"updatedAt"`
	RemovedAt    *time.Time    `json:"removedAt,omitempty"`
	CleanupError string        `json:"cleanupError,omitempty"`
}

// ResourceLedger is the persisted resource ownership record.
type ResourceLedger struct {
	SchemaVersion int        `json:"schemaVersion"`
	RunID         string     `json:"runId"`
	OwnerID       string     `json:"ownerId"`
	CreatedAt     time.Time  `json:"createdAt"`
	UpdatedAt     time.Time  `json:"updatedAt"`
	Resources     []Resource `json:"resources"`
}

// ResourceLabels returns the immutable labels later phases must attach to
// containers, networks, volumes, and temporary images.
func (r *Run) ResourceLabels(component, toolVersion string) map[string]string {
	return map[string]string{
		LabelRunID:     r.ID,
		LabelOwnerID:   r.OwnerID,
		LabelCreatedAt: fmt.Sprintf("%d", r.CreatedAt.Unix()),
		LabelComponent: sanitize.String(component, 128),
		LabelVersion:   sanitize.String(toolVersion, 64),
	}
}

func (r *Run) initializeLedger(ctx context.Context, now time.Time) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	ledger := ResourceLedger{
		SchemaVersion: ResourceLedgerSchemaVersion,
		RunID:         r.ID,
		OwnerID:       r.OwnerID,
		CreatedAt:     now,
		UpdatedAt:     now,
		Resources:     []Resource{},
	}
	return r.writeLedger(&ledger)
}

// ResourceLedger returns a deep-enough copy for inspection by tests, the report
// layer, and the future cleanup/reaper implementation.
func (r *Run) ResourceLedger(ctx context.Context) (ResourceLedger, error) {
	if err := ctx.Err(); err != nil {
		return ResourceLedger{}, err
	}

	r.ledgerMu.Lock()
	defer r.ledgerMu.Unlock()
	ledger, err := r.readLedger()
	if err != nil {
		return ResourceLedger{}, err
	}
	return cloneLedger(ledger), nil
}

// AddResource records intent before the OCI create call. This ordering is
// deliberate: a crash after the write leaves a named resource that cleanup can
// reconcile instead of an unowned container, network, or volume.
func (r *Run) AddResource(ctx context.Context, resource Resource) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := validateResourceInput(resource); err != nil {
		return err
	}

	r.ledgerMu.Lock()
	defer r.ledgerMu.Unlock()

	ledger, err := r.readLedger()
	if err != nil {
		return err
	}
	for _, existing := range ledger.Resources {
		if existing.Kind == resource.Kind && existing.Key == resource.Key {
			return fmt.Errorf("%w: %s %s", ErrResourceAlreadyExists, resource.Kind, resource.Key)
		}
		if existing.Name != "" && resource.Name != "" && existing.Name == resource.Name && existing.Kind == resource.Kind {
			return fmt.Errorf("%w: %s %s", ErrResourceAlreadyExists, resource.Kind, resource.Name)
		}
	}

	now := time.Now().UTC()
	resource.State = ResourcePlanned
	resource.CreatedAt = now
	resource.UpdatedAt = now
	resource.RemovedAt = nil
	resource.CleanupError = ""
	resource.RuntimeID = sanitize.String(resource.RuntimeID, 256)
	resource.Name = sanitize.String(resource.Name, 256)
	resource.Component = sanitize.String(resource.Component, 128)
	ledger.Resources = append(ledger.Resources, resource)
	ledger.UpdatedAt = now
	return r.writeLedger(&ledger)
}

// MarkResourceCreated records successful runtime creation and links the optional
// runtime identity to the stable ledger key.
func (r *Run) MarkResourceCreated(ctx context.Context, kind ResourceKind, key, runtimeID string) error {
	return r.updateResource(ctx, kind, key, func(resource *Resource, now time.Time) error {
		switch resource.State {
		case ResourcePlanned:
			resource.State = ResourceCreated
		case ResourceCreated:
			// Idempotent retry.
		default:
			return fmt.Errorf("%w: %s %s cannot become created from %s", ErrInvalidResourceTransition, kind, key, resource.State)
		}

		if runtimeID != "" {
			if resource.RuntimeID != "" && resource.RuntimeID != runtimeID {
				return fmt.Errorf("%w: %s %s runtime ID changed from %s to %s", ErrInvalidResourceTransition, kind, key, resource.RuntimeID, runtimeID)
			}
			resource.RuntimeID = sanitize.String(runtimeID, 256)
		}
		resource.UpdatedAt = now
		return nil
	})
}

// MarkResourceRemovalStarted records that cleanup has begun by stable key.
func (r *Run) MarkResourceRemovalStarted(ctx context.Context, kind ResourceKind, key string) error {
	return r.updateResource(ctx, kind, key, func(resource *Resource, now time.Time) error {
		switch resource.State {
		case ResourceRemoved:
			return nil
		case ResourcePlanned, ResourceCreated, ResourceCleanupFailed, ResourceRemoving:
			resource.State = ResourceRemoving
			resource.UpdatedAt = now
			return nil
		default:
			return fmt.Errorf("%w: %s %s cannot start removal from %s", ErrInvalidResourceTransition, kind, key, resource.State)
		}
	})
}

// MarkResourceRemoved records verified cleanup. It is idempotent.
func (r *Run) MarkResourceRemoved(ctx context.Context, kind ResourceKind, key string) error {
	return r.updateResource(ctx, kind, key, func(resource *Resource, now time.Time) error {
		if resource.State == ResourceRemoved {
			return nil
		}
		resource.State = ResourceRemoved
		resource.UpdatedAt = now
		resource.RemovedAt = &now
		resource.CleanupError = ""
		return nil
	})
}

// MarkResourceCleanupFailed preserves a bounded failure reason for later
// reconciliation. It is not treated as successful cleanup.
func (r *Run) MarkResourceCleanupFailed(ctx context.Context, kind ResourceKind, key, cleanupErr string) error {
	return r.updateResource(ctx, kind, key, func(resource *Resource, now time.Time) error {
		if resource.State == ResourceRemoved {
			return fmt.Errorf("%w: %s %s already removed", ErrInvalidResourceTransition, kind, key)
		}
		resource.State = ResourceCleanupFailed
		resource.UpdatedAt = now
		resource.CleanupError = sanitize.DefaultString(cleanupErr)
		return nil
	})
}

// OutstandingResources returns every resource whose cleanup has not been
// verified, including planned resources that may or may not exist.
func (r *Run) OutstandingResources(ctx context.Context) ([]Resource, error) {
	ledger, err := r.ResourceLedger(ctx)
	if err != nil {
		return nil, err
	}
	outstanding := make([]Resource, 0, len(ledger.Resources))
	for _, resource := range ledger.Resources {
		if resource.State != ResourceRemoved {
			outstanding = append(outstanding, resource)
		}
	}
	return outstanding, nil
}

func (r *Run) updateResource(
	ctx context.Context,
	kind ResourceKind,
	key string,
	update func(*Resource, time.Time) error,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !kind.valid() {
		return fmt.Errorf("invalid resource kind %q", kind)
	}
	if err := validateIdentifier(key); err != nil {
		return fmt.Errorf("resource key: %w", err)
	}

	r.ledgerMu.Lock()
	defer r.ledgerMu.Unlock()

	ledger, err := r.readLedger()
	if err != nil {
		return err
	}
	index := -1
	for i := range ledger.Resources {
		if ledger.Resources[i].Kind == kind && ledger.Resources[i].Key == key {
			index = i
			break
		}
	}
	if index < 0 {
		return fmt.Errorf("%w: %s %s", ErrResourceNotFound, kind, key)
	}

	now := time.Now().UTC()
	if err := update(&ledger.Resources[index], now); err != nil {
		return err
	}
	ledger.UpdatedAt = now
	return r.writeLedger(&ledger)
}

func (r *Run) ledgerPath() string {
	return filepath.Join(r.stateDir, ResourceLedgerFileName)
}

func (r *Run) readLedger() (ResourceLedger, error) {
	var ledger ResourceLedger
	data, err := os.ReadFile(r.ledgerPath())
	if err != nil {
		return ledger, fmt.Errorf("read resource ledger: %w", err)
	}
	if err := json.Unmarshal(data, &ledger); err != nil {
		return ledger, fmt.Errorf("decode resource ledger: %w", err)
	}
	if ledger.SchemaVersion != ResourceLedgerSchemaVersion {
		return ledger, fmt.Errorf("unsupported resource ledger schema %d", ledger.SchemaVersion)
	}
	if ledger.RunID != r.ID {
		return ledger, fmt.Errorf("resource ledger belongs to run %q, expected %q", ledger.RunID, r.ID)
	}
	if ledger.OwnerID != r.OwnerID {
		return ledger, fmt.Errorf("resource ledger owned by %q, expected %q", ledger.OwnerID, r.OwnerID)
	}
	if ledger.Resources == nil {
		ledger.Resources = []Resource{}
	}
	return ledger, nil
}

func (r *Run) writeLedger(ledger *ResourceLedger) error {
	if ledger == nil {
		return errors.New("resource ledger is nil")
	}
	return writeJSON(r.ledgerPath(), ledger)
}

func cloneLedger(ledger ResourceLedger) ResourceLedger {
	clone := ledger
	clone.Resources = make([]Resource, len(ledger.Resources))
	for i, resource := range ledger.Resources {
		clone.Resources[i] = resource
		if resource.RemovedAt != nil {
			removedAt := *resource.RemovedAt
			clone.Resources[i].RemovedAt = &removedAt
		}
	}
	return clone
}

func validateResourceInput(resource Resource) error {
	if !resource.Kind.valid() {
		return fmt.Errorf("invalid resource kind %q", resource.Kind)
	}
	if err := validateIdentifier(resource.Key); err != nil {
		return fmt.Errorf("resource key: %w", err)
	}
	if resource.RuntimeID != "" {
		if err := validateIdentifier(resource.RuntimeID); err != nil {
			return fmt.Errorf("resource runtime ID: %w", err)
		}
		if !utf8.ValidString(resource.Key) {
			return errors.New("resource key must be valid UTF-8")
		}
		if !utf8.ValidString(resource.RuntimeID) {
			return errors.New("resource runtime ID must be valid UTF-8")
		}
	} else if !utf8.ValidString(resource.Key) {
		return errors.New("resource key must be valid UTF-8")
	}
	return nil
}

func validateIdentifier(value string) error {
	if value == "" {
		return errors.New("must not be empty")
	}
	if utf8.RuneCountInString(value) > 512 {
		return errors.New("must not exceed 512 characters")
	}
	for _, r := range value {
		if r < 0x20 || r == 0x7f {
			return errors.New("must not contain control characters")
		}
	}
	return nil
}
