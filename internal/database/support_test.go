package database

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/dhjohan/skewsim/internal/oci"
	"github.com/dhjohan/skewsim/internal/run"
)

// fakeRuntime records every call so tests can assert creation ordering, ledger
// contents, cleanups, and the exact container request without a daemon. It
// mirrors the fakes in internal/sandbox and internal/execution.
type fakeRuntime struct {
	mu sync.Mutex

	probeCalls int
	ensureImgs []oci.ImageSpec
	ensureErr  error

	networks     []oci.NetworkSpec
	networkErr   error
	removedNets  []string
	removeNetErr error

	volumes      []oci.VolumeSpec
	volumeErr    error
	removedVols  []string
	removeVolErr error

	containers      []oci.ContainerSpec
	containerErr    error
	removedCtrs     []string
	removeCtrErr    error
	startedCtrs     []string
	startErr        error
	stoppedCtrs     []string
	stopErr         error
	stopGrace       []time.Duration
	removedVolForce []bool
	removedCtrForce []bool

	order []string
}

var _ oci.Runtime = (*fakeRuntime)(nil)

func (f *fakeRuntime) record(operation string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.order = append(f.order, operation)
}

func (f *fakeRuntime) snapshotOrder() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.order)
}

func (f *fakeRuntime) Probe(context.Context) (oci.RuntimeInfo, error) {
	f.record("probe")
	return oci.RuntimeInfo{Name: "fake"}, nil
}

func (f *fakeRuntime) Name() string { return "fake" }

func (f *fakeRuntime) Close() error { f.record("close"); return nil }

func (f *fakeRuntime) EnsureImage(_ context.Context, spec oci.ImageSpec) (oci.ImageInfo, error) {
	f.record("ensure-image")
	f.mu.Lock()
	f.ensureImgs = append(f.ensureImgs, spec)
	f.mu.Unlock()
	if f.ensureErr != nil {
		return oci.ImageInfo{}, f.ensureErr
	}
	return oci.ImageInfo{Reference: spec.Reference, ID: "sha256:fake-image-id", Digest: serviceImageDigest}, nil
}

func (f *fakeRuntime) CreateNetwork(_ context.Context, spec oci.NetworkSpec) (oci.Resource, error) {
	f.record("create-network")
	f.mu.Lock()
	f.networks = append(f.networks, spec)
	f.mu.Unlock()
	if f.networkErr != nil {
		return oci.Resource{}, f.networkErr
	}
	return oci.Resource{Kind: oci.ObjectNetwork, ID: fakeNetworkID, Name: spec.Name, Labels: spec.Labels}, nil
}

func (f *fakeRuntime) RemoveNetwork(_ context.Context, id string) error {
	f.record("remove-network")
	f.mu.Lock()
	f.removedNets = append(f.removedNets, id)
	f.mu.Unlock()
	return f.removeNetErr
}

func (f *fakeRuntime) CreateVolume(_ context.Context, spec oci.VolumeSpec) (oci.Resource, error) {
	f.record("create-volume")
	f.mu.Lock()
	f.volumes = append(f.volumes, spec)
	f.mu.Unlock()
	if f.volumeErr != nil {
		return oci.Resource{}, f.volumeErr
	}
	return oci.Resource{Kind: oci.ObjectVolume, ID: spec.Name, Name: spec.Name, Labels: spec.Labels}, nil
}

func (f *fakeRuntime) RemoveVolume(_ context.Context, name string, force bool) error {
	f.record("remove-volume")
	f.mu.Lock()
	f.removedVols = append(f.removedVols, name)
	f.removedVolForce = append(f.removedVolForce, force)
	f.mu.Unlock()
	return f.removeVolErr
}

func (f *fakeRuntime) CreateContainer(_ context.Context, spec oci.ContainerSpec) (oci.Resource, error) {
	f.record("create-container")
	f.mu.Lock()
	f.containers = append(f.containers, spec)
	f.mu.Unlock()
	if f.containerErr != nil {
		return oci.Resource{}, f.containerErr
	}
	return oci.Resource{Kind: oci.ObjectContainer, ID: fakeContainerID, Name: spec.Name, Labels: spec.Labels}, nil
}

func (f *fakeRuntime) StartContainer(_ context.Context, id string) error {
	f.record("start-container")
	f.mu.Lock()
	f.startedCtrs = append(f.startedCtrs, id)
	f.mu.Unlock()
	return f.startErr
}

func (f *fakeRuntime) WaitContainer(_ context.Context, id string) (oci.ContainerResult, error) {
	f.record("wait-container")
	return oci.ContainerResult{}, nil
}

func (f *fakeRuntime) ReadContainerLogs(_ context.Context, id string, _ oci.LogOptions) (oci.ContainerLogs, error) {
	f.record("read-container-logs")
	return oci.ContainerLogs{}, nil
}

func (f *fakeRuntime) StopContainer(_ context.Context, id string, grace time.Duration) error {
	f.record("stop-container")
	f.mu.Lock()
	f.stoppedCtrs = append(f.stoppedCtrs, id)
	f.stopGrace = append(f.stopGrace, grace)
	f.mu.Unlock()
	return f.stopErr
}

func (f *fakeRuntime) KillContainer(_ context.Context, id string) error {
	f.record("kill-container")
	return nil
}

func (f *fakeRuntime) InspectContainer(_ context.Context, id string) (oci.ContainerInfo, error) {
	f.record("inspect-container")
	return oci.ContainerInfo{ID: id, Name: id, Status: "running", Running: true}, nil
}

func (f *fakeRuntime) RemoveContainer(_ context.Context, id string, force bool) error {
	f.record("remove-container")
	f.mu.Lock()
	f.removedCtrs = append(f.removedCtrs, id)
	f.removedCtrForce = append(f.removedCtrForce, force)
	f.mu.Unlock()
	return f.removeCtrErr
}

const (
	fakeNetworkID   = "net-runtime-1"
	fakeContainerID = "container-runtime-1"
	validToolVer    = "phase2-step5"
	validComponent  = "postgres.service"
)

// newTestRun builds a durable run with its own state directory.
func newTestRun(t *testing.T) *run.Run {
	t.Helper()

	stateRoot := t.TempDir()
	workRoot := t.TempDir()
	// Windows DeleteFile is asynchronous and rejects removal of a directory a
	// concurrent close still references, so the roots are retried, exactly as
	// internal/sandbox and internal/execution do.
	t.Cleanup(func() {
		removeAllWithRetry(t, stateRoot)
		removeAllWithRetry(t, workRoot)
	})

	store, err := run.NewStore(run.StoreOptions{StateDir: stateRoot, WorkDir: workRoot})
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	activeRun, err := store.Create(t.Context())
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	// Cleanup registration order is the reverse of execution order: the run
	// work directory is removed after the store shuts down.
	t.Cleanup(func() {
		if err := store.Shutdown(); err != nil {
			t.Errorf("shutdown store: %v", err)
		}
		if err := activeRun.Cleanup(); err != nil {
			t.Errorf("cleanup run: %v", err)
		}
	})
	return activeRun
}

// removeAllWithRetry tolerates Windows' deferred file deletion.
func removeAllWithRetry(t *testing.T, path string) {
	t.Helper()
	if path == "" {
		return
	}
	var err error
	for range 10 {
		err = os.RemoveAll(path)
		if err == nil {
			return
		}
	}
	t.Errorf("remove %s: %v", path, err)
}

// validSpec returns a minimal accepted spec and the fake runtime that records
// calls. The run ID matches the run record's own ID.
func validSpec(t *testing.T) (Spec, *fakeRuntime) {
	t.Helper()

	activeRun := newTestRun(t)
	fake := &fakeRuntime{}
	spec := Spec{
		RunID:        activeRun.ID,
		Run:          activeRun,
		Runtime:      fake,
		Component:    validComponent,
		ToolVersion:  validToolVer,
		Image:        DefaultImageSpec(),
		CPUs:         1,
		MemoryBytes:  512 * 1024 * 1024,
		PidsLimit:    256,
		ReadyTimeout: 5 * time.Second,
	}
	return spec, fake
}

// withFakeReadyDriver replaces the database/sql seam with a scripted driver and
// restores the real pgx driver when the test ends. The script returns one error
// per attempt, in order; a nil entry means "ready".
func withFakeReadyDriver(t *testing.T, script ...error) {
	t.Helper()

	restore := openSQL
	openSQL = func(string) (*sql.DB, error) {
		return sql.Open(fakeDriverName, "")
	}
	t.Cleanup(func() { openSQL = restore })

	fakeScript = script
	fakeAttempts = 0
}

var (
	fakeScript    []error
	fakeAttempts  int
	fakeDriverObj = &fakeSQLDriver{}
)

const fakeDriverName = "skewsim-fake-postgres"

func init() {
	sql.Register(fakeDriverName, fakeDriverObj)
}

// fakeSQLDriver is a minimal database/sql driver that replays a scripted result
// per connection attempt. It speaks no PostgreSQL protocol: it exists so
// classification and backoff are deterministic without a database.
type fakeSQLDriver struct{}

func (d *fakeSQLDriver) Open(string) (driver.Conn, error) {
	fakeAttempts++
	index := fakeAttempts - 1
	if index < len(fakeScript) {
		if err := fakeScript[index]; err != nil {
			return nil, err
		}
	}
	return &fakeConn{}, nil
}

// fakeConn implements driver.Conn, driver.QueryerContext and driver.Pinger so
// database/sql can ping and query without a protocol.
type fakeConn struct{}

func (c *fakeConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("prepare is not implemented by the fake driver")
}

func (c *fakeConn) Close() error { return nil }

func (c *fakeConn) Begin() (driver.Tx, error) {
	return nil, errors.New("begin is not implemented by the fake driver")
}

func (c *fakeConn) Ping(context.Context) error { return nil }

func (c *fakeConn) QueryContext(_ context.Context, _ string, _ []driver.NamedValue) (driver.Rows, error) {
	return &fakeRows{}, nil
}

type fakeRows struct{ done bool }

func (r *fakeRows) Columns() []string { return []string{"column"} }

func (r *fakeRows) Close() error { return nil }

func (r *fakeRows) Next(dest []driver.Value) error {
	if r.done {
		return io.EOF
	}
	r.done = true
	dest[0] = int64(1)
	return nil
}

// fixedPassword pins the generated secret so tests can assert it never leaks
// into error text, artifacts, or the ledger.
var fixedPassword = "Ab3_fixedPasswordForRedaction0"

func withFixedPassword(t *testing.T) {
	t.Helper()

	restore := credentialSource
	credentialSource = func() (credentials, error) {
		return credentials{password: fixedPassword}, nil
	}
	t.Cleanup(func() { credentialSource = restore })
}

// ledgerResources returns a run's ledger by key.
func ledgerResources(t *testing.T, activeRun *run.Run) map[string]run.Resource {
	t.Helper()

	ledger, err := activeRun.ResourceLedger(t.Context())
	if err != nil {
		t.Fatalf("ResourceLedger: %v", err)
	}
	byKey := make(map[string]run.Resource, len(ledger.Resources))
	for _, resource := range ledger.Resources {
		byKey[resource.Key] = resource
	}
	return byKey
}

// stateDirFiles walks a run state directory and returns every readable file's
// content, so tests can prove a secret is not persisted anywhere.
func stateDirFiles(t *testing.T, dir string) map[string]string {
	t.Helper()

	files := make(map[string]string)
	err := filepath.WalkDir(dir, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		data, readErr := os.ReadFile(path)
		if readErr != nil {
			return nil
		}
		files[path] = string(data)
		return nil
	})
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("walk %s: %v", dir, err)
	}
	return files
}

// environmentValue returns a container environment value by key, or "".
func environmentValue(environment []string, key string) string {
	prefix := key + "="
	for _, entry := range environment {
		if strings.HasPrefix(entry, prefix) {
			return strings.TrimPrefix(entry, prefix)
		}
	}
	return ""
}

// hostPort splits a DSN into its host and port for assertions.
func hostPort(t *testing.T, dsn string) (string, string) {
	t.Helper()

	trimmed := strings.TrimPrefix(dsn, "postgres://")
	authority := trimmed
	if index := strings.Index(trimmed, "/"); index >= 0 {
		authority = trimmed[:index]
	}
	parts := strings.Split(authority, "@")
	hostPart := parts[len(parts)-1]
	host, port, err := net.SplitHostPort(hostPart)
	if err != nil {
		t.Fatalf("SplitHostPort(%q): %v", hostPart, err)
	}
	return host, port
}

// databaseNameFromDSN returns the database path of a DSN.
func databaseNameFromDSN(dsn string) string {
	path := strings.TrimPrefix(dsn, "postgres://")
	if index := strings.Index(path, "/"); index >= 0 {
		rest := path[index+1:]
		if cut := strings.Index(rest, "?"); cut >= 0 {
			rest = rest[:cut]
		}
		return rest
	}
	return ""
}

// filterOrder returns only the named operations, in order.
func filterOrder(order []string, names ...string) []string {
	var out []string
	for _, operation := range order {
		if slices.Contains(names, operation) {
			out = append(out, operation)
		}
	}
	return out
}

func mapsEqual(want, got map[string]string) bool {
	if len(want) != len(got) {
		return false
	}
	for key, value := range want {
		if got[key] != value {
			return false
		}
	}
	return true
}

func tmpfsSize(options string) int64 {
	for _, option := range strings.Split(options, ",") {
		if after, ok := strings.CutPrefix(option, "size="); ok {
			var size int64
			for _, digit := range []byte(after) {
				size = size*10 + int64(digit-'0')
			}
			return size
		}
	}
	return -1
}

// connectionRefused and authFailure are scripted driver failures.
func connectionRefused() error { return errors.New("dial tcp: connection refused") }

func authFailure() error {
	return &pgconn.PgError{Code: "28P01", Message: `password authentication failed for user "postgres"`}
}
