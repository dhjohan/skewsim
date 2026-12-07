// Package run manages durable run records and isolated work directories.
package run

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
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
		StateDir:  stateDir,
		WorkDir:   workDir,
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

// Run is the durable record for one skewsim invocation.
type Run struct {
	store     *Store
	mu        sync.Mutex
	ledgerMu  sync.Mutex
	leaseMu   sync.Mutex
	ID        string
	OwnerID   string
	StateDir  string
	WorkDir   string
	Hostname  string
	PID       int
	CreatedAt time.Time
}

func (r *Run) String() string { return r.ID }

// WriteJSON atomically writes a JSON document inside the run state directory.
func (r *Run) WriteJSON(name string, value any) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return writeJSON(filepath.Join(r.StateDir, name), value)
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

	record, err := readPersisted(filepath.Join(r.StateDir, "run.json"))
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	record.Status = status
	record.Phases = append(record.Phases, phaseRecord{Status: status, At: now})

	if err := writeJSON(filepath.Join(r.StateDir, "run.json"), record); err != nil {
		return err
	}

	event := map[string]any{
		"timestamp": now.Format(time.RFC3339Nano),
		"runId":     r.ID,
		"status":    status,
	}
	return appendJSONLine(filepath.Join(r.StateDir, "events.jsonl"), event)
}

// Path returns a path inside the isolated run work directory.
func (r *Run) Path(parts ...string) string {
	all := append([]string{r.WorkDir}, parts...)
	return filepath.Join(all...)
}

// Cleanup removes transient work files. It is idempotent and safe to call on
// success, failure, cancellation, or panic recovery.
func (r *Run) Cleanup() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.WorkDir == "" {
		return nil
	}
	if err := os.RemoveAll(r.WorkDir); err != nil {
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
	if record.RunID == "" {
		return record, errors.New("run record has no run ID")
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

func appendJSONLine(path string, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return fmt.Errorf("encode event: %w", err)
	}
	data = append(data, '\n')
	file, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("append event log: %w", err)
	}
	defer file.Close()
	if _, err := file.Write(data); err != nil {
		return fmt.Errorf("write event log: %w", err)
	}
	return nil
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
	cacheDir, err := os.UserCacheDir()
	if err != nil || cacheDir == "" {
		return "", fmt.Errorf("resolve state directory: %w", err)
	}
	return filepath.Join(cacheDir, "skewsim", "runs"), nil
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
