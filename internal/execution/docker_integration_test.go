package execution_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/containerd/errdefs"
	"github.com/moby/moby/client"

	"github.com/dhjohan/skewsim/internal/execution"
	"github.com/dhjohan/skewsim/internal/oci"
	"github.com/dhjohan/skewsim/internal/run"
	"github.com/dhjohan/skewsim/internal/sandbox"
)

// The execution integration test drives one real hardened container through the
// Docker Engine and asserts the controlled-execution contract: a known nonzero
// exit is preserved as workload evidence, both streams are captured separately,
// output is bounded per stream, and the run's container and network are removed
// when the caller closes the run.
//
// It is deliberately gated behind SKEWSIM_TEST_DOCKER=1 and a Linux host so it
// never touches Docker on a developer workstation or on a non-Linux runner,
// matching the gate used by internal/oci and internal/sandbox.

const (
	integrationComponent     = "execution.probe"
	integrationToolVersion   = "phase2-step4-m3"
	integrationUser          = "65532:65532"
	integrationWorkingDir    = "/workspace/scratch"
	integrationSourcePath    = "source"
	integrationCacheName     = "cache"
	integrationExitCode      = 3
	integrationLogLimit      = 64
	integrationStdoutMarker  = "SKEWSIM_EXECUTION_STDOUT_MARKER"
	integrationStderrMarker  = "SKEWSIM_EXECUTION_STDERR_MARKER"
	integrationSourceMarker  = "trusted-source-content"
	integrationSourceFile    = "source.marker"
	integrationMemoryBytes   = 128 * 1024 * 1024
	integrationTempBytes     = 64 * 1024 * 1024
	integrationScratchBytes  = 128 * 1024 * 1024
	integrationCPUFraction   = 0.5
	integrationPidsLimit     = 128
	integrationBulkLines     = 100
	integrationBulkLineBytes = 64
	integrationHeartbeat     = time.Second
	integrationExecTimeout   = 120 * time.Second
	integrationStopGrace     = 5 * time.Second
)

// integrationProbeScript runs inside the untrusted container. It prints the
// trusted marker it read, separates its two output streams, produces more output
// than the per-stream capture bound allows, and exits with a known nonzero
// status.
func integrationProbeScript() string {
	return fmt.Sprintf(`
printf '%%s\n' '%s'
printf '%%s\n' '%s' 1>&2
cat /workspace/source/%s
i=0
bulk=$(printf '0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef')
while [ $i -lt %d ]; do
    printf '%%s' "$bulk"
    i=$((i + 1))
done
exit %d
`, integrationStdoutMarker, integrationStderrMarker, integrationSourceFile,
		integrationBulkLines, integrationExitCode)
}

func TestDockerExecutionHardenedCommandIntegration(t *testing.T) {
	requireDockerLinuxHost(t)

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

	hostRoot := t.TempDir()
	sourceRoot := filepath.Join(hostRoot, "source-root")
	cacheRoot := filepath.Join(hostRoot, "cache-root")
	mustWriteMarker(t, filepath.Join(sourceRoot, integrationSourcePath, integrationSourceFile), integrationSourceMarker)
	mustWriteMarker(t, filepath.Join(cacheRoot, integrationCacheName, "cache.marker"), "cache-content")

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
	// The run state machine only allows SANDBOX_PREPARING from SNAPSHOT_READY or
	// GATING, so the orchestrator advances the run before execution starts.
	// This integration test models that flow instead of loosening the machine.
	for _, status := range []string{run.StateSnapshotting, run.StateSnapshotReady} {
		if err := activeRun.Transition(context.Background(), status); err != nil {
			t.Fatalf("Transition(%s): %v", status, err)
		}
	}

	// The caller owns reconciliation; the cleanup hook mirrors the one
	// internal/sandbox's own integration test registers.
	var cleanupOrder []string
	baseCleanup := sandbox.RuntimeCleanup(runtimeAdapter)
	activeRun.SetResourceCleanup(func(ctx context.Context, resource run.Resource) error {
		cleanupOrder = append(cleanupOrder, string(resource.Kind))
		return baseCleanup(ctx, resource)
	})

	runClosed := false
	t.Cleanup(func() {
		if !runClosed {
			closeCtx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
			defer cancel()
			if closeErr := activeRun.Close(closeCtx, run.LeaseFailed); closeErr != nil {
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

	// The strict untrusted-execution policy is the production default. Only
	// RequireRootless is relaxed because GitHub's Linux Docker daemon is
	// rootful; every sandbox-mandated control stays required. This is a control
	// gate for running the test, not a policy relaxation for skewsim.
	policy := *sandbox.UntrustedExecutionReadinessPolicy()
	policy.RequireRootless = false
	if !policy.RequireLinux || !policy.RequireHostLinux || !policy.RequireSeccomp ||
		!policy.RequirePidsLimit || !policy.RequireMemoryLimit {
		t.Fatalf("integration policy dropped a sandbox-mandated control: %+v", policy)
	}

	request := execution.Request{
		Runtime:     runtimeAdapter,
		ActiveRun:   activeRun,
		ToolVersion: integrationToolVersion,
		Readiness:   &policy,
		Spec: sandbox.SandboxSpec{
			RunID:      activeRun.ID,
			Component:  integrationComponent,
			Image:      oci.ImageSpec{Reference: "alpine:3.20"},
			Command:    []string{"/bin/sh", "-u", "-c", integrationProbeScript()},
			User:       integrationUser,
			WorkingDir: integrationWorkingDir,
			Source:     sandbox.SourceSpec{Root: sourceRoot, RelativePath: integrationSourcePath},
			Caches:     []sandbox.CacheSpec{{Root: cacheRoot, Name: integrationCacheName}},
			Resources: sandbox.ResourceLimits{
				CPUs:         integrationCPUFraction,
				MemoryBytes:  integrationMemoryBytes,
				PidsLimit:    integrationPidsLimit,
				TempBytes:    integrationTempBytes,
				ScratchBytes: integrationScratchBytes,
			},
		},
		HeartbeatInterval: integrationHeartbeat,
		ExecutionTimeout:  integrationExecTimeout,
		StopGrace:         integrationStopGrace,
		LogLimit:          integrationLogLimit,
		PersistLogs:       true,
	}

	ctx, cancel := context.WithTimeout(context.Background(), integrationExecTimeout)
	defer cancel()

	result, err := execution.Execute(ctx, request)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if result.Outcome != execution.OutcomeNonZeroExit {
		t.Fatalf("outcome = %q, want %q", result.Outcome, execution.OutcomeNonZeroExit)
	}
	// The known nonzero exit is preserved as workload evidence.
	if result.Evidence.Wait.ExitCode != integrationExitCode {
		t.Errorf("exit code = %d, want %d", result.Evidence.Wait.ExitCode, integrationExitCode)
	}
	if result.Evidence.Wait.OOMKilled || !result.Evidence.Wait.OOMKnown {
		t.Errorf("OOM state = killed:%v known:%v, want known and not killed",
			result.Evidence.Wait.OOMKilled, result.Evidence.Wait.OOMKnown)
	}

	// The two streams are captured separately, and stdout carries the trusted
	// marker the script read from the read-only source tree.
	if got := string(result.Evidence.Logs.Stdout); !strings.Contains(got, integrationStdoutMarker) {
		t.Errorf("stdout = %q, want the stdout marker", got)
	}
	if got := string(result.Evidence.Logs.Stdout); !strings.Contains(got, integrationSourceMarker) {
		t.Errorf("stdout = %q, want the trusted source marker", got)
	}
	if got := string(result.Evidence.Logs.Stderr); !strings.Contains(got, integrationStderrMarker) {
		t.Errorf("stderr = %q, want the stderr marker", got)
	}
	if strings.Contains(string(result.Evidence.Logs.Stdout), integrationStderrMarker) {
		t.Errorf("stdout = %q, want stderr content on its own stream", result.Evidence.Logs.Stdout)
	}
	// Log bounding: stdout overflowed the per-stream bound and stderr did not.
	if len(result.Evidence.Logs.Stdout) != integrationLogLimit || !result.Evidence.Logs.StdoutTruncated {
		t.Errorf("stdout capture = %d bytes truncated:%v, want %d bytes truncated",
			len(result.Evidence.Logs.Stdout), result.Evidence.Logs.StdoutTruncated, integrationLogLimit)
	}
	if len(result.Evidence.Logs.Stderr) == 0 || result.Evidence.Logs.StderrTruncated {
		t.Errorf("stderr capture = %d bytes truncated:%v, want the full stream",
			len(result.Evidence.Logs.Stderr), result.Evidence.Logs.StderrTruncated)
	}

	// The persisted artifacts are bounded exactly like the captured streams.
	if !equalStrings(result.Evidence.LogFiles, []string{stdoutLogFile, stderrLogFile}) {
		t.Errorf("log files = %v, want both bounded streams", result.Evidence.LogFiles)
	}
	if got := len(artifact(t, activeRun, stdoutLogFile)); got != integrationLogLimit {
		t.Errorf("persisted stdout bytes = %d, want %d", got, integrationLogLimit)
	}
	record := decodeIntegrationRecord(t, activeRun)
	if record.Outcome != string(execution.OutcomeNonZeroExit) {
		t.Errorf("record outcome = %q, want the observed outcome", record.Outcome)
	}
	if record.ExitCode != integrationExitCode {
		t.Errorf("record exit code = %d, want %d", record.ExitCode, integrationExitCode)
	}
	if record.Stdout.Bytes != integrationLogLimit || !record.Stdout.Truncated {
		t.Errorf("record stdout = %+v, want the bounded capture", record.Stdout)
	}
	if record.Stderr.Truncated || record.Stderr.Bytes == 0 {
		t.Errorf("record stderr = %+v, want the full capture", record.Stderr)
	}
	// Exit status is execution evidence. Nothing in the durable record may read
	// as a compatibility verdict, in either direction.
	for _, verdict := range []string{"PASS", "pass", "verdict", "compatible", "compatibility", "success"} {
		if strings.Contains(string(artifact(t, activeRun, executionRecordFile)), verdict) {
			t.Errorf("execution record contains verdict-shaped text %q", verdict)
		}
	}
	if !slices.Contains(integrationOutcomes(), result.Outcome) {
		t.Errorf("outcome = %q, want one of the execution taxonomy values %v",
			result.Outcome, integrationOutcomes())
	}
	if status := integrationRunStatus(t, activeRun); status != run.StateSandboxReady {
		t.Errorf("run status = %q, want %q", status, run.StateSandboxReady)
	}

	// The caller closes the run: the container and the network must be gone
	// from both the ledger and the daemon, in dependency order.
	closeCtx, closeCancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer closeCancel()
	if closeErr := activeRun.Close(closeCtx, run.LeaseCompleted); closeErr != nil {
		t.Fatalf("Close: %v", closeErr)
	}
	runClosed = true

	outstanding, err := activeRun.OutstandingResources(context.Background())
	if err != nil {
		t.Fatalf("OutstandingResources: %v", err)
	}
	if len(outstanding) != 0 {
		t.Errorf("outstanding resources = %+v, want none", outstanding)
	}
	if !equalStrings(cleanupOrder, []string{string(run.ResourceContainer), string(run.ResourceNetwork)}) {
		t.Errorf("cleanup order = %v, want the container removed before the network", cleanupOrder)
	}

	ledger, err := activeRun.ResourceLedger(context.Background())
	if err != nil {
		t.Fatalf("ResourceLedger: %v", err)
	}
	byKey := make(map[string]run.Resource, len(ledger.Resources))
	for _, resource := range ledger.Resources {
		byKey[resource.Key] = resource
	}
	for _, key := range []string{"network", "container"} {
		if resource := byKey[key]; resource.State != run.ResourceRemoved {
			t.Errorf("ledger %s state = %q, want removed", key, resource.State)
		}
	}

	containerID := byKey["container"].RuntimeID
	networkID := byKey["network"].RuntimeID
	if containerID == "" || networkID == "" {
		t.Fatalf("ledger runtime IDs are empty: container %q network %q", containerID, networkID)
	}
	if _, inspectErr := dockerClient.ContainerInspect(context.Background(), containerID, client.ContainerInspectOptions{}); !errdefs.IsNotFound(inspectErr) {
		t.Errorf("container %s still exists after close: %v", containerID, inspectErr)
	}
	if _, inspectErr := dockerClient.NetworkInspect(context.Background(), networkID, client.NetworkInspectOptions{}); !errdefs.IsNotFound(inspectErr) {
		t.Errorf("network %s still exists after close: %v", networkID, inspectErr)
	}
}

// integrationOutcomes is the complete taxonomy. No value in it is a
// compatibility verdict.
func integrationOutcomes() []execution.Outcome {
	return []execution.Outcome{
		execution.OutcomeCompleted,
		execution.OutcomeNonZeroExit,
		execution.OutcomeTimedOut,
		execution.OutcomeCancelled,
		execution.OutcomeHeartbeatLost,
		execution.OutcomeInfrastructureError,
	}
}

// decodeIntegrationRecord decodes the persisted execution record.
func decodeIntegrationRecord(t *testing.T, activeRun *run.Run) recordForTest {
	t.Helper()
	var record recordForTest
	if err := json.Unmarshal(artifact(t, activeRun, executionRecordFile), &record); err != nil {
		t.Fatalf("decode execution record: %v", err)
	}
	return record
}

// integrationRunStatus reads the persisted run status.
func integrationRunStatus(t *testing.T, activeRun *run.Run) string {
	t.Helper()
	var record struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal(artifact(t, activeRun, "run.json"), &record); err != nil {
		t.Fatalf("decode run record: %v", err)
	}
	return record.Status
}

// requireDockerLinuxHost skips the test unless the caller opted into Docker
// integration on a Linux host, so Docker is never invoked on Windows or on a
// developer machine by default.
func requireDockerLinuxHost(t *testing.T) {
	t.Helper()
	if os.Getenv("SKEWSIM_TEST_DOCKER") != "1" {
		t.Skip("set SKEWSIM_TEST_DOCKER=1 to run the Docker execution integration test")
	}
	if runtime.GOOS != "linux" {
		t.Skipf("Docker execution integration test requires a linux host, detected %s", runtime.GOOS)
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
