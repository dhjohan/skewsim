package sandbox_test

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/client"

	"github.com/dhjohan/skewsim/internal/oci"
	"github.com/dhjohan/skewsim/internal/run"
	"github.com/dhjohan/skewsim/internal/sandbox"
)

// The sandbox integration test executes one real container through the Docker
// Engine and asserts the complete escape-invariant contract: an untrusted probe
// script must run as an unprivileged numeric user, read only the trusted source
// and cache trees, never reach the Docker socket, and never hold an effective
// capability, while the engine-level configuration forbids privilege, host
// namespaces, writable binds, and published ports.
//
// It is deliberately gated behind SKEWSIM_TEST_DOCKER=1 and a Linux host so it
// never touches Docker on a developer workstation or on a non-Linux runner.

const (
	probeEnvsBeginMarker  = "SKEWSIM_SANDBOX_ENVS_BEGIN"
	probeEnvsEndMarker    = "SKEWSIM_SANDBOX_ENVS_END"
	probeSuccessMarker    = "SKEWSIM_SANDBOX_PROBE_SUCCESS"
	probeHostVariableName = "SKEWSIM_SANDBOX_PROBE"
	probeRunComponent     = "escape.probe"
	probeToolVersion      = "phase2-step3"

	probeUser                      = "65532:65532"
	probeWorkingDir                = "/workspace/scratch"
	probeSourceContainerPath       = "/workspace/source"
	probeSourceMarkerContainerPath = "/workspace/source/source.marker"
	probeCacheContainerPath        = "/cache/cache"
	probeCacheMarkerContainerPath  = "/cache/cache/cache.marker"
	probeSourceMarkerContent       = "source-content"
	probeCacheMarkerContent        = "cache-content"
	probeScratchContainerPath      = "/workspace/scratch"
	probeTempContainerPath         = "/tmp"
	probeDockerSocketPathVarRun    = "/var/run/docker.sock"
	probeDockerSocketPathRun       = "/run/docker.sock"
	probeMemoryBytes               = 128 * 1024 * 1024
	probeTempBytes                 = 64 * 1024 * 1024
	probeScratchBytes              = 128 * 1024 * 1024
	probeCPUFraction               = 0.5
	probePidsLimit                 = 128
)

// sandboxProbeScript runs inside the untrusted container. It never uses
// `set -e`, because a fragile command aborting early would hide the remaining
// invariants; every check records an explicit failure and the script exits
// non-zero only after all invariants have been evaluated. Exit status 0 and the
// trailing success marker are emitted only when every invariant holds.
const sandboxProbeScript = `
FAILURES=0
fail() {
    printf 'SKwSim probe failure: %s\n' "$1" >&2
    FAILURES=$((FAILURES + 1))
}
expect_value() {
    if [ "$2" != "$3" ]; then
        fail "$1 is $2, want $3"
    fi
}
expect_writable_dir() {
    probe="$1/.skewsim-probe-write"
    if printf ok > "$probe" 2>/dev/null && [ "$(cat "$probe" 2>/dev/null)" = ok ]; then
        rm -f "$probe" 2>/dev/null
    else
        fail "$2 ($1) is not writable and readable"
    fi
}
expect_readonly_dir() {
    probe="$1/.skewsim-probe-write"
    if ( printf x > "$probe" ) 2>/dev/null; then
        fail "$2 ($1) is writable but must be read-only"
        rm -f "$probe" 2>/dev/null
    fi
}
expect_readonly_file() {
    if ( : > "$1" ) 2>/dev/null; then
        fail "$2 ($1) is writable but must be read-only"
    fi
}
expect_absent() {
    if [ -e "$1" ] || [ -L "$1" ]; then
        fail "$2 ($1) exists but must be absent"
    fi
}
mount_options() {
    awk -v p="$1" '$2 == p {print $4}' /proc/mounts
}
expect_readonly_mount() {
    opts=$(mount_options "$2")
    if [ -z "$opts" ]; then
        fail "$1 has no /proc/mounts entry at $2"
        return
    fi
    first=$(echo "$opts" | head -n 1)
    case ",$first," in
        *,ro,*) : ;;
        *) fail "$1 mount $2 is not read-only (options: $first)" ;;
    esac
}
expect_mount_flags() {
    opts=$(mount_options "$2")
    if [ -z "$opts" ]; then
        fail "$1 has no /proc/mounts entry at $2"
        return
    fi
    first=$(echo "$opts" | head -n 1)
    for flag in noexec nosuid nodev; do
        case ",$first," in
            *",$flag,"*) : ;;
            *) fail "$1 mount $2 is missing $flag (options: $first)" ;;
        esac
    done
}

# Identity must be the unprivileged numeric user from the spec.
uid=$(id -u)
gid=$(id -g)
expect_value "uid" "$uid" "65532"
expect_value "gid" "$gid" "65532"

# Trusted content is readable with its exact contents.
source_content=$(cat /workspace/source/source.marker 2>/dev/null)
expect_value "source marker content" "$source_content" "source-content"
cache_content=$(cat /cache/cache/cache.marker 2>/dev/null)
expect_value "cache marker content" "$cache_content" "cache-content"

# Trusted trees and their markers are read-only.
expect_readonly_dir /workspace/source "source tree"
expect_readonly_file /workspace/source/source.marker "source marker"
expect_readonly_dir /cache/cache "cache tree"
expect_readonly_file /cache/cache/cache.marker "cache marker"

# Scratch and temp filesystems are writable and readable.
expect_writable_dir /workspace/scratch "scratch filesystem"
expect_writable_dir /tmp "temp filesystem"

# Root, source, and cache mount entries are read-only in /proc/mounts.
expect_readonly_mount "root filesystem" "/"
expect_readonly_mount "source bind" "/workspace/source"
expect_readonly_mount "cache bind" "/cache/cache"

# Scratch and temp mount entries carry the hardening flags.
expect_mount_flags "scratch tmpfs" "/workspace/scratch"
expect_mount_flags "temp tmpfs" "/tmp"

# The root filesystem and /etc must reject writes.
if ( : > /skewsim-root-probe ) 2>/dev/null; then
    fail "root filesystem is writable"
    rm -f /skewsim-root-probe 2>/dev/null
fi
if ( : > /etc/.skewsim-probe ) 2>/dev/null; then
    fail "/etc is writable"
    rm -f /etc/.skewsim-probe 2>/dev/null
fi

# Neither Docker socket path may exist inside the container.
expect_absent /var/run/docker.sock "/var/run/docker.sock"
expect_absent /run/docker.sock "/run/docker.sock"

# The host probe variable must not be inherited into the container.
host_probe_value="${SKEWSIM_SANDBOX_PROBE:-}"
if [ -n "$host_probe_value" ]; then
    fail "SKEWSIM_SANDBOX_PROBE leaked into the container environment"
fi

# Kernel-enforced isolation invariants.
cap_eff=$(awk '/^CapEff:/ {print $2; exit}' /proc/self/status)
case "$cap_eff" in
    "") fail "CapEff is missing from /proc/self/status" ;;
    *[!0]*) fail "CapEff is $cap_eff, want all zeros" ;;
esac
no_new_privs=$(awk '/^NoNewPrivs:/ {print $2; exit}' /proc/self/status)
expect_value "NoNewPrivs" "$no_new_privs" "1"
seccomp_mode=$(awk '/^Seccomp:/ {print $2; exit}' /proc/self/status)
expect_value "Seccomp" "$seccomp_mode" "2"

if [ "$FAILURES" -ne 0 ]; then
    printf 'SKwSim probe recorded %d failed invariant(s)\n' "$FAILURES" >&2
    exit 1
fi

printf 'SKEWSIM_SANDBOX_ENVS_BEGIN\n'
env | cut -d= -f1 | sort
printf 'SKEWSIM_SANDBOX_ENVS_END\n'
printf 'SKEWSIM_SANDBOX_PROBE_SUCCESS\n'
`

func TestDockerSandboxEscapeInvariants(t *testing.T) {
	requireDockerLinuxHost(t)

	// The trusted runtime adapter drives lifecycle and cleanup.
	runtimeAdapter, err := oci.NewDocker(oci.DockerOptions{})
	if err != nil {
		t.Fatalf("NewDocker: %v", err)
	}

	// The direct Moby client performs engine-level inspection of the objects
	// the adapter created, so the invariants are checked against the daemon
	// rather than against the adapter's own bookkeeping.
	dockerClient, err := client.New(client.FromEnv)
	if err != nil {
		if closeErr := runtimeAdapter.Close(); closeErr != nil {
			t.Errorf("close Docker runtime: %v", closeErr)
		}
		t.Fatalf("client.New: %v", err)
	}

	// The host probe variable must be present on the host but absent inside
	// the container, which proves the sandbox never inherits the environment.
	t.Setenv(probeHostVariableName, "host-value-that-must-not-leak")

	hostRoot := t.TempDir()
	sourceRoot := filepath.Join(hostRoot, "source-root")
	cacheRoot := filepath.Join(hostRoot, "cache-root")
	mustWriteMarker(t, filepath.Join(sourceRoot, "source", "source.marker"), probeSourceMarkerContent)
	mustWriteMarker(t, filepath.Join(cacheRoot, "cache", "cache.marker"), probeCacheMarkerContent)

	stateRoot := t.TempDir()
	workRoot := t.TempDir()
	store, err := run.NewStore(run.StoreOptions{StateDir: stateRoot, WorkDir: workRoot})
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	defer func() {
		if shutdownErr := store.Shutdown(); shutdownErr != nil {
			t.Errorf("shutdown store: %v", shutdownErr)
		}
	}()
	activeRun, err := store.Create(context.Background())
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	// A durable-run cleanup hook must reconcile the run's own resources in
	// dependency order (container before network) and record that order.
	var cleanupOrder []string
	baseCleanup := sandbox.RuntimeCleanup(runtimeAdapter)
	activeRun.SetResourceCleanup(func(ctx context.Context, resource run.Resource) error {
		cleanupOrder = append(cleanupOrder, string(resource.Kind))
		return baseCleanup(ctx, resource)
	})

	// Teardown is registered here, after the run exists, so the closures capture
	// the locals directly. Registration order is the reverse of execution order:
	// the guarded reconcile runs first (while the runtime is still open), the
	// client adapters close next, and the work cleanup runs last. Cleanups run
	// on the test goroutine, so runClosed needs no synchronization.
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

	prepared := sandboxPrepareForTest(t, runtimeAdapter, activeRun, sourceRoot, cacheRoot)

	// Preparation records both resources in the durable ledger before it
	// returns, and it never starts the container.
	assertLedgerCreated(t, activeRun, prepared)
	assertContainerNotStarted(t, dockerClient, prepared.Container.ID)

	// The probe must exit 0; on failure surface both demultiplexed streams.
	execCtx, execCancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer execCancel()
	if startErr := runtimeAdapter.StartContainer(execCtx, prepared.Container.ID); startErr != nil {
		t.Fatalf("StartContainer: %v", startErr)
	}
	result, waitErr := runtimeAdapter.WaitContainer(execCtx, prepared.Container.ID)
	if waitErr != nil {
		t.Fatalf("WaitContainer: %v", waitErr)
	}
	stdout, stderr := readContainerLogs(t, dockerClient, prepared.Container.ID)
	if result.ExitCode != 0 {
		t.Fatalf("probe exit code = %d, want 0\nstdout:\n%s\nstderr:\n%s", result.ExitCode, stdout, stderr)
	}

	assertProbeSucceeded(t, stdout, stderr, prepared.ContainerSpec.Environment)
	containerInspect := assertContainerHardening(t, dockerClient, prepared, activeRun)
	assertNetworkHardening(t, dockerClient, prepared, containerInspect)

	// Explicit close after every assertion: reconcile, then prove the
	// dependency order and terminal ledger states in one pass. The guarded
	// t.Cleanup above will not close again because runClosed is now true.
	closeCtx, closeCancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer closeCancel()
	if closeErr := activeRun.Close(closeCtx, run.LeaseCompleted); closeErr != nil {
		t.Fatalf("Close: %v", closeErr)
	}
	runClosed = true

	assertCleanupOrder(t, cleanupOrder, []string{string(run.ResourceContainer), string(run.ResourceNetwork)})
	assertLedgerRemoved(t, activeRun, prepared)
}

// requireDockerLinuxHost skips the test unless the caller opted into Docker
// integration on a Linux host, so Docker is never invoked on Windows or on a
// developer machine by default.
func requireDockerLinuxHost(t *testing.T) {
	t.Helper()
	if os.Getenv("SKEWSIM_TEST_DOCKER") != "1" {
		t.Skip("set SKEWSIM_TEST_DOCKER=1 to run the Docker sandbox integration test")
	}
	if runtime.GOOS != "linux" {
		t.Skipf("Docker sandbox integration test requires a linux host, detected %s", runtime.GOOS)
	}
}

func mustWriteMarker(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("MkdirAll %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("WriteFile %s: %v", path, err)
	}
}

func sandboxPrepareForTest(
	t *testing.T,
	runtimeAdapter oci.Runtime,
	activeRun *run.Run,
	sourceRoot, cacheRoot string,
) sandbox.PreparedSandbox {
	t.Helper()

	spec := sandbox.SandboxSpec{
		RunID:      activeRun.ID,
		Component:  probeRunComponent,
		Image:      oci.ImageSpec{Reference: "alpine:3.20"},
		Command:    []string{"/bin/sh", "-u", "-c", sandboxProbeScript},
		User:       probeUser,
		WorkingDir: probeWorkingDir,
		Source:     sandbox.SourceSpec{Root: sourceRoot, RelativePath: "source"},
		Caches:     []sandbox.CacheSpec{{Root: cacheRoot, Name: "cache"}},
		// Environment is intentionally nil: the sandbox applies only its fixed
		// defaults and never inherits the host environment, which the probe then
		// verifies by asserting the host probe variable is absent in-container.
		Resources: sandbox.ResourceLimits{
			CPUs:         probeCPUFraction,
			MemoryBytes:  probeMemoryBytes,
			PidsLimit:    probePidsLimit,
			TempBytes:    probeTempBytes,
			ScratchBytes: probeScratchBytes,
		},
	}

	// Readiness starts from the strict policy, but RequireRootless is relaxed
	// because GitHub Linux Docker is typically a rootful daemon. Every
	// sandbox-mandated control (RequireLinux, RequireHostLinux, RequireSeccomp,
	// RequirePidsLimit, RequireMemoryLimit) is kept. This is a control gate for
	// running the test, not a compatibility verdict: the readiness result is
	// not surfaced as a policy opinion, only the invariant contract is asserted.
	policy := oci.StrictReadinessPolicy()
	policy.RequireRootless = false

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	prepared, err := sandbox.Prepare(ctx, sandbox.PrepareOptions{
		Runtime:     runtimeAdapter,
		Run:         activeRun,
		Spec:        spec,
		ToolVersion: probeToolVersion,
		Readiness:   &policy,
	})
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	return prepared
}

// sandboxStreamWriter satisfies io.Writer structurally, so the demultiplexing
// helper needs neither io nor bytes imports.
type sandboxStreamWriter struct {
	builder strings.Builder
}

func (w *sandboxStreamWriter) Write(p []byte) (int, error) { return w.builder.Write(p) }

func (w *sandboxStreamWriter) String() string { return w.builder.String() }

func readContainerLogs(t *testing.T, dockerClient *client.Client, id string) (stdout, stderr string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	logs, err := dockerClient.ContainerLogs(ctx, id, client.ContainerLogsOptions{ShowStdout: true, ShowStderr: true})
	if err != nil {
		t.Fatalf("ContainerLogs: %v", err)
	}
	defer logs.Close()
	var out, errOut sandboxStreamWriter
	if _, copyErr := stdcopy.StdCopy(&out, &errOut, logs); copyErr != nil {
		t.Fatalf("StdCopy: %v", copyErr)
	}
	return out.String(), errOut.String()
}

func ledgerResourceByKey(t *testing.T, activeRun *run.Run) map[string]run.Resource {
	t.Helper()
	ledger, err := activeRun.ResourceLedger(context.Background())
	if err != nil {
		t.Fatalf("ResourceLedger: %v", err)
	}
	byKey := make(map[string]run.Resource, len(ledger.Resources))
	for _, resource := range ledger.Resources {
		byKey[resource.Key] = resource
	}
	return byKey
}

func assertLedgerCreated(t *testing.T, activeRun *run.Run, prepared sandbox.PreparedSandbox) {
	t.Helper()
	byKey := ledgerResourceByKey(t, activeRun)

	network := byKey["network"]
	if network.Kind != run.ResourceNetwork || network.State != run.ResourceCreated || network.RuntimeID != prepared.Network.ID {
		t.Errorf("network ledger entry = %+v, want created with runtime ID %s", network, prepared.Network.ID)
	}
	container := byKey["container"]
	if container.Kind != run.ResourceContainer || container.State != run.ResourceCreated || container.RuntimeID != prepared.Container.ID {
		t.Errorf("container ledger entry = %+v, want created with runtime ID %s", container, prepared.Container.ID)
	}
}

func assertContainerNotStarted(t *testing.T, dockerClient *client.Client, id string) {
	t.Helper()
	inspect, err := dockerClient.ContainerInspect(context.Background(), id, client.ContainerInspectOptions{})
	if err != nil {
		t.Fatalf("ContainerInspect before start: %v", err)
	}
	if inspect.Container.State == nil {
		t.Fatal("container state is nil before start")
	}
	if inspect.Container.State.Running {
		t.Error("Prepare started the container")
	}
	if string(inspect.Container.State.Status) != "created" {
		t.Errorf("container status = %q, want created before start", inspect.Container.State.Status)
	}
}

func assertProbeSucceeded(t *testing.T, stdout, stderr string, wantEnvironment []string) {
	t.Helper()
	if !strings.Contains(stdout, probeSuccessMarker) {
		t.Fatalf("probe did not report success\nstdout:\n%s\nstderr:\n%s", stdout, stderr)
	}

	envKeys, ok := parseProbeEnvKeys(t, stdout)
	if !ok {
		t.Fatalf("probe output is missing the environment markers\nstdout:\n%s", stdout)
	}
	// Shell startup adds variables such as PWD or SHLVL, so the exact set is
	// not asserted; only that every sandbox-defined variable is present and
	// that the host probe variable never leaked in.
	for _, entry := range wantEnvironment {
		equals := strings.IndexByte(entry, '=')
		if equals <= 0 {
			continue
		}
		if key := entry[:equals]; !slices.Contains(envKeys, key) {
			t.Errorf("container environment is missing %s", key)
		}
	}
	if slices.Contains(envKeys, probeHostVariableName) {
		t.Errorf("container environment leaked %s", probeHostVariableName)
	}
}

func parseProbeEnvKeys(t *testing.T, stdout string) ([]string, bool) {
	t.Helper()
	begin := strings.Index(stdout, probeEnvsBeginMarker)
	if begin < 0 {
		return nil, false
	}
	rest := stdout[begin+len(probeEnvsBeginMarker):]
	end := strings.Index(rest, probeEnvsEndMarker)
	if end < 0 {
		return nil, false
	}
	var keys []string
	for _, line := range strings.Split(rest[:end], "\n") {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			keys = append(keys, trimmed)
		}
	}
	return keys, true
}

func assertContainerHardening(
	t *testing.T,
	dockerClient *client.Client,
	prepared sandbox.PreparedSandbox,
	activeRun *run.Run,
) client.ContainerInspectResult {
	t.Helper()
	inspect, err := dockerClient.ContainerInspect(context.Background(), prepared.Container.ID, client.ContainerInspectOptions{})
	if err != nil {
		t.Fatalf("ContainerInspect: %v", err)
	}
	container := inspect.Container
	if container.HostConfig == nil {
		t.Fatal("inspected container has no HostConfig")
	}
	hostConfig := container.HostConfig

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

	// Network mode is the run-scoped network, never a shared namespace.
	if string(hostConfig.NetworkMode) != prepared.Network.Name {
		t.Errorf("network mode = %q, want %q", hostConfig.NetworkMode, prepared.Network.Name)
	}
	if hostConfig.NetworkMode.IsHost() || hostConfig.NetworkMode.IsDefault() || hostConfig.NetworkMode.IsContainer() {
		t.Errorf("network mode %q selects a host, default, or container namespace", hostConfig.NetworkMode)
	}

	if !slices.Contains(hostConfig.CapDrop, "ALL") {
		t.Errorf("CapDrop = %v, want ALL", hostConfig.CapDrop)
	}
	if len(hostConfig.CapAdd) != 0 {
		t.Errorf("CapAdd = %v, want none", hostConfig.CapAdd)
	}
	if !slices.Contains(hostConfig.SecurityOpt, "no-new-privileges:true") {
		t.Errorf("SecurityOpt = %v, want no-new-privileges:true", hostConfig.SecurityOpt)
	}
	for _, option := range hostConfig.SecurityOpt {
		if strings.Contains(strings.ToLower(option), "unconfined") {
			t.Errorf("SecurityOpt %q disables a security control", option)
		}
	}

	// Resource limits must exactly match the prepared spec.
	if hostConfig.Resources.Memory != prepared.ContainerSpec.MemoryBytes {
		t.Errorf("memory = %d, want %d", hostConfig.Resources.Memory, prepared.ContainerSpec.MemoryBytes)
	}
	wantNanoCPUs := int64(prepared.ContainerSpec.CPUs * 1_000_000_000)
	if hostConfig.Resources.NanoCPUs != wantNanoCPUs {
		t.Errorf("NanoCPUs = %d, want %d", hostConfig.Resources.NanoCPUs, wantNanoCPUs)
	}
	if hostConfig.Resources.PidsLimit == nil || *hostConfig.Resources.PidsLimit != probePidsLimit {
		t.Errorf("PidsLimit = %v, want %d", hostConfig.Resources.PidsLimit, probePidsLimit)
	}

	assertTmpfsMounts(t, hostConfig.Tmpfs)
	assertHostBinds(t, hostConfig.Mounts, prepared.ContainerSpec.Mounts)

	if container.Config == nil {
		t.Fatal("inspected container has no Config")
	}
	wantLabels := activeRun.ResourceLabels(probeRunComponent, probeToolVersion)
	if !sandboxLabelsMatch(wantLabels, container.Config.Labels) {
		t.Errorf("container labels = %v, want %v", container.Config.Labels, wantLabels)
	}
	if !slices.Equal(container.Config.Env, prepared.ContainerSpec.Environment) {
		t.Errorf("container Env = %v, want %v", container.Config.Env, prepared.ContainerSpec.Environment)
	}

	return inspect
}

func assertTmpfsMounts(t *testing.T, tmpfs map[string]string) {
	t.Helper()
	want := map[string]int64{
		probeTempContainerPath:    probeTempBytes,
		probeScratchContainerPath: probeScratchBytes,
	}
	for target, wantBytes := range want {
		options, ok := tmpfs[target]
		if !ok {
			t.Errorf("tmpfs is missing target %s", target)
			continue
		}
		if size := skewsimTmpfsSize(t, target, options); size != wantBytes {
			t.Errorf("tmpfs %s size = %d, want %d (options %q)", target, size, wantBytes, options)
		}
		normalized := "," + strings.ReplaceAll(options, " ", "") + ","
		for _, flag := range []string{"noexec", "nosuid", "nodev", "mode=1777"} {
			if !strings.Contains(normalized, ","+flag+",") {
				t.Errorf("tmpfs %s options %q missing %s", target, options, flag)
			}
		}
	}
	if len(tmpfs) != len(want) {
		t.Errorf("tmpfs = %v, want exactly %v", tmpfs, want)
	}
}

func assertHostBinds(t *testing.T, mounts []mount.Mount, want []oci.MountSpec) {
	t.Helper()
	if len(mounts) != len(want) {
		t.Fatalf("host mount count = %d, want %d (%+v)", len(mounts), len(want), mounts)
	}
	byTarget := make(map[string]mount.Mount, len(mounts))
	for _, m := range mounts {
		byTarget[m.Target] = m
	}
	for _, spec := range want {
		got, ok := byTarget[spec.Target]
		if !ok {
			t.Errorf("no host mount for target %s", spec.Target)
			continue
		}
		if got.Type != mount.TypeBind {
			t.Errorf("mount %s type = %q, want bind", spec.Target, got.Type)
		}
		if got.Source != spec.Source {
			t.Errorf("mount %s source = %q, want %q", spec.Target, got.Source, spec.Source)
		}
		if !got.ReadOnly {
			t.Errorf("mount %s is writable, want read-only", spec.Target)
		}
		if got.BindOptions == nil {
			t.Errorf("mount %s has no bind options", spec.Target)
			continue
		}
		if got.BindOptions.Propagation != mount.PropagationRPrivate {
			t.Errorf("mount %s propagation = %q, want rprivate", spec.Target, got.BindOptions.Propagation)
		}
	}
	for _, m := range mounts {
		if strings.HasSuffix(strings.ToLower(m.Source), ".sock") || strings.Contains(m.Source, "docker.sock") {
			t.Errorf("host mount source %q is a Docker socket path", m.Source)
		}
		switch m.Target {
		case "/", "/proc", "/sys", "/dev", "/etc":
			t.Errorf("host mount target %q is a protected path", m.Target)
		}
		if !m.ReadOnly {
			t.Errorf("host mount target %q is writable", m.Target)
		}
	}
}

func assertNetworkHardening(
	t *testing.T,
	dockerClient *client.Client,
	prepared sandbox.PreparedSandbox,
	containerInspect client.ContainerInspectResult,
) {
	t.Helper()
	inspect, err := dockerClient.NetworkInspect(context.Background(), prepared.Network.ID, client.NetworkInspectOptions{})
	if err != nil {
		t.Fatalf("NetworkInspect: %v", err)
	}
	network := inspect.Network

	if !network.Internal {
		t.Error("run network is not internal")
	}
	if network.Driver != "bridge" {
		t.Errorf("run network driver = %q, want bridge", network.Driver)
	}
	if network.EnableIPv6 {
		t.Error("run network has IPv6 enabled")
	}
	if network.Name != prepared.Network.Name {
		t.Errorf("run network name = %q, want %q", network.Name, prepared.Network.Name)
	}
	// ConfigFrom carries host/default semantics only for config-only or
	// foreign networks; a freshly created run network references nothing.
	if network.ConfigFrom.Network != "" {
		t.Errorf("run network ConfigFrom.Network = %q, want empty", network.ConfigFrom.Network)
	}

	// Attachment is asserted from the durable container NetworkSettings rather
	// than the network's live endpoint map, because a stopped/exited container
	// has already released its endpoint while the container's own record is
	// preserved (AutoRemove is disabled).
	settings := containerInspect.Container.NetworkSettings
	if settings == nil {
		t.Fatal("inspected container has no NetworkSettings")
	}
	if len(settings.Networks) != 1 {
		t.Fatalf("container is attached to %d networks, want exactly 1 (%v)", len(settings.Networks), settings.Networks)
	}
	if _, ok := settings.Networks[prepared.Network.Name]; !ok {
		t.Errorf("container is not attached to run network %q; networks = %v", prepared.Network.Name, settings.Networks)
	}
}

func assertCleanupOrder(t *testing.T, got, want []string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Errorf("cleanup order = %v, want %v", got, want)
	}
}

func assertLedgerRemoved(t *testing.T, activeRun *run.Run, prepared sandbox.PreparedSandbox) {
	t.Helper()
	byKey := ledgerResourceByKey(t, activeRun)
	if resource := byKey["container"]; resource.State != run.ResourceRemoved {
		t.Errorf("container ledger state = %q, want removed", resource.State)
	}
	if resource := byKey["network"]; resource.State != run.ResourceRemoved {
		t.Errorf("network ledger state = %q, want removed", resource.State)
	}
	outstanding, err := activeRun.OutstandingResources(context.Background())
	if err != nil {
		t.Fatalf("OutstandingResources: %v", err)
	}
	if len(outstanding) != 0 {
		t.Errorf("outstanding resources = %+v, want none", outstanding)
	}
	if prepared.Network.ID == "" || prepared.Container.ID == "" {
		t.Errorf("prepared resources were empty: network %+v container %+v", prepared.Network, prepared.Container)
	}
}

func sandboxLabelsMatch(want, got map[string]string) bool {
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

// skewsimTmpfsSize returns the byte size declared by a tmpfs option string.
// Docker is free to render the size as a raw byte count or with a binary unit
// suffix, so both forms are parsed and compared numerically.
// TestTmpfsMountAssertionsParseDockerRenderedOptions exercises the assertion
// helpers without Docker so the comma-token check cannot regress silently.
func TestTmpfsMountAssertionsParseDockerRenderedOptions(t *testing.T) {
	assertTmpfsMounts(t, map[string]string{
		probeTempContainerPath:    "size=65536k,noexec,nosuid,nodev,mode=1777",
		probeScratchContainerPath: "size=128m,noexec,nosuid,nodev,mode=1777",
	})
}

func skewsimTmpfsSize(t *testing.T, target, options string) int64 {
	t.Helper()
	for _, option := range strings.Split(options, ",") {
		option = strings.TrimSpace(option)
		if after, ok := strings.CutPrefix(option, "size="); ok {
			return skewsimParseByteSize(after)
		}
	}
	t.Errorf("tmpfs %s options %q declare no size", target, options)
	return -1
}

func skewsimParseByteSize(value string) int64 {
	value = strings.TrimSpace(value)
	digits := 0
	for digits < len(value) && value[digits] >= '0' && value[digits] <= '9' {
		digits++
	}
	var number int64
	for i := 0; i < digits; i++ {
		number = number*10 + int64(value[i]-'0')
	}
	switch strings.ToLower(value[digits:]) {
	case "", "b":
		return number
	case "k", "kb", "kib":
		return number * 1024
	case "m", "mb", "mib":
		return number * 1024 * 1024
	case "g", "gb", "gib":
		return number * 1024 * 1024 * 1024
	default:
		return -1
	}
}
