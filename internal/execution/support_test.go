package execution_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/dhjohan/skewsim/internal/execution"
	"github.com/dhjohan/skewsim/internal/oci"
	"github.com/dhjohan/skewsim/internal/run"
	"github.com/dhjohan/skewsim/internal/sandbox"
)

// Shared constants for the execution tests. The artifact names are duplicated
// here on purpose: a test must assert the documented durable contract, not
// mirror the implementation's constants.
const (
	testToolVersion      = "phase2-step4-m3"
	fakeContainerID      = "container-runtime-1"
	fakeNetworkID        = "network-runtime-1"
	fakeImageID          = "sha256:fake-image-id"
	executionRecordFile  = "execution.json"
	stdoutLogFile        = "stdout.log"
	stderrLogFile        = "stderr.log"
	fakeContainerName    = "skewsim-run-test-container"
	fakeComponent        = "build.base"
	testHeartbeatEvery   = 50 * time.Millisecond
	testExecutionTimeout = 30 * time.Second
	testStopGrace        = 2 * time.Second
	testLogLimit         = 4096
)

// executionReadinessPolicy keeps every capability the sandbox mandates but omits
// RequireHostLinux so unit tests are not tied to the host OS, matching the
// technique used by internal/sandbox's tests.
func executionReadinessPolicy() oci.ReadinessPolicy {
	return oci.ReadinessPolicy{
		RequireLinux:       true,
		RequireSeccomp:     true,
		RequirePidsLimit:   true,
		RequireMemoryLimit: true,
		RequireRootless:    true,
		MinAPIVersion:      oci.MinimumAPIVersion,
	}
}

func healthyRuntimeInfo() oci.RuntimeInfo {
	return oci.RuntimeInfo{
		Name:            "fake",
		ServerVersion:   "28.5.2",
		APIVersion:      "1.51",
		OSType:          "linux",
		Architecture:    "amd64",
		CgroupVersion:   "2",
		Rootless:        true,
		Seccomp:         true,
		SecurityOptions: []string{"name=seccomp,profile=builtin", "name=rootless"},
		MemoryLimit:     true,
		PidsLimit:       true,
		CPUCfsQuota:     true,
	}
}

// fakeRuntime implements the complete oci.Runtime contract with controllable
// wait, stop, kill, and log behavior. It is only ever called from the goroutine
// that runs Execute, so its recordings need no synchronization.
type fakeRuntime struct {
	info oci.RuntimeInfo

	order []string

	ensureImageErr error
	networkErr     error
	containerErr   error
	containers     []oci.ContainerSpec
	networks       []oci.NetworkSpec
	images         []oci.ImageSpec

	// blockCreateNetwork holds preparation inside the network creation call so
	// a test can cancel the parent context while preparation is in flight.
	blockCreateNetwork <-chan struct{}
	// afterCreateContainer runs once the container resource exists, which lets a
	// test break the run record between preparation and the SANDBOX_READY
	// transition.
	afterCreateContainer func()

	startErr error
	started  []string

	waitFn      func(ctx context.Context, id string) (oci.ContainerResult, error)
	waited      []string
	lastWait    oci.ContainerResult
	lastWaitErr error

	logs        oci.ContainerLogs
	logsErr     error
	logOptions  []oci.LogOptions
	logCtxAlive bool

	stopErr      error
	stopped      []string
	stopGrants   []time.Duration
	stopCtxAlive bool

	killErr      error
	killed       []string
	killCtxAlive bool

	removedContainers []string
	removedNetworks   []string
	volumeCreates     []string
	removedVolumes    []string
	inspected         []string
	probeCalls        int
	closed            bool
}

var _ oci.Runtime = (*fakeRuntime)(nil)

func (f *fakeRuntime) record(operation string) { f.order = append(f.order, operation) }

func (f *fakeRuntime) Probe(context.Context) (oci.RuntimeInfo, error) {
	f.probeCalls++
	f.record("probe")
	return f.info, nil
}

func (f *fakeRuntime) Name() string { return "fake" }

func (f *fakeRuntime) Close() error {
	f.closed = true
	f.record("close")
	return nil
}

func (f *fakeRuntime) EnsureImage(_ context.Context, spec oci.ImageSpec) (oci.ImageInfo, error) {
	f.record("ensure-image")
	f.images = append(f.images, spec)
	if f.ensureImageErr != nil {
		return oci.ImageInfo{}, f.ensureImageErr
	}
	return oci.ImageInfo{Reference: spec.Reference, ID: fakeImageID}, nil
}

func (f *fakeRuntime) CreateNetwork(ctx context.Context, spec oci.NetworkSpec) (oci.Resource, error) {
	f.record("create-network")
	f.networks = append(f.networks, spec)
	if f.blockCreateNetwork != nil {
		select {
		case <-f.blockCreateNetwork:
		case <-ctx.Done():
			// A detached preparation context must not be interrupted by the
			// caller's cancellation, so this branch is only reachable when the
			// test releases the wait.
			return oci.Resource{}, f.networkErr
		}
	}
	if f.networkErr != nil {
		return oci.Resource{}, f.networkErr
	}
	return oci.Resource{Kind: oci.ObjectNetwork, ID: fakeNetworkID, Name: spec.Name, Labels: spec.Labels}, nil
}

func (f *fakeRuntime) RemoveNetwork(_ context.Context, id string) error {
	f.record("remove-network")
	f.removedNetworks = append(f.removedNetworks, id)
	return nil
}

func (f *fakeRuntime) CreateVolume(_ context.Context, spec oci.VolumeSpec) (oci.Resource, error) {
	f.record("create-volume")
	f.volumeCreates = append(f.volumeCreates, spec.Name)
	return oci.Resource{Kind: oci.ObjectVolume, ID: spec.Name, Name: spec.Name}, nil
}

func (f *fakeRuntime) RemoveVolume(_ context.Context, name string, force bool) error {
	f.record("remove-volume")
	f.removedVolumes = append(f.removedVolumes, name)
	return nil
}

func (f *fakeRuntime) CreateContainer(_ context.Context, spec oci.ContainerSpec) (oci.Resource, error) {
	f.record("create-container")
	f.containers = append(f.containers, spec)
	if f.containerErr != nil {
		return oci.Resource{}, f.containerErr
	}
	if f.afterCreateContainer != nil {
		f.afterCreateContainer()
	}
	return oci.Resource{Kind: oci.ObjectContainer, ID: fakeContainerID, Name: spec.Name}, nil
}

func (f *fakeRuntime) StartContainer(_ context.Context, id string) error {
	f.record("start-container")
	f.started = append(f.started, id)
	return f.startErr
}

func (f *fakeRuntime) WaitContainer(ctx context.Context, id string) (oci.ContainerResult, error) {
	f.record("wait-container")
	f.waited = append(f.waited, id)
	var (
		result oci.ContainerResult
		err    error
	)
	if f.waitFn != nil {
		result, err = f.waitFn(ctx, id)
	} else {
		result = oci.ContainerResult{ExitCode: 0, OOMKnown: true}
	}
	f.lastWait = result
	f.lastWaitErr = err
	return result, err
}

func (f *fakeRuntime) ReadContainerLogs(ctx context.Context, id string, opts oci.LogOptions) (oci.ContainerLogs, error) {
	f.record("read-container-logs")
	f.logOptions = append(f.logOptions, opts)
	f.logCtxAlive = ctx.Err() == nil
	return f.logs, f.logsErr
}

func (f *fakeRuntime) StopContainer(ctx context.Context, id string, grace time.Duration) error {
	f.record("stop-container")
	f.stopped = append(f.stopped, id)
	f.stopGrants = append(f.stopGrants, grace)
	// A detached context is still live after the parent was cancelled, so this
	// records whether cleanup was attempted on a usable context.
	f.stopCtxAlive = ctx.Err() == nil
	return f.stopErr
}

func (f *fakeRuntime) KillContainer(ctx context.Context, id string) error {
	f.record("kill-container")
	f.killed = append(f.killed, id)
	f.killCtxAlive = ctx.Err() == nil
	return f.killErr
}

func (f *fakeRuntime) InspectContainer(_ context.Context, id string) (oci.ContainerInfo, error) {
	f.record("inspect-container")
	f.inspected = append(f.inspected, id)
	return oci.ContainerInfo{ID: id, Running: false}, nil
}

func (f *fakeRuntime) RemoveContainer(_ context.Context, id string, force bool) error {
	f.record("remove-container")
	f.removedContainers = append(f.removedContainers, id)
	return nil
}

// blockingWait mimics a daemon wait: it does not return until the supervised
// context ends, which is what a real runtime does when the caller's budget
// expires or the run is cancelled.
func blockingWait(ociErrorKind oci.FailureKind) func(context.Context, string) (oci.ContainerResult, error) {
	return func(ctx context.Context, id string) (oci.ContainerResult, error) {
		<-ctx.Done()
		return oci.ContainerResult{}, oci.NewError(ociErrorKind, "wait for container "+id, ctx.Err())
	}
}

// fixture is one prepared execution scenario: a durable run advanced to a state
// where SANDBOX_PREPARING is a legal transition, a recording runtime, and the
// complete trusted request.
type fixture struct {
	Request execution.Request
	Runtime *fakeRuntime
	Run     *run.Run
	Store   *run.Store
}

// newFixture builds a runnable execution request. PersistLogs defaults to true;
// tests that exercise the other path clear it explicitly.
func newFixture(t *testing.T) fixture {
	t.Helper()

	activeRun, store := newTestRun(t)

	// The run state machine only allows SANDBOX_PREPARING from SNAPSHOT_READY or
	// GATING, so the orchestrator advances the run before execution starts.
	for _, status := range []string{run.StateSnapshotting, run.StateSnapshotReady} {
		if err := activeRun.Transition(t.Context(), status); err != nil {
			t.Fatalf("Transition(%s): %v", status, err)
		}
	}

	fake := &fakeRuntime{
		info: healthyRuntimeInfo(),
		logs: oci.ContainerLogs{
			Stdout: []byte("stdout-evidence\n"),
			Stderr: []byte("stderr-evidence\n"),
		},
	}
	// The caller owns reconciliation; register the ledger cleanup hook exactly
	// as the real orchestrator does, and record the reconciliation order.
	activeRun.SetResourceCleanup(func(ctx context.Context, resource run.Resource) error {
		fake.record("cleanup-" + string(resource.Kind))
		return sandbox.RuntimeCleanup(fake)(ctx, resource)
	})

	policy := executionReadinessPolicy()
	request := execution.Request{
		Runtime:           fake,
		ActiveRun:         activeRun,
		Spec:              validSpecFor(t, activeRun.ID),
		ToolVersion:       testToolVersion,
		Readiness:         &policy,
		HeartbeatInterval: testHeartbeatEvery,
		ExecutionTimeout:  testExecutionTimeout,
		StopGrace:         testStopGrace,
		LogLimit:          testLogLimit,
		PersistLogs:       true,
	}
	return fixture{Request: request, Runtime: fake, Run: activeRun, Store: store}
}

// newTestRun creates one durable run with its own state and work roots.
func newTestRun(t *testing.T) (*run.Run, *run.Store) {
	t.Helper()

	stateRoot := t.TempDir()
	workRoot := t.TempDir()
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
	t.Cleanup(func() {
		if err := activeRun.Cleanup(); err != nil {
			t.Errorf("cleanup run work: %v", err)
		}
		if err := store.Shutdown(); err != nil {
			t.Errorf("shutdown store: %v", err)
		}
	})
	return activeRun, store
}

// validSpecFor builds a spec that satisfies the complete sandbox policy for the
// given run, mirroring internal/sandbox's own valid spec.
func validSpecFor(t *testing.T, runID string) sandbox.SandboxSpec {
	t.Helper()

	root := t.TempDir()
	sourceRoot := filepath.Join(root, "source-root")
	cacheRoot := filepath.Join(root, "cache-root")
	mustMkdirAll(t, filepath.Join(sourceRoot, "app"))
	mustMkdirAll(t, filepath.Join(cacheRoot, "gomodcache"))

	return sandbox.SandboxSpec{
		RunID:     runID,
		Component: fakeComponent,
		Image: oci.ImageSpec{
			Reference: "alpine:3.20",
			Platform:  "linux/amd64",
		},
		Command:    []string{"/bin/sh", "-c", "echo skewsim"},
		Entrypoint: []string{"/bin/sh"},
		User:       "1000:1000",
		WorkingDir: "/workspace/scratch/build",
		Source:     sandbox.SourceSpec{Root: sourceRoot, RelativePath: "app"},
		Caches:     []sandbox.CacheSpec{{Root: cacheRoot, Name: "gomodcache"}},
		Environment: map[string]string{
			"PATH":    "/usr/local/bin:/usr/bin:/bin",
			"GOCACHE": "/workspace/scratch/gocache",
		},
		Resources: sandbox.ResourceLimits{
			CPUs:         1,
			MemoryBytes:  128 * 1024 * 1024,
			PidsLimit:    128,
			TempBytes:    64 * 1024 * 1024,
			ScratchBytes: 128 * 1024 * 1024,
		},
	}
}

func mustMkdirAll(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("MkdirAll %s: %v", dir, err)
	}
}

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
		time.Sleep(20 * time.Millisecond)
	}
	t.Errorf("remove %s: %v", path, err)
}

// artifact reads one persisted run artifact.
func artifact(t *testing.T, activeRun *run.Run, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(activeRun.StateDir(), name))
	if err != nil {
		t.Fatalf("read artifact %s: %v", name, err)
	}
	return data
}

// hasArtifact reports whether one run artifact exists.
func hasArtifact(t *testing.T, activeRun *run.Run, name string) bool {
	t.Helper()
	_, err := os.Stat(filepath.Join(activeRun.StateDir(), name))
	if err == nil {
		return true
	}
	if errors.Is(err, os.ErrNotExist) {
		return false
	}
	t.Fatalf("stat artifact %s: %v", name, err)
	return false
}

// runStatus reads the persisted run status.
func runStatus(t *testing.T, activeRun *run.Run) string {
	t.Helper()
	data := artifact(t, activeRun, "run.json")
	var record struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal(data, &record); err != nil {
		t.Fatalf("decode run record: %v", err)
	}
	return record.Status
}

// closeRun reconciles the run exactly as the orchestrator's caller does. A
// heartbeat loss is reported by Close itself, so an error wrapping
// run.ErrHeartbeatLost is expected on that path.
func closeRun(t *testing.T, activeRun *run.Run) error {
	t.Helper()
	closeCtx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	return activeRun.Close(closeCtx, run.LeaseFailed)
}

// outstandingKeys returns the ledger keys whose cleanup is not verified.
func outstandingKeys(t *testing.T, activeRun *run.Run) []string {
	t.Helper()
	outstanding, err := activeRun.OutstandingResources(context.Background())
	if err != nil {
		t.Fatalf("OutstandingResources: %v", err)
	}
	keys := make([]string, 0, len(outstanding))
	for _, resource := range outstanding {
		keys = append(keys, string(resource.Kind)+"/"+resource.Key)
	}
	return keys
}

// disableLeaseWritesAfter forces a heartbeat refresh to fail once the supervised
// execution has already registered its heartbeat, using the technique
// internal/run's own heartbeat tests use: removing the lease file so the refresh
// cannot read it back.
//
// The removal is repeated for a bounded window because a refresh that started
// before the removal can write a valid lease back, and because a freshly written
// file can be transiently locked by a scanner on Windows. Repeating the removal
// makes the injected failure deterministic instead of a race between the test
// and the heartbeat goroutine.
func disableLeaseWritesAfter(delay time.Duration, activeRun *run.Run) {
	leasePath := filepath.Join(activeRun.StateDir(), run.LeaseFileName)
	disabledPath := leasePath + ".disabled"
	go func() {
		time.Sleep(delay)
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			_ = os.Rename(leasePath, disabledPath)
			time.Sleep(2 * time.Millisecond)
		}
	}()
}
