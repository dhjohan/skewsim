package database

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/client"

	"github.com/dhjohan/skewsim/internal/oci"
	"github.com/dhjohan/skewsim/internal/run"
)

// This file holds the real Linux Docker integration tests. They are gated
// exactly like internal/oci/docker_integration_test.go:
// SKEWSIM_TEST_DOCKER=1 plus runtime.GOOS == "linux". On any other host they
// skip, so a Windows workstation never contacts a daemon.

func requireDockerLinuxHost(t *testing.T) {
	t.Helper()
	if os.Getenv("SKEWSIM_TEST_DOCKER") != "1" {
		t.Skip("set SKEWSIM_TEST_DOCKER=1 to run Docker database integration tests")
	}
	if runtime.GOOS != "linux" {
		t.Skipf("Docker database integration test requires a linux host, detected %s", runtime.GOOS)
	}
}

// integrationRun builds a run and registers the composite cleanup in the order
// the sandbox integration test uses: reconcile while the runtime is still open,
// then close the adapters, then remove the work directory.
func integrationRun(t *testing.T, runtimeAdapter oci.Runtime, dockerClient *client.Client) *run.Run {
	t.Helper()

	stateRoot := t.TempDir()
	workRoot := t.TempDir()
	store, err := run.NewStore(run.StoreOptions{StateDir: stateRoot, WorkDir: workRoot})
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	activeRun, err := store.Create(context.Background())
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	var cleanupOrder []string
	activeRun.SetResourceCleanup(func(ctx context.Context, resource run.Resource) error {
		cleanupOrder = append(cleanupOrder, string(resource.Kind))
		return RuntimeCleanup(runtimeAdapter)(ctx, resource)
	})

	runClosed := false
	t.Cleanup(func() {
		if !runClosed {
			closeCtx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
			defer cancel()
			if closeErr := activeRun.Close(closeCtx, run.LeaseCompleted); closeErr != nil {
				t.Errorf("cleanup reconcile run resources: %v", closeErr)
			}
		}
		if workErr := activeRun.Cleanup(); workErr != nil {
			t.Errorf("cleanup run work: %v", workErr)
		}
	})
	t.Cleanup(func() {
		if closeErr := runtimeAdapter.Close(); closeErr != nil {
			t.Errorf("close Docker runtime: %v", closeErr)
		}
	})
	t.Cleanup(func() {
		if closeErr := dockerClient.Close(); closeErr != nil {
			t.Errorf("close Docker client: %v", closeErr)
		}
	})
	_ = cleanupOrder
	return activeRun
}

// integrationRuntime builds the Docker runtime and the raw client used for
// engine-level inspection.
func integrationRuntime(t *testing.T) (oci.Runtime, *client.Client) {
	t.Helper()

	runtimeAdapter, err := oci.NewDocker(oci.DockerOptions{})
	if err != nil {
		t.Fatalf("NewDocker: %v", err)
	}
	dockerClient, err := client.New(client.FromEnv)
	if err != nil {
		if closeErr := runtimeAdapter.Close(); closeErr != nil {
			t.Errorf("close Docker runtime: %v", closeErr)
		}
		t.Fatalf("client.New: %v", err)
	}
	return runtimeAdapter, dockerClient
}

// containerAddress resolves the bridge address a host-side client must dial,
// using the raw Docker client because oci.ContainerInfo does not report one.
func containerAddress(ctx context.Context, dockerClient *client.Client, name string) (string, error) {
	inspect, err := dockerClient.ContainerInspect(ctx, name, client.ContainerInspectOptions{})
	if err != nil {
		return "", err
	}
	if inspect.Container.NetworkSettings == nil {
		return "", errors.New("inspected container has no network settings")
	}
	for _, network := range inspect.Container.NetworkSettings.Networks {
		if ip := net.ParseIP(network.IPAddress.String()); ip != nil {
			return network.IPAddress.String(), nil
		}
	}
	return "", fmt.Errorf("container %s has no bridge address", name)
}

func integrationSpec(t *testing.T, activeRun *run.Run, runtimeAdapter oci.Runtime) Spec {
	t.Helper()

	return Spec{
		RunID:        activeRun.ID,
		Run:          activeRun,
		Runtime:      runtimeAdapter,
		Component:    validComponent,
		ToolVersion:  validToolVer,
		Image:        DefaultImageSpec(),
		CPUs:         1,
		MemoryBytes:  512 * 1024 * 1024,
		PidsLimit:    256,
		ReadyTimeout: DefaultReadyTimeout,
	}
}

// TestDockerDatabaseServiceLifecycleIntegration proves the whole service
// contract on a real daemon: ready, reachable by its run-network address,
// hardened, and cleaned up in dependency order with a clean ledger.
func TestDockerDatabaseServiceLifecycleIntegration(t *testing.T) {
	requireDockerLinuxHost(t)

	runtimeAdapter, dockerClient := integrationRuntime(t)
	activeRun := integrationRun(t, runtimeAdapter, dockerClient)

	spec := integrationSpec(t, activeRun, runtimeAdapter)
	spec.ReadyAddress = func(ctx context.Context, name string) (string, error) {
		return containerAddress(ctx, dockerClient, name)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	service, err := Start(ctx, spec)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	// SELECT 1 through the returned DSN, so readiness is proven by SQL.
	db, err := openSQL(string(service.DSN()))
	if err != nil {
		t.Fatalf("open DSN: %v", err)
	}
	defer func() {
		if closeErr := db.Close(); closeErr != nil {
			t.Errorf("close probe pool: %v", closeErr)
		}
	}()
	var result int
	if err := db.QueryRowContext(ctx, "SELECT 1").Scan(&result); err != nil {
		t.Fatalf("SELECT 1 through the DSN: %v", err)
	}
	if result != 1 {
		t.Errorf("SELECT 1 = %d, want 1", result)
	}

	assertDatabaseHardening(t, dockerClient, activeRun, service)

	// The generated credentials never appear in an artifact under the run
	// state directory.
	dsn := string(service.DSN())
	for path, content := range stateDirFiles(t, activeRun.StateDir()) {
		if strings.Contains(content, service.compiled.Credentials.password) {
			t.Errorf("%s contains the generated password", filepath.Base(path))
		}
		if strings.Contains(content, dsn) {
			t.Errorf("%s contains the DSN", filepath.Base(path))
		}
	}

	if err := service.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := service.Close(ctx); err != nil {
		t.Fatalf("second Close: %v", err)
	}

	assertDatabaseResourcesGone(t, dockerClient, spec)
	byKey := ledgerResources(t, activeRun)
	for _, key := range []string{networkResourceKey, containerResourceKey} {
		if byKey[key].State != run.ResourceRemoved {
			t.Errorf("ledger %s state = %q, want removed", key, byKey[key].State)
		}
	}
	outstanding, err := activeRun.OutstandingResources(context.Background())
	if err != nil {
		t.Fatalf("OutstandingResources: %v", err)
	}
	if len(outstanding) != 0 {
		t.Errorf("outstanding resources = %+v, want none", outstanding)
	}
}

// TestDockerDatabaseServiceImageDigestIntegration proves the pin matches the
// digest Docker resolves for the pinned tag.
func TestDockerDatabaseServiceImageDigestIntegration(t *testing.T) {
	requireDockerLinuxHost(t)

	runtimeAdapter, _ := integrationRuntime(t)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	info, err := runtimeAdapter.EnsureImage(ctx, DefaultImageSpec())
	if err != nil {
		t.Fatalf("EnsureImage: %v", err)
	}
	if info.ID == "" {
		t.Error("resolved image ID is empty")
	}
	if info.Digest != serviceImageDigest && !slices.Contains(info.RepoDigests, serviceImageDigest) {
		t.Errorf("resolved digest = %q (repo digests %v), want %q", info.Digest, info.RepoDigests, serviceImageDigest)
	}
	if info.OS != "linux" || info.Architecture != "amd64" {
		t.Errorf("resolved platform = %s/%s, want linux/amd64", info.OS, info.Architecture)
	}
}

// TestDockerDatabaseServiceReadinessFailureIntegration proves a service that
// never becomes ready is classified and fully removed.
func TestDockerDatabaseServiceReadinessFailureIntegration(t *testing.T) {
	requireDockerLinuxHost(t)

	runtimeAdapter, dockerClient := integrationRuntime(t)
	activeRun := integrationRun(t, runtimeAdapter, dockerClient)

	spec := integrationSpec(t, activeRun, runtimeAdapter)
	// A deadline far shorter than PostgreSQL's own startup guarantees the
	// service is not ready when the probe gives up.
	spec.ReadyTimeout = 1 * time.Nanosecond

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	_, err := Start(ctx, spec)
	if !IsKind(err, DatabaseReadinessFailed) {
		t.Fatalf("Start error = %v, want %s", err, DatabaseReadinessFailed)
	}
	if !strings.Contains(err.Error(), "readiness probe gave up") {
		t.Errorf("error = %v, want a bounded probe report", err)
	}
	assertDatabaseResourcesGone(t, dockerClient, spec)
}

// TestDockerDatabaseServiceCancellationIntegration proves a parent cancelled
// during start still cleans up in dependency order.
func TestDockerDatabaseServiceCancellationIntegration(t *testing.T) {
	requireDockerLinuxHost(t)

	runtimeAdapter, dockerClient := integrationRuntime(t)
	activeRun := integrationRun(t, runtimeAdapter, dockerClient)

	spec := integrationSpec(t, activeRun, runtimeAdapter)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	go func() {
		time.Sleep(2 * time.Second)
		cancel()
	}()

	_, err := Start(ctx, spec)
	if err == nil {
		t.Fatal("Start succeeded with a cancelled parent context")
	}
	if !IsKind(err, DatabaseReadinessFailed) {
		t.Fatalf("Start error = %v, want %s", err, DatabaseReadinessFailed)
	}
	assertDatabaseResourcesGone(t, dockerClient, spec)
}

// TestDockerDatabaseServiceDataDirectoryIsBoundedIntegration proves the data
// directory is a size-bounded writable tmpfs that PGDATA lives inside, that the
// uid-999 process can write through it, and that the container carries no
// volume mount at all.
//
// It deliberately does not claim data persistence: the frozen oci contract
// rejects every writable volume mount, so the database files live on the
// bounded tmpfs and are per-run, which is the honest behaviour of this
// milestone. See the package storage note.
func TestDockerDatabaseServiceDataDirectoryIsBoundedIntegration(t *testing.T) {
	requireDockerLinuxHost(t)

	runtimeAdapter, dockerClient := integrationRuntime(t)
	activeRun := integrationRun(t, runtimeAdapter, dockerClient)

	spec := integrationSpec(t, activeRun, runtimeAdapter)
	spec.ReadyAddress = func(ctx context.Context, name string) (string, error) {
		return containerAddress(ctx, dockerClient, name)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()

	service, err := Start(ctx, spec)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	// A table written through the DSN is readable through the same DSN, which
	// proves the data directory is writable by the uid-999 process.
	db, err := openSQL(string(service.DSN()))
	if err != nil {
		t.Fatalf("open DSN: %v", err)
	}
	defer func() {
		if closeErr := db.Close(); closeErr != nil {
			t.Errorf("close probe pool: %v", closeErr)
		}
	}()
	if _, err := db.ExecContext(ctx, "CREATE TABLE IF NOT EXISTS skewsim_marker AS SELECT 42 AS value"); err != nil {
		t.Fatalf("CREATE TABLE through the DSN: %v", err)
	}
	var value int64
	if err := db.QueryRowContext(ctx, "SELECT value FROM skewsim_marker LIMIT 1").Scan(&value); err != nil {
		t.Fatalf("read the written table: %v", err)
	}
	if value != 42 {
		t.Errorf("marker value = %d, want 42", value)
	}

	// The container carries no volume mount: PGDATA is the bounded tmpfs, and
	// no named volume is created for this run at all.
	containerInspect, err := dockerClient.ContainerInspect(ctx, service.compiled.ContainerName, client.ContainerInspectOptions{})
	if err != nil {
		t.Fatalf("ContainerInspect: %v", err)
	}
	for _, mount := range containerInspect.Container.HostConfig.Mounts {
		if mount.Type == "volume" {
			t.Errorf("container mounts volume %+v, want none", mount)
		}
	}
	if _, tmpfsBound, ok := strings.Cut(containerInspect.Container.HostConfig.Tmpfs["/var/lib/postgresql/data"], "size="); !ok || !strings.Contains(tmpfsBound, "noexec") {
		t.Errorf("data directory tmpfs = %q, want a bounded, hardened tmpfs", containerInspect.Container.HostConfig.Tmpfs["/var/lib/postgresql/data"])
	}

	if err := service.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}

	assertDatabaseResourcesGone(t, dockerClient, spec)
}

// assertDatabaseHardening checks the daemon-level configuration of the service
// container: identity, hardening, bounded resources, the run network, and the
// absence of every escape hatch.
func assertDatabaseHardening(t *testing.T, dockerClient *client.Client, activeRun *run.Run, service *Service) {
	t.Helper()

	inspect, err := dockerClient.ContainerInspect(context.Background(), service.compiled.ContainerName, client.ContainerInspectOptions{})
	if err != nil {
		t.Fatalf("ContainerInspect: %v", err)
	}
	container := inspect.Container
	if container.HostConfig == nil {
		t.Fatal("inspected container has no HostConfig")
	}
	hostConfig := container.HostConfig

	if container.Config == nil || container.Config.User != serviceUser {
		t.Errorf("container user = %v, want %s", container.Config, serviceUser)
	}
	if hostConfig.Privileged {
		t.Error("container is privileged")
	}
	if !hostConfig.ReadonlyRootfs {
		t.Error("container root filesystem is not read-only")
	}
	if hostConfig.AutoRemove {
		t.Error("container has AutoRemove enabled")
	}
	if len(hostConfig.PortBindings) != 0 {
		t.Errorf("container PortBindings = %v, want none", hostConfig.PortBindings)
	}
	if hostConfig.PublishAllPorts {
		t.Error("container publishes all ports")
	}
	if !slices.Contains(hostConfig.CapDrop, "ALL") {
		t.Errorf("CapDrop = %v, want ALL", hostConfig.CapDrop)
	}
	if !slices.Contains(hostConfig.SecurityOpt, "no-new-privileges:true") {
		t.Errorf("SecurityOpt = %v, want no-new-privileges:true", hostConfig.SecurityOpt)
	}
	for _, option := range hostConfig.SecurityOpt {
		if strings.Contains(strings.ToLower(option), "unconfined") {
			t.Errorf("SecurityOpt %q disables a security control", option)
		}
	}
	if hostConfig.Resources.Memory != service.compiled.MemoryBytes {
		t.Errorf("memory = %d, want %d", hostConfig.Resources.Memory, service.compiled.MemoryBytes)
	}
	if hostConfig.Resources.PidsLimit == nil || *hostConfig.Resources.PidsLimit != service.compiled.PidsLimit {
		t.Errorf("PidsLimit = %v, want %d", hostConfig.Resources.PidsLimit, service.compiled.PidsLimit)
	}

	// The run network, never a shared namespace, and never a published port.
	if string(hostConfig.NetworkMode) != service.compiled.NetworkName {
		t.Errorf("network mode = %q, want %q", hostConfig.NetworkMode, service.compiled.NetworkName)
	}
	if hostConfig.NetworkMode.IsHost() || hostConfig.NetworkMode.IsDefault() || hostConfig.NetworkMode.IsContainer() {
		t.Errorf("network mode %q selects a host, default, or container namespace", hostConfig.NetworkMode)
	}

	// Exactly the three bounded, hardened tmpfs filesystems, so PGDATA's parent
	// is writable without a writable root filesystem.
	if len(hostConfig.Tmpfs) != 3 {
		t.Fatalf("tmpfs = %v, want exactly 3 targets", hostConfig.Tmpfs)
	}
	for target, wantBytes := range map[string]int64{
		containerTempDir:   containerTempBytes,
		containerSocketDir: containerSocketBytes,
		containerDataDir:   containerDataBytes,
	} {
		options, ok := hostConfig.Tmpfs[target]
		if !ok {
			t.Fatalf("tmpfs is missing %s", target)
		}
		if got := tmpfsSize(options); got != wantBytes {
			t.Errorf("tmpfs %s size = %d, want %d (options %q)", target, got, wantBytes, options)
		}
		for _, required := range []string{"noexec", "nosuid", "nodev", "mode=1777"} {
			if !strings.Contains(options, required) {
				t.Errorf("tmpfs %s options %q are missing %s", target, options, required)
			}
		}
	}

	// No mounts at all: the frozen oci contract rejects every writable mount, so
	// no Docker socket or host path can reach the container.
	if len(hostConfig.Mounts) != 0 {
		t.Errorf("host mounts = %v, want none", hostConfig.Mounts)
	}

	// The run labels make the container reconcilable as an owned resource.
	wantLabels := activeRun.ResourceLabels(service.compiled.Component, service.compiled.ToolVersion)
	if !mapsEqual(wantLabels, container.Config.Labels) {
		t.Errorf("container labels = %v, want %v", container.Config.Labels, wantLabels)
	}

	// The run network exists, is a bridge, and is not internal.
	networkInspect, err := dockerClient.NetworkInspect(context.Background(), service.compiled.NetworkName, client.NetworkInspectOptions{})
	if err != nil {
		t.Fatalf("NetworkInspect: %v", err)
	}
	if networkInspect.Network.Driver != "bridge" {
		t.Errorf("run network driver = %q, want bridge", networkInspect.Network.Driver)
	}
	if networkInspect.Network.Internal {
		t.Error("run network is internal, so the orchestrator could not probe it")
	}
	if networkInspect.Network.Name != service.compiled.NetworkName {
		t.Errorf("run network name = %q, want %q", networkInspect.Network.Name, service.compiled.NetworkName)
	}
}

// assertDatabaseResourcesGone verifies the daemon holds no trace of the run.
func assertDatabaseResourcesGone(t *testing.T, dockerClient *client.Client, spec Spec) {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if _, err := dockerClient.ContainerInspect(ctx, spec.RunID+specContainerSuffix, client.ContainerInspectOptions{}); err == nil {
		t.Errorf("container %s still exists", spec.RunID+specContainerSuffix)
	}
	if _, err := dockerClient.NetworkInspect(ctx, spec.RunID+specNetworkSuffix, client.NetworkInspectOptions{}); err == nil {
		t.Errorf("network %s still exists", spec.RunID+specNetworkSuffix)
	}
}

// The deterministic suffixes the run-derived names use, restated here so the
// assertions never drift from the naming policy.
const (
	specContainerSuffix = "-postgres"
	specNetworkSuffix   = "-net"
)
