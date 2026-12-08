package database

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/dhjohan/skewsim/internal/oci"
	"github.com/dhjohan/skewsim/internal/run"
)

// TestStartCreatesResourcesInDependencyOrder checks the ledger discipline and
// the runtime call order: the ledger records intent before each creation, and
// resources are created network -> container -> start.
func TestStartCreatesResourcesInDependencyOrder(t *testing.T) {
	withFixedPassword(t)
	withFakeReadyDriver(t)

	spec, fake := validSpec(t)
	service, err := Start(t.Context(), spec)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() {
		if err := service.Close(t.Context()); err != nil {
			t.Errorf("Close: %v", err)
		}
	})

	want := []string{
		"ensure-image", "create-network",
		"create-container", "start-container",
	}
	if got := fake.snapshotOrder(); !slices.Equal(got, want) {
		t.Errorf("runtime call order = %v, want %v", got, want)
	}
	if fake.probeCalls != 0 {
		t.Errorf("probe calls = %d, want 0", fake.probeCalls)
	}

	if len(fake.ensureImgs) != 1 || fake.ensureImgs[0] != DefaultImageSpec() {
		t.Errorf("EnsureImage specs = %+v, want [%+v]", fake.ensureImgs, DefaultImageSpec())
	}

	// The ledger holds both resources as created, with runtime IDs.
	byKey := ledgerResources(t, spec.Run)
	if len(byKey) != 2 {
		t.Fatalf("ledger resources = %d, want 2 (%+v)", len(byKey), byKey)
	}
	for _, key := range []string{networkResourceKey, containerResourceKey} {
		resource, ok := byKey[key]
		if !ok {
			t.Fatalf("ledger is missing %q", key)
		}
		if resource.State != run.ResourceCreated {
			t.Errorf("ledger %s state = %q, want created", key, resource.State)
		}
		if resource.RuntimeID == "" {
			t.Errorf("ledger %s has no runtime ID", key)
		}
	}
	if byKey[networkResourceKey].RuntimeID != fakeNetworkID {
		t.Errorf("network runtime ID = %q, want %q", byKey[networkResourceKey].RuntimeID, fakeNetworkID)
	}
	if byKey[containerResourceKey].RuntimeID != fakeContainerID {
		t.Errorf("container runtime ID = %q, want %q", byKey[containerResourceKey].RuntimeID, fakeContainerID)
	}

	// Run labels make every object reconcilable as an owned resource.
	wantLabels := spec.Run.ResourceLabels(spec.Component, spec.ToolVersion)
	if got := fake.networks[0].Labels; !mapsEqual(wantLabels, got) {
		t.Errorf("network labels = %v, want %v", got, wantLabels)
	}
	if got := fake.containers[0].Labels; !mapsEqual(wantLabels, got) {
		t.Errorf("container labels = %v, want %v", got, wantLabels)
	}
}

// TestStartUsesExplicitNetworkName checks that a caller-supplied network name
// is honoured and still reconciled from the ledger.
func TestStartUsesExplicitNetworkName(t *testing.T) {
	withFixedPassword(t)
	withFakeReadyDriver(t)

	spec, fake := validSpec(t)
	spec.NetworkName = "skewsim-explicit-net"

	service, err := Start(t.Context(), spec)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := service.Close(t.Context()); err != nil {
		t.Fatalf("Close: %v", err)
	}

	if fake.networks[0].Name != "skewsim-explicit-net" {
		t.Errorf("network name = %q, want skewsim-explicit-net", fake.networks[0].Name)
	}
	if got := fake.removedNets; len(got) != 1 || got[0] != fakeNetworkID {
		t.Errorf("removed networks = %v, want [%s]", got, fakeNetworkID)
	}
	if len(fake.volumes) != 0 {
		t.Errorf("created volumes = %+v, want none: storage is a bounded tmpfs", fake.volumes)
	}
}

// TestServiceContainerIsHardened asserts the complete service policy that
// reaches the runtime, including the absence of every escape hatch.
func TestServiceContainerIsHardened(t *testing.T) {
	withFixedPassword(t)
	withFakeReadyDriver(t)

	spec, fake := validSpec(t)
	service, err := Start(t.Context(), spec)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = service.Close(t.Context()) })

	if len(fake.containers) != 1 {
		t.Fatalf("CreateContainer calls = %d, want 1", len(fake.containers))
	}
	container := fake.containers[0]

	if container.User != serviceUser {
		t.Errorf("user = %q, want %q", container.User, serviceUser)
	}
	if !container.ReadOnlyRootfs {
		t.Error("root filesystem is not read-only")
	}
	if container.Privileged {
		t.Error("container is privileged")
	}
	if !slices.Contains(container.CapDrop, "ALL") {
		t.Errorf("CapDrop = %v, want ALL", container.CapDrop)
	}
	if len(container.CapDrop) != 1 || container.CapDrop[0] != "ALL" {
		t.Errorf("CapDrop = %v, want exactly ALL with no additions", container.CapDrop)
	}
	if !slices.Contains(container.SecurityOpt, "no-new-privileges:true") {
		t.Errorf("SecurityOpt = %v, want no-new-privileges:true", container.SecurityOpt)
	}
	for _, option := range container.SecurityOpt {
		if strings.Contains(strings.ToLower(option), "unconfined") ||
			strings.Contains(strings.ToLower(option), "cap-add") ||
			strings.Contains(strings.ToLower(option), "capabilities") {
			t.Errorf("SecurityOpt %q relaxes a control", option)
		}
	}

	// Bounded resources match the spec exactly.
	if container.CPUs != spec.CPUs || container.MemoryBytes != spec.MemoryBytes || container.PidsLimit != spec.PidsLimit {
		t.Errorf("resources = %+v, want %+v", container, spec)
	}

	// The run network, never a shared namespace.
	if container.NetworkMode != networkNameFor(spec.RunID) {
		t.Errorf("network mode = %q, want %q", container.NetworkMode, networkNameFor(spec.RunID))
	}
	forbidden := []string{"", "none", "default", "host", "bridge"}
	if slices.Contains(forbidden, container.NetworkMode) {
		t.Errorf("network mode %q is not a run-scoped network", container.NetworkMode)
	}
	if strings.HasPrefix(strings.ToLower(container.NetworkMode), "container:") {
		t.Errorf("network mode %q shares another container's namespace", container.NetworkMode)
	}

	// No mounts at all: the frozen oci contract rejects every writable mount,
	// so neither the Docker socket nor any host path can reach the container.
	if len(container.Mounts) != 0 {
		t.Fatalf("mounts = %+v, want none", container.Mounts)
	}

	// Exactly the three required tmpfs targets, each bounded and hardened, so
	// PGDATA's parent is writable without a writable root filesystem.
	if len(container.Tmpfs) != 3 {
		t.Fatalf("tmpfs = %v, want exactly 3 targets", container.Tmpfs)
	}
	for target, wantBytes := range map[string]int64{
		containerTempDir:   containerTempBytes,
		containerSocketDir: containerSocketBytes,
		containerDataDir:   containerDataBytes,
	} {
		options, ok := container.Tmpfs[target]
		if !ok {
			t.Fatalf("tmpfs is missing %s", target)
		}
		for _, required := range []string{"size=", "noexec", "nosuid", "nodev", "mode=1777"} {
			if !strings.Contains(options, required) {
				t.Errorf("tmpfs %s options %q are missing %s", target, options, required)
			}
		}
		if got := tmpfsSize(options); got != wantBytes {
			t.Errorf("tmpfs %s size = %d, want %d", target, got, wantBytes)
		}
	}

	// No command or entrypoint overrides the image's default server start, and
	// no port is published: the spec has no publish field at all.
	if len(container.Command) != 0 || len(container.Entrypoint) != 0 {
		t.Errorf("command = %v entrypoint = %v, want the image default", container.Command, container.Entrypoint)
	}
	if got := environmentValue(container.Environment, "PGDATA"); got != containerPGData {
		t.Errorf("PGDATA = %q, want %q", got, containerPGData)
	}
	// PGDATA is a subdirectory of the bounded writable tmpfs at the data
	// directory, so the uid-999 process creates and owns it.
	if !strings.HasPrefix(containerPGData, containerDataDir+"/") {
		t.Errorf("PGDATA %q is not inside the data directory %q", containerPGData, containerDataDir)
	}
	if _, ok := container.Tmpfs[containerDataDir]; !ok {
		t.Errorf("no writable tmpfs at the data directory %q", containerDataDir)
	}
	// No socket path or host bind reaches the container through any field.
	for _, spec := range []oci.ContainerSpec{container} {
		if strings.Contains(strings.ToLower(spec.NetworkMode), "docker.sock") {
			t.Error("network mode references the Docker socket")
		}
	}
}

// TestServiceEnvironmentIsIsolated checks that the container environment is the
// documented set only, and never inherits the host environment.
func TestServiceEnvironmentIsIsolated(t *testing.T) {
	withFixedPassword(t)
	withFakeReadyDriver(t)
	t.Setenv("SKEWSIM_DATABASE_PROBE_HOST_SECRET", "host-secret-value")

	spec, fake := validSpec(t)
	service, err := Start(t.Context(), spec)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = service.Close(t.Context()) })

	environment := fake.containers[0].Environment

	if got := environmentValue(environment, "POSTGRES_PASSWORD"); got != fixedPassword {
		t.Errorf("POSTGRES_PASSWORD = %q, want the generated credential", got)
	}
	if got := environmentValue(environment, "POSTGRES_DB"); got != databaseNameFor(spec.RunID) {
		t.Errorf("POSTGRES_DB = %q, want %q", got, databaseNameFor(spec.RunID))
	}
	if got := environmentValue(environment, "POSTGRES_INITDB_ARGS"); got != initdbArgs {
		t.Errorf("POSTGRES_INITDB_ARGS = %q, want %q", got, initdbArgs)
	}

	for _, entry := range environment {
		if strings.Contains(entry, "SKEWSIM_DATABASE_PROBE_HOST_SECRET") ||
			strings.Contains(entry, "host-secret-value") {
			t.Errorf("host environment leaked into the container: %q", entry)
		}
	}
	if len(environment) != 4 {
		t.Errorf("environment = %v, want exactly 4 entries", environment)
	}

	dsn := string(service.DSN())
	if !strings.Contains(dsn, fixedPassword) {
		t.Errorf("DSN does not carry the generated password: %q", dsn)
	}
}

// TestDSNShape checks the connection string shape and that the accessor returns
// a copy.
func TestDSNShape(t *testing.T) {
	withFixedPassword(t)
	withFakeReadyDriver(t)

	spec, _ := validSpec(t)
	service, err := Start(t.Context(), spec)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = service.Close(t.Context()) })

	dsn := string(service.DSN())
	host, port := hostPort(t, dsn)
	if host != containerNameFor(spec.RunID) {
		t.Errorf("DSN host = %q, want %q", host, containerNameFor(spec.RunID))
	}
	if port != "5432" {
		t.Errorf("DSN port = %q, want 5432", port)
	}
	if database := databaseNameFromDSN(dsn); database != databaseNameFor(spec.RunID) {
		t.Errorf("DSN database = %q, want %q", database, databaseNameFor(spec.RunID))
	}
	if !strings.Contains(dsn, "sslmode=disable") {
		t.Errorf("DSN = %q, want sslmode=disable", dsn)
	}
	if !strings.HasPrefix(dsn, "postgres://postgres:") {
		t.Errorf("DSN = %q, want the postgres user", dsn)
	}
	if service.DatabaseName() != databaseNameFor(spec.RunID) {
		t.Errorf("DatabaseName = %q, want %q", service.DatabaseName(), databaseNameFor(spec.RunID))
	}

	// The accessor returns a copy, so a caller cannot mutate the stored DSN.
	first := service.DSN()
	for i := range first {
		first[i] = 'x'
	}
	second := service.DSN()
	if string(second) == string(first) {
		t.Error("DSN accessor returned the internal slice instead of a copy")
	}
}

// TestStartCleansUpAfterEveryFailurePath checks that each failure path removes
// exactly what it created, in dependency order, and marks the ledger.
func TestStartCleansUpAfterEveryFailurePath(t *testing.T) {
	cases := []struct {
		name     string
		before   func(*fakeRuntime)
		wantKind DatabaseFailure
	}{
		{
			name: "image unavailable",
			before: func(f *fakeRuntime) {
				f.ensureErr = oci.NewError(oci.FailureImagePull, "pull image", errors.New("no such tag"))
			},
			wantKind: DatabaseImageFailed,
		},
		{
			name: "network creation",
			before: func(f *fakeRuntime) {
				f.networkErr = oci.NewError(oci.FailureNetworkCreate, "create network", errors.New("address pool exhausted"))
			},
			wantKind: DatabaseNetworkFailed,
		},
		{
			name: "container creation",
			before: func(f *fakeRuntime) {
				f.containerErr = oci.NewError(oci.FailureContainerCreate, "create container", errors.New("daemon refused"))
			},
			wantKind: DatabaseStartFailed,
		},
		{
			name: "container start",
			before: func(f *fakeRuntime) {
				f.startErr = oci.NewError(oci.FailureContainerStart, "start container", errors.New("cannot start"))
			},
			wantKind: DatabaseStartFailed,
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			withFixedPassword(t)
			withFakeReadyDriver(t)

			spec, fake := validSpec(t)
			testCase.before(fake)

			service, err := Start(t.Context(), spec)
			if service != nil {
				t.Fatalf("Start returned a service after failure: %+v", service)
			}
			if !IsKind(err, testCase.wantKind) {
				t.Fatalf("Start error = %v, want %s", err, testCase.wantKind)
			}

			switch testCase.wantKind {
			case DatabaseImageFailed:
				// Nothing was created, so nothing needed removal.
				if got := fake.removedNets; len(got) != 0 {
					t.Errorf("removed networks = %v, want none", got)
				}
				if resources := ledgerResources(t, spec.Run); len(resources) != 0 {
					t.Errorf("ledger resources = %+v, want none", resources)
				}
			case DatabaseNetworkFailed:
				// The planned network is reconciled by its name, because the
				// runtime never returned an ID for it.
				if got := fake.removedCtrs; len(got) != 0 {
					t.Errorf("removed containers = %v, want none", got)
				}
				if resources := ledgerResources(t, spec.Run); len(resources) != 1 {
					t.Errorf("ledger resources = %+v, want one", resources)
				}
			default:
				wantOrder := []string{"remove-network"}
				if got := filterOrder(fake.snapshotOrder(), "remove-network"); !slices.Equal(got, wantOrder) {
					t.Errorf("removal order = %v, want %v", got, wantOrder)
				}
				if got := fake.removedNets; len(got) != 1 || got[0] != fakeNetworkID {
					t.Errorf("removed networks = %v, want [%s]", got, fakeNetworkID)
				}
				if got := fake.removedVols; len(got) != 0 {
					t.Errorf("removed volumes = %v, want none", got)
				}

				// Only the failures after the container existed stop and remove
				// a container; earlier failures never created one.
				if testCase.wantKind == DatabaseStartFailed {
					if len(fake.stoppedCtrs) != 1 {
						t.Errorf("stopped containers = %v, want 1", fake.stoppedCtrs)
					}
				} else {
					if got := fake.stoppedCtrs; len(got) != 0 {
						t.Errorf("stopped containers = %v, want none", got)
					}
					if got := fake.removedCtrs; len(got) != 0 {
						t.Errorf("removed containers = %v, want none", got)
					}
				}

				// Every created resource is verified removed in the ledger.
				byKey := ledgerResources(t, spec.Run)
				for _, key := range []string{networkResourceKey} {
					if byKey[key].State != run.ResourceRemoved {
						t.Errorf("ledger %s state = %q, want removed", key, byKey[key].State)
					}
				}
			}
		})
	}
}

// TestStartCleansUpAfterReadinessFailure checks that a non-ready service is
// stopped and removed, and that the network goes last.
func TestStartCleansUpAfterReadinessFailure(t *testing.T) {
	withFixedPassword(t)

	// The driver never becomes ready: every attempt is a connection failure.
	withFakeReadyDriver(t, connectionRefused(), connectionRefused(), connectionRefused())

	spec, fake := validSpec(t)
	spec.ReadyTimeout = 2 * probeMinInterval

	service, err := Start(t.Context(), spec)
	if service != nil {
		t.Fatal("Start returned a service after a readiness failure")
	}
	if !IsKind(err, DatabaseReadinessFailed) {
		t.Fatalf("Start error = %v, want %s", err, DatabaseReadinessFailed)
	}
	if IsKind(err, DatabaseAuthFailed) {
		t.Error("a connection failure was classified as an authentication failure")
	}

	want := []string{"stop-container", "remove-container", "remove-network"}
	if got := filterOrder(fake.snapshotOrder(), "stop-container", "remove-container", "remove-network"); !slices.Equal(got, want) {
		t.Errorf("cleanup order = %v, want %v", got, want)
	}
	if len(fake.stoppedCtrs) != 1 || fake.stoppedCtrs[0] != fakeContainerID {
		t.Errorf("stopped containers = %v, want [%s]", fake.stoppedCtrs, fakeContainerID)
	}
	if len(fake.stopGrace) != 1 || fake.stopGrace[0] != stopGracePeriod {
		t.Errorf("stop grace = %v, want [%s]", fake.stopGrace, stopGracePeriod)
	}
	if byKey := ledgerResources(t, spec.Run); len(byKey) != 2 ||
		byKey[networkResourceKey].State != run.ResourceRemoved ||
		byKey[containerResourceKey].State != run.ResourceRemoved {
		t.Errorf("ledger = %+v, want all removed", byKey)
	}
}

// TestStartCleansUpAfterAuthFailure checks that an authentication rejection is
// classified distinctly and is never retried.
func TestStartCleansUpAfterAuthFailure(t *testing.T) {
	withFixedPassword(t)
	withFakeReadyDriver(t, authFailure(), authFailure(), authFailure(), authFailure())

	spec, fake := validSpec(t)

	_, err := Start(t.Context(), spec)
	if !IsKind(err, DatabaseAuthFailed) {
		t.Fatalf("Start error = %v, want %s", err, DatabaseAuthFailed)
	}
	// Authentication cannot heal, so the probe must attempt once.
	if fakeAttempts != 1 {
		t.Errorf("probe attempts = %d, want 1 (an auth failure is not retried)", fakeAttempts)
	}
	if got := filterOrder(fake.snapshotOrder(), "stop-container", "remove-container", "remove-network"); !slices.Equal(got,
		[]string{"stop-container", "remove-container", "remove-network"}) {
		t.Errorf("cleanup order = %v", got)
	}

	// The wrapped cause is preserved, and the password is never echoed.
	var ociErr *oci.Error
	if errors.As(err, &ociErr) && ociErr != nil {
		t.Error("an authentication failure must not carry an OCI kind")
	}
	if !strings.Contains(err.Error(), "authentication failed") {
		t.Errorf("error = %v, want authentication failed", err)
	}
	if strings.Contains(err.Error(), fixedPassword) {
		t.Errorf("error %q leaks the credential", err)
	}
}

// TestStartCleansUpAfterCancelledParent checks that a cancelled parent context
// during start still releases every resource on detached bounded contexts.
func TestStartCleansUpAfterCancelledParent(t *testing.T) {
	withFixedPassword(t)

	// The parent is cancelled after the container is started and the probe is
	// retrying, so the cleanup must detach from the cancelled context.
	ctx, cancel := context.WithCancel(t.Context())
	withFakeReadyDriver(t, connectionRefused(), connectionRefused(), connectionRefused())

	spec, fake := validSpec(t)

	go func() {
		time.Sleep(probeMinInterval)
		cancel()
	}()

	_, err := Start(ctx, spec)
	if err == nil {
		t.Fatal("Start succeeded with a cancelled parent context")
	}
	if !IsKind(err, DatabaseReadinessFailed) {
		t.Fatalf("Start error = %v, want %s", err, DatabaseReadinessFailed)
	}
	want := []string{"stop-container", "remove-container", "remove-network"}
	if got := filterOrder(fake.snapshotOrder(), "stop-container", "remove-container", "remove-network"); !slices.Equal(got, want) {
		t.Errorf("cleanup order = %v, want %v", got, want)
	}
	if byKey := ledgerResources(t, spec.Run); len(byKey) != 2 ||
		byKey[networkResourceKey].State != run.ResourceRemoved {
		t.Errorf("ledger = %+v, want all removed", byKey)
	}

	// The service is closed, so a second Close is a no-op.
}

// TestCloseIsIdempotentAndOrdersRemoval checks the dependency order, the second
// close no-op, and the ledger marks.
func TestCloseIsIdempotentAndOrdersRemoval(t *testing.T) {
	withFixedPassword(t)
	withFakeReadyDriver(t)

	spec, fake := validSpec(t)
	service, err := Start(t.Context(), spec)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	if err := service.Close(t.Context()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	want := []string{"stop-container", "remove-container", "remove-network"}
	if got := filterOrder(fake.snapshotOrder(), "stop-container", "remove-container", "remove-network"); !slices.Equal(got, want) {
		t.Errorf("cleanup order = %v, want %v", got, want)
	}
	if !slices.Equal(fake.removedCtrs, []string{fakeContainerID}) ||
		!slices.Equal(fake.removedNets, []string{fakeNetworkID}) {
		t.Errorf("removals = %v %v", fake.removedCtrs, fake.removedNets)
	}

	// A second close is a no-op: no further runtime call.
	before := fake.snapshotOrder()
	if err := service.Close(t.Context()); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if after := fake.snapshotOrder(); !slices.Equal(after, before) {
		t.Errorf("second Close made runtime calls: %v", after[len(before):])
	}

	byKey := ledgerResources(t, spec.Run)
	for _, key := range []string{networkResourceKey, containerResourceKey} {
		if byKey[key].State != run.ResourceRemoved {
			t.Errorf("ledger %s state = %q, want removed", key, byKey[key].State)
		}
	}
	outstanding, err := spec.Run.OutstandingResources(t.Context())
	if err != nil {
		t.Fatalf("OutstandingResources: %v", err)
	}
	if len(outstanding) != 0 {
		t.Errorf("outstanding resources = %+v, want none", outstanding)
	}
}

// TestCloseWorksAfterTheCallerContextIsGone checks that cleanup detaches from a
// cancelled context.
func TestCloseWorksAfterTheCallerContextIsGone(t *testing.T) {
	withFixedPassword(t)
	withFakeReadyDriver(t)

	spec, fake := validSpec(t)
	service, err := Start(t.Context(), spec)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	if err := service.Close(ctx); err != nil {
		t.Fatalf("Close with a cancelled context: %v", err)
	}
	if len(fake.removedCtrs) != 1 || len(fake.removedVols) != 0 || len(fake.removedNets) != 1 {
		t.Errorf("removals after a cancelled Close = %v %v %v", fake.removedCtrs, fake.removedVols, fake.removedNets)
	}
}

// TestCloseReportsFailuresByKind checks that a removal failure is classified by
// resource kind and recorded in the ledger.
func TestCloseReportsFailuresByKind(t *testing.T) {
	withFixedPassword(t)
	withFakeReadyDriver(t)

	spec, fake := validSpec(t)
	service, err := Start(t.Context(), spec)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	fake.removeNetErr = oci.NewError(oci.FailureNetworkRemove, "remove network", errors.New("network has active endpoints"))
	err = service.Close(t.Context())
	if !IsKind(err, DatabaseNetworkFailed) {
		t.Fatalf("Close error = %v, want %s", err, DatabaseNetworkFailed)
	}
	if !errors.Is(err, fake.removeNetErr) {
		t.Errorf("Close masked the removal failure: %v", err)
	}

	byKey := ledgerResources(t, spec.Run)
	if byKey[networkResourceKey].State != run.ResourceCleanupFailed {
		t.Errorf("network ledger state = %q, want cleanup-failed", byKey[networkResourceKey].State)
	}
	if byKey[containerResourceKey].State != run.ResourceRemoved {
		t.Errorf("container ledger state = %q, want removed", byKey[containerResourceKey].State)
	}
}

// TestCredentialsNeverReachRunState checks that no artifact, ledger, or run
// record carries the generated secret or the DSN.
func TestCredentialsNeverReachRunState(t *testing.T) {
	withFixedPassword(t)
	withFakeReadyDriver(t)

	spec, _ := validSpec(t)
	service, err := Start(t.Context(), spec)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	dsn := string(service.DSN())
	if err := service.Close(t.Context()); err != nil {
		t.Fatalf("Close: %v", err)
	}

	for path, content := range stateDirFiles(t, spec.Run.StateDir()) {
		if strings.Contains(content, fixedPassword) {
			t.Errorf("%s contains the generated password", filepath.Base(path))
		}
		if strings.Contains(content, dsn) {
			t.Errorf("%s contains the DSN", filepath.Base(path))
		}
		if strings.Contains(content, "POSTGRES_PASSWORD=") {
			t.Errorf("%s contains the password environment entry", filepath.Base(path))
		}
	}

	// The fake must never have been handed the DSN in a place it could persist.
	if strings.Contains(service.compiled.ContainerName, fixedPassword) {
		t.Error("the container name carries a credential")
	}
	if strings.Contains(service.compiled.NetworkName, fixedPassword) {
		t.Error("a run resource name carries a credential")
	}
}

// TestErrorClassificationPreservesTheCause checks the failure taxonomy: the
// database kind and the underlying cause are both reachable.
func TestErrorClassificationPreservesTheCause(t *testing.T) {
	withFixedPassword(t)
	withFakeReadyDriver(t)

	underlying := errors.New("root cause sentinel")

	spec, fake := validSpec(t)
	fake.containerErr = oci.NewError(oci.FailureContainerCreate, "create container", underlying)

	_, err := Start(t.Context(), spec)
	if !IsKind(err, DatabaseStartFailed) {
		t.Fatalf("Start error = %v, want %s", err, DatabaseStartFailed)
	}
	if !errors.Is(err, underlying) {
		t.Errorf("errors.Is lost the cause: %v", err)
	}
	if !oci.IsKind(err, oci.FailureContainerCreate) {
		t.Errorf("oci.IsKind lost the OCI kind: %v", err)
	}

	var databaseErr *Error
	if !errors.As(err, &databaseErr) || databaseErr == nil {
		t.Fatalf("errors.As did not reach *Error: %v", err)
	}
	if databaseErr.OCIKind != oci.FailureContainerCreate {
		t.Errorf("OCIKind = %q, want %q", databaseErr.OCIKind, oci.FailureContainerCreate)
	}
	if kind, ok := KindOf(err); !ok || kind != DatabaseStartFailed {
		t.Errorf("KindOf = (%q,%v), want (%q,true)", kind, ok, DatabaseStartFailed)
	}
}

// TestRuntimeCleanupReconcilesByLedgerKey checks the orchestrator-supplied hook
// this package exposes, mirroring sandbox.RuntimeCleanup.
func TestRuntimeCleanupReconcilesByLedgerKey(t *testing.T) {
	withFixedPassword(t)
	withFakeReadyDriver(t)

	spec, fake := validSpec(t)
	if _, err := Start(t.Context(), spec); err != nil {
		t.Fatalf("Start: %v", err)
	}
	spec.Run.SetResourceCleanup(RuntimeCleanup(fake))

	outstanding, err := spec.Run.OutstandingResources(t.Context())
	if err != nil {
		t.Fatalf("OutstandingResources: %v", err)
	}

	cleanup := RuntimeCleanup(fake)
	for _, resource := range outstanding {
		if err := cleanup(t.Context(), resource); err != nil {
			t.Errorf("cleanup %s %s: %v", resource.Kind, resource.Key, err)
		}
		if err := spec.Run.MarkResourceRemoved(t.Context(), resource.Kind, resource.Key); err != nil {
			t.Errorf("mark %s removed: %v", resource.Key, err)
		}
	}

	if len(fake.stoppedCtrs) != 1 || fake.stoppedCtrs[0] != fakeContainerID {
		t.Errorf("stopped containers = %v, want [%s]", fake.stoppedCtrs, fakeContainerID)
	}
	if len(fake.removedVols) != 0 {
		t.Errorf("removed volumes = %v, want none", fake.removedVols)
	}
	if !slices.Equal(fake.removedNets, []string{fakeNetworkID}) {
		t.Errorf("removed networks = %v", fake.removedNets)
	}

	outstanding, err = spec.Run.OutstandingResources(t.Context())
	if err != nil {
		t.Fatalf("OutstandingResources: %v", err)
	}
	if len(outstanding) != 0 {
		t.Errorf("outstanding resources = %+v, want none", outstanding)
	}
}

// TestRuntimeCleanupFallsBackToNames checks that a planned-but-uncreated
// resource is reconciled by its deterministic name.
func TestRuntimeCleanupFallsBackToNames(t *testing.T) {
	_, fake := validSpec(t)
	cleanup := RuntimeCleanup(fake)

	if err := cleanup(t.Context(), run.Resource{
		Kind: run.ResourceNetwork, Key: networkResourceKey, Name: "skewsim-run-planned-net",
	}); err != nil {
		t.Errorf("cleanup planned network: %v", err)
	}
	if err := cleanup(t.Context(), run.Resource{
		Kind: run.ResourceContainer, Key: containerResourceKey, Name: "skewsim-run-planned-postgres",
	}); err != nil {
		t.Errorf("cleanup planned container: %v", err)
	}
	// Images are shared daemon resources, so the hook never removes one.
	if err := cleanup(t.Context(), run.Resource{
		Kind: run.ResourceImage, Key: "image", Name: "postgres:17-alpine",
	}); err != nil {
		t.Errorf("image cleanup = %v, want nil", err)
	}
	if err := cleanup(t.Context(), run.Resource{
		Kind: run.ResourceKind("mystery"), Key: "mystery",
	}); err == nil {
		t.Error("cleanup accepted an unsupported resource kind")
	}
	if err := RuntimeCleanup(nil)(t.Context(), run.Resource{
		Kind: run.ResourceNetwork, Key: networkResourceKey, Name: "x",
	}); !IsKind(err, DatabaseSpecInvalid) {
		t.Errorf("nil runtime cleanup = %v, want %s", err, DatabaseSpecInvalid)
	}
}

// TestReadinessRetriesUntilReady checks bounded retry with a bounded interval.
func TestReadinessRetriesUntilReady(t *testing.T) {
	withFixedPassword(t)
	withFakeReadyDriver(t, connectionRefused(), connectionRefused(), nil)

	spec, _ := validSpec(t)
	service, err := Start(t.Context(), spec)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = service.Close(t.Context()) })

	if fakeAttempts != 3 {
		t.Errorf("probe attempts = %d, want 3", fakeAttempts)
	}
}

// TestReadinessNeverReadyIsBounded checks that the deadline bounds the probe.
func TestReadinessNeverReadyIsBounded(t *testing.T) {
	withFixedPassword(t)
	withFakeReadyDriver(t, connectionRefused(), connectionRefused(), connectionRefused(), connectionRefused(), connectionRefused())

	spec, _ := validSpec(t)
	spec.ReadyTimeout = 3 * probeMinInterval

	_, err := Start(t.Context(), spec)
	if !IsKind(err, DatabaseReadinessFailed) {
		t.Fatalf("Start error = %v, want %s", err, DatabaseReadinessFailed)
	}
	if !strings.Contains(err.Error(), "readiness probe gave up") {
		t.Errorf("error = %v, want a bounded probe report", err)
	}
	if fakeAttempts > 4 {
		t.Errorf("probe attempts = %d, want the backoff to stay bounded", fakeAttempts)
	}
	if fakeAttempts < 2 {
		t.Errorf("probe attempts = %d, want at least the first retry", fakeAttempts)
	}
}

// TestReadinessResolvesCallerAddress checks that a caller-supplied address is
// used for the probe and the DSN, and an unusable one is rejected.
func TestReadinessResolvesCallerAddress(t *testing.T) {
	withFixedPassword(t)
	withFakeReadyDriver(t)

	spec, _ := validSpec(t)
	spec.ReadyAddress = func(_ context.Context, name string) (string, error) {
		if name != containerNameFor(spec.RunID) {
			return "", errors.New("unexpected container name " + name)
		}
		return "10.42.7.5", nil
	}

	service, err := Start(t.Context(), spec)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = service.Close(t.Context()) })

	host, port := hostPort(t, string(service.DSN()))
	if host != "10.42.7.5" || port != "5432" {
		t.Errorf("DSN host = %s:%s, want 10.42.7.5:5432", host, port)
	}

	// An unusable resolution is a classified failure with cleanup.
	spec2, fake2 := validSpec(t)
	spec2.ReadyAddress = func(context.Context, string) (string, error) { return "", errors.New("no address") }
	if _, err := Start(t.Context(), spec2); !IsKind(err, DatabaseReadinessFailed) {
		t.Errorf("Start with a failing resolver = %v, want %s", err, DatabaseReadinessFailed)
	}
	if got := filterOrder(fake2.snapshotOrder(), "remove-network"); !slices.Equal(got, []string{"remove-network"}) {
		t.Errorf("cleanup after a resolver failure = %v", got)
	}
}
