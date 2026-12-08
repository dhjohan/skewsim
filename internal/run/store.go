// Package run manages durable run records and isolated work directories.
package run

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// Status values are persisted before the equivalent report is emitted.
const (
	StateCreated           = "CREATED"
	StateConfigValidated   = "CONFIG_VALIDATED"
	StateSnapshotting      = "SNAPSHOTTING"
	StateSnapshotReady     = "SNAPSHOT_READY"
	StateGating            = "GATING"
	StateSandboxPreparing  = "SANDBOX_PREPARING"
	StateSandboxReady      = "SANDBOX_READY"
	StateBuildingBase      = "BUILDING_BASE"
	StateBuildingTarget    = "BUILDING_TARGET"
	StateSandboxInfraReady = "SANDBOX_INFRA_READY"
	StateReported          = "REPORTED"
	StateFailed            = "FAILED"
	StateCancelled         = "CANCELLED"
)

// ValidState reports whether status belongs to the documented run state
// machine. Unknown states are rejected rather than silently persisted.
func ValidState(status string) bool {
	switch status {
	case StateCreated,
		StateConfigValidated,
		StateSnapshotting,
		StateSnapshotReady,
		StateGating,
		StateSandboxPreparing,
		StateSandboxReady,
		StateBuildingBase,
		StateBuildingTarget,
		StateSandboxInfraReady,
		StateReported,
		StateFailed,
		StateCancelled:
		return true
	default:
		return false
	}
}

// Store owns the run-scoped state and work location.
type Store struct {
	stateRoot        string
	workRoot         string
	ownsWork         bool
	workRootIsParent bool
}

// StoreOptions lets callers override locations. Empty values select defaults.
type StoreOptions struct {
	StateDir string
	WorkDir  string
}

// NewStore resolves the state and work roots.
func NewStore(opts StoreOptions) (*Store, error) {
	stateRoot, err := resolveStateRoot(opts.StateDir)
	if err != nil {
		return nil, err
	}

	workRoot := strings.TrimSpace(opts.WorkDir)
	ownsWork := false
	parent := false
	if workRoot == "" {
		base, err := os.MkdirTemp("", "skewsim-work-")
		if err != nil {
			return nil, fmt.Errorf("create work base: %w", err)
		}
		workRoot = base
		ownsWork = true
		parent = true
	}

	if err := os.MkdirAll(stateRoot, 0o700); err != nil {
		return nil, fmt.Errorf("create state root: %w", err)
	}
	if err := os.MkdirAll(workRoot, 0o700); err != nil {
		return nil, fmt.Errorf("create work root: %w", err)
	}

	return &Store{
		stateRoot:        stateRoot,
		workRoot:         filepath.Clean(workRoot),
		ownsWork:         ownsWork,
		workRootIsParent: parent,
	}, nil
}

// StateRoot returns the resolved run-record root.
func (s *Store) StateRoot() string { return s.stateRoot }

// Create allocates a new run ID and directories.
func (s *Store) Create(ctx context.Context) (*Run, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	runID, err := newRunID()
	if err != nil {
		return nil, err
	}
	ownerID, err := newOwnerID()
	if err != nil {
		return nil, err
	}
	hostname, err := os.Hostname()
	if err != nil {
		hostname = "unknown"
	}
	now := time.Now().UTC()

	stateDir := filepath.Join(s.stateRoot, runID)
	workDir := filepath.Join(s.workRoot, runID)
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return nil, fmt.Errorf("create run state directory: %w", err)
	}
	if err := os.MkdirAll(workDir, 0o700); err != nil {
		_ = os.RemoveAll(stateDir)
		return nil, fmt.Errorf("create run work directory: %w", err)
	}

	run := &Run{
		store:     s,
		ID:        runID,
		OwnerID:   ownerID,
		stateDir:  stateDir,
		workDir:   workDir,
		Hostname:  hostname,
		PID:       os.Getpid(),
		CreatedAt: now,
	}

	cleanupFailedCreate := func() {
		_ = run.Cleanup()
		_ = os.RemoveAll(stateDir)
	}

	record := persisted{
		SchemaVersion: 2,
		RunID:         runID,
		OwnerID:       ownerID,
		Hostname:      hostname,
		PID:           run.PID,
		Status:        StateCreated,
		Phases:        []phaseRecord{},
		StartedAt:     now,
	}
	if err := writeJSON(filepath.Join(stateDir, "run.json"), record); err != nil {
		cleanupFailedCreate()
		return nil, err
	}
	if err := run.initializeLease(ctx, now); err != nil {
		cleanupFailedCreate()
		return nil, err
	}
	if err := run.initializeLedger(ctx, now); err != nil {
		cleanupFailedCreate()
		return nil, err
	}
	if err := run.Transition(ctx, StateCreated); err != nil {
		cleanupFailedCreate()
		return nil, err
	}
	return run, nil
}

// Open reconstructs an existing run from durable state. It is used by
// reconciliation workers after an orchestrator crash; it must never create a new
// run ID.
func (s *Store) Open(ctx context.Context, runID string) (*Run, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := validateStateFileName(runID); err != nil {
		return nil, fmt.Errorf("run ID: %w", err)
	}

	record, err := readPersisted(filepath.Join(s.stateRoot, runID, "run.json"))
	if err != nil {
		return nil, err
	}
	stateDir := filepath.Join(s.stateRoot, runID)
	workDir := filepath.Join(s.workRoot, runID)
	if err := os.MkdirAll(workDir, 0o700); err != nil {
		return nil, fmt.Errorf("recreate run work directory: %w", err)
	}

	run := &Run{
		store:     s,
		ID:        runID,
		OwnerID:   record.OwnerID,
		stateDir:  stateDir,
		workDir:   workDir,
		Hostname:  record.Hostname,
		PID:       record.PID,
		CreatedAt: record.StartedAt,
	}
	if _, err := run.Lease(ctx); err != nil {
		return nil, fmt.Errorf("run %s has no usable lease: %w", runID, err)
	}
	if _, err := run.ResourceLedger(ctx); err != nil {
		return nil, fmt.Errorf("run %s has no usable resource ledger: %w", runID, err)
	}
	return run, nil
}

// Run is the durable record for one skewsim invocation. Mutable filesystem
// locations are private; exported accessors provide read-only paths so callers
// cannot redirect cleanup or persisted files outside the run directory.
//
// Lock order: heartbeatMu before leaseMu. StartHeartbeat holds heartbeatMu
// across its lease validation and initial write, so any code path that needs
// both must acquire heartbeatMu first. No path acquires leaseMu (or ledgerMu)
// and then heartbeatMu, so lock inversion is impossible.
type Run struct {
	store       *Store
	mu          sync.Mutex
	ledgerMu    sync.Mutex
	leaseMu     sync.Mutex
	heartbeatMu sync.Mutex
	ID          string
	OwnerID     string
	Hostname    string
	PID         int
	CreatedAt   time.Time
	stateDir    string
	workDir     string
	heartbeat   *Heartbeat
	cleanupHook ResourceCleanupFunc
}

// ResourceCleanupFunc removes one outstanding OCI resource. It is supplied by
// the trusted runtime orchestrator; this package deliberately does not import a
// container runtime.
type ResourceCleanupFunc func(ctx context.Context, resource Resource) error

func (r *Run) String() string { return r.ID }

// StateDir returns the private run-state directory.
func (r *Run) StateDir() string { return r.stateDir }

// WorkDir returns the private run work directory.
func (r *Run) WorkDir() string { return r.workDir }

// SetResourceCleanup registers a callback used by Close to reconcile the
// durable resource ledger. It should remove containers, networks, volumes, and
// images through the trusted runtime adapter.
func (r *Run) SetResourceCleanup(cleanup ResourceCleanupFunc) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.cleanupHook = cleanup
}

// WriteJSON atomically writes a JSON document inside the run state directory.
func (r *Run) WriteJSON(name string, value any) error {
	if err := validateStateFileName(name); err != nil {
		return fmt.Errorf("run state file name: %w", err)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return writeJSON(filepath.Join(r.stateDir, name), value)
}

// MaxArtifactBytes bounds one artifact. Run evidence (diffs, logs, reports) is
// small relative to the state volume, so this only rejects a runaway producer
// that would otherwise exhaust the disk holding the durable run records.
const MaxArtifactBytes = 16 << 20

// RunRecordFileName is the authoritative run record. It is written only by the
// run state machine; WriteArtifact refuses this name so evidence can never
// clobber the audit record.
const RunRecordFileName = "run.json"

// ArtifactNameRunes bounds an artifact file name, matching the identifier limit
// used elsewhere in this package.
const ArtifactNameRunes = 512

// WriteArtifact stores one run artifact inside the private state directory.
//
// The name must be a simple base file name: separators, traversal, absolute
// paths, and control characters are rejected so the artifact can never escape
// the run's StateDir. The requested mode is narrowed to owner-only permissions,
// so an artifact is never group- or world-readable even if a caller asks for
// it. The write is atomic (temp file plus rename inside StateDir), matching
// writeJSON, so a crash cannot leave a half-written artifact behind.
func (r *Run) WriteArtifact(name string, data []byte, mode fs.FileMode) error {
	if err := validateArtifactName(name); err != nil {
		return fmt.Errorf("artifact name: %w", err)
	}
	if len(data) > MaxArtifactBytes {
		return fmt.Errorf("artifact %q is %d bytes, exceeds %d byte limit", name, len(data), MaxArtifactBytes)
	}
	path, err := r.artifactPath(name)
	if err != nil {
		return err
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	return atomicWrite(path, data, normalizeArtifactMode(mode))
}

// artifactPath resolves an artifact name inside StateDir and refuses any result
// that is not a direct child of it.
func (r *Run) artifactPath(name string) (string, error) {
	target := filepath.Join(r.stateDir, name)
	if filepath.Dir(target) != filepath.Clean(r.stateDir) {
		return "", fmt.Errorf("artifact %q escapes the run state directory", name)
	}
	return target, nil
}

// validateArtifactName accepts only a simple base file name. Authoritative run
// records (run.json, lease.json, resources.json) are owned by the run state
// machine and are rejected here so an artifact can never overwrite the durable
// audit record.
func validateArtifactName(name string) error {
	if utf8.RuneCountInString(name) > ArtifactNameRunes {
		return fmt.Errorf("must not exceed %d characters", ArtifactNameRunes)
	}
	if !utf8.ValidString(name) {
		return errors.New("must be valid UTF-8")
	}
	if filepath.IsAbs(name) {
		return errors.New("must not be an absolute path")
	}
	switch name {
	case RunRecordFileName, LeaseFileName, ResourceLedgerFileName:
		return fmt.Errorf("%s is the authoritative run record and must not be written as an artifact", name)
	}
	return validateStateFileName(name)
}

// normalizeArtifactMode keeps only owner permission bits and substitutes a
// sane default when none were requested. Group and other bits are always
// dropped: artifacts may contain repository content and must stay private to
// the run owner.
func normalizeArtifactMode(mode fs.FileMode) fs.FileMode {
	owner := mode.Perm() & 0o700
	if owner == 0 {
		owner = 0o600
	}
	return owner
}

// Transition updates persisted status and appends a phase completion event.
func (r *Run) Transition(ctx context.Context, status string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !ValidState(status) {
		return fmt.Errorf("unknown run status %q", status)
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	record, err := readPersisted(filepath.Join(r.stateDir, "run.json"))
	if err != nil {
		return err
	}
	if !validStateTransition(record.Status, status) {
		return fmt.Errorf("invalid run status transition %s -> %s", record.Status, status)
	}
	now := time.Now().UTC()
	record.Status = status
	record.Phases = append(record.Phases, phaseRecord{Status: status, At: now})

	if err := writeJSON(filepath.Join(r.stateDir, "run.json"), record); err != nil {
		return err
	}

	// run.json is the single authoritative state record. Its phases array is
	// the durable audit history; a second events file would create a crash-
	// recoverable dual-source consistency problem for no additional state.
	return nil
}

// WorkPath returns a path inside the isolated run work directory. It rejects
// absolute paths, parent traversal, and invalid path elements.
func (r *Run) WorkPath(parts ...string) (string, error) {
	if r.workDir == "" {
		return "", errors.New("run work directory is empty")
	}
	for i, part := range parts {
		if err := validateStateFileName(part); err != nil {
			return "", fmt.Errorf("work path element %d: %w", i, err)
		}
	}
	candidate := filepath.Join(parts...)
	if candidate == "" {
		candidate = "."
	}
	resolved, err := filepath.Rel(r.workDir, filepath.Join(r.workDir, candidate))
	if err != nil {
		return "", fmt.Errorf("resolve work path: %w", err)
	}
	if resolved == ".." || strings.HasPrefix(resolved, ".."+string(filepath.Separator)) {
		return "", errors.New("path escapes run work directory")
	}
	return filepath.Join(append([]string{r.workDir}, candidate)...), nil
}

// Path returns a path inside the isolated run work directory. Invalid input
// yields an empty string; use WorkPath when the caller can handle the error.
func (r *Run) Path(parts ...string) string {
	path, err := r.WorkPath(parts...)
	if err != nil {
		return ""
	}
	return path
}

// Cleanup removes transient work files. It is idempotent and safe to call on
// success, failure, cancellation, or panic recovery. Close should be preferred
// by orchestrators because it also stops heartbeat and reconciles resources.
func (r *Run) Cleanup() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.workDir == "" {
		return nil
	}
	if err := os.RemoveAll(r.workDir); err != nil {
		return fmt.Errorf("remove run work directory: %w", err)
	}
	return nil
}

// Shutdown removes per-run work spaces and, when the store owns its work root,
// the now-empty parent.
func (s *Store) Shutdown() error {
	if s.workRootIsParent || s.ownsWork {
		if _, err := os.Stat(s.workRoot); err == nil {
			entries, readErr := os.ReadDir(s.workRoot)
			if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
				return fmt.Errorf("read work root: %w", readErr)
			}
			if len(entries) == 0 {
				if err := os.Remove(s.workRoot); err != nil && !errors.Is(err, os.ErrNotExist) {
					return fmt.Errorf("remove work root: %w", err)
				}
			}
		}
	}
	return nil
}

type persisted struct {
	SchemaVersion int           `json:"schemaVersion"`
	RunID         string        `json:"runId"`
	OwnerID       string        `json:"ownerId"`
	Hostname      string        `json:"hostname"`
	PID           int           `json:"pid"`
	Status        string        `json:"status"`
	StartedAt     time.Time     `json:"startedAt"`
	Phases        []phaseRecord `json:"phases"`
}

type phaseRecord struct {
	Status string    `json:"status"`
	At     time.Time `json:"at"`
}

func readPersisted(path string) (persisted, error) {
	var record persisted
	data, err := os.ReadFile(path)
	if err != nil {
		return record, fmt.Errorf("read run record: %w", err)
	}
	if err := json.Unmarshal(data, &record); err != nil {
		return record, fmt.Errorf("decode run record: %w", err)
	}
	if record.SchemaVersion != 2 {
		return record, fmt.Errorf("unsupported run record schema %d", record.SchemaVersion)
	}
	if record.RunID == "" {
		return record, errors.New("run record has no run ID")
	}
	if !ValidState(record.Status) {
		return record, fmt.Errorf("invalid run status %q", record.Status)
	}
	return record, nil
}

func writeJSON(path string, value any) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return fmt.Errorf("encode JSON: %w", err)
	}
	data = append(data, '\n')
	return atomicWrite(path, data, 0o600)
}

func atomicWrite(path string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	temp, err := os.CreateTemp(dir, ".skewsim-*")
	if err != nil {
		return fmt.Errorf("create temporary file: %w", err)
	}
	tempName := temp.Name()
	defer os.Remove(tempName)

	if _, err := temp.Write(data); err != nil {
		temp.Close()
		return fmt.Errorf("write temporary file: %w", err)
	}
	if err := temp.Chmod(mode); err != nil && !errors.Is(err, os.ErrInvalid) {
		temp.Close()
		return fmt.Errorf("set file mode: %w", err)
	}
	if err := temp.Sync(); err != nil {
		temp.Close()
		return fmt.Errorf("sync temporary file: %w", err)
	}
	if err := temp.Close(); err != nil {
		return fmt.Errorf("close temporary file: %w", err)
	}
	if err := os.Rename(tempName, path); err != nil {
		return fmt.Errorf("replace file: %w", err)
	}
	return nil
}

func resolveStateRoot(explicit string) (string, error) {
	if strings.TrimSpace(explicit) != "" {
		return strings.TrimSpace(explicit), nil
	}
	stateDir, err := os.UserConfigDir()
	if err != nil || stateDir == "" {
		return "", fmt.Errorf("resolve state directory: %w", err)
	}
	// Prefer configuration/state over cache; leases and ledgers must survive an
	// OS cache purge so orphan reconciliation remains possible.
	return filepath.Join(stateDir, "skewsim", "state", "runs"), nil
}

func newRunID() (string, error) {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate run ID: %w", err)
	}
	return "run_" + hex.EncodeToString(buf), nil
}

func newOwnerID() (string, error) {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate owner ID: %w", err)
	}
	return "owner_" + hex.EncodeToString(buf), nil
}

func validStateTransition(from, to string) bool {
	if from == to {
		return true
	}
	if !ValidState(from) || !ValidState(to) {
		return false
	}

	switch from {
	case StateCreated, StateConfigValidated, StateSnapshotting, StateSnapshotReady,
		StateGating, StateSandboxPreparing, StateSandboxReady,
		StateBuildingBase, StateBuildingTarget:
		if to == StateFailed || to == StateCancelled || to == StateReported {
			return true
		}
		return allowedForwardState(from, to)
	case StateSandboxInfraReady:
		return to == StateReported || to == StateFailed || to == StateCancelled
	case StateReported, StateFailed, StateCancelled:
		return false
	default:
		return false
	}
}

func allowedForwardState(from, to string) bool {
	switch from {
	case StateCreated:
		return to == StateConfigValidated || to == StateSnapshotting
	case StateConfigValidated:
		return to == StateSnapshotting || to == StateGating
	case StateSnapshotting:
		return to == StateSnapshotReady || to == StateGating
	case StateSnapshotReady:
		return to == StateGating || to == StateSandboxPreparing
	case StateGating:
		return to == StateSandboxPreparing || to == StateReported
	case StateSandboxPreparing:
		return to == StateSandboxReady
	case StateSandboxReady:
		return to == StateBuildingBase || to == StateBuildingTarget
	case StateBuildingBase:
		return to == StateBuildingTarget || to == StateSandboxInfraReady
	case StateBuildingTarget:
		return to == StateSandboxInfraReady
	default:
		return false
	}
}

func validateStateFileName(name string) error {
	if name == "" {
		return errors.New("must not be empty")
	}
	if name == "." || name == ".." {
		return errors.New("must be a regular file name")
	}
	if strings.ContainsAny(name, `/\`) {
		return errors.New("must not contain path separators")
	}
	if strings.ContainsRune(name, 0) {
		return errors.New("must not contain NUL bytes")
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f {
			return errors.New("must not contain control characters")
		}
	}
	return nil
}
