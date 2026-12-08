package oci_test

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/dhjohan/skewsim/internal/oci"
)

func dockerRuntimeForTest(t *testing.T) *oci.DockerRuntime {
	t.Helper()
	if os.Getenv("SKEWSIM_TEST_DOCKER") != "1" {
		t.Skip("set SKEWSIM_TEST_DOCKER=1 to run Docker daemon integration tests")
	}
	runtime, err := oci.NewDocker(oci.DockerOptions{})
	if err != nil {
		t.Fatalf("NewDocker: %v", err)
	}
	t.Cleanup(func() {
		if err := runtime.Close(); err != nil {
			t.Errorf("close Docker runtime: %v", err)
		}
	})
	return runtime
}

func TestDockerRuntimeReadinessIntegration(t *testing.T) {
	runtime := dockerRuntimeForTest(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	policy := oci.ReadinessPolicy{
		RequireLinux:  true,
		MinAPIVersion: oci.MinimumAPIVersion,
	}
	readiness, err := oci.CheckReadiness(ctx, runtime, policy)
	if err != nil {
		t.Fatalf("CheckReadiness: %v\nchecks: %+v", err, readiness.Checks)
	}
	if !readiness.Ready {
		t.Fatalf("readiness not ready: %+v", readiness.Checks)
	}
	if readiness.Info.OSType != "linux" {
		t.Errorf("OSType = %q, want linux", readiness.Info.OSType)
	}
	if readiness.Info.APIVersion == "" {
		t.Error("API version is empty")
	}
}

func TestDockerRuntimeImageDigestAndPlatformIntegration(t *testing.T) {
	runtime := dockerRuntimeForTest(t)
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()

	info, err := runtime.EnsureImage(ctx, oci.ImageSpec{Reference: "alpine:3.20"})
	if err != nil {
		t.Fatalf("EnsureImage: %v", err)
	}
	if info.ID == "" {
		t.Error("resolved image ID is empty")
	}

	if _, err := runtime.EnsureImage(ctx, oci.ImageSpec{
		Reference:      "alpine:3.20",
		ExpectedDigest: "sha256:definitely-not-the-real-digest",
	}); !oci.IsKind(err, oci.FailureImageDigestMismatch) {
		t.Fatalf("bad digest error = %v, want FailureImageDigestMismatch", err)
	}

	if _, err := runtime.EnsureImage(ctx, oci.ImageSpec{
		Reference: "alpine:3.20",
		Platform:  "windows/amd64",
	}); !oci.IsKind(err, oci.FailureImagePlatformMismatch) {
		t.Fatalf("bad platform error = %v, want FailureImagePlatformMismatch", err)
	}
}

func TestDockerRuntimeContainerLifecycleIntegration(t *testing.T) {
	runtime := dockerRuntimeForTest(t)
	baseCtx, baseCancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer baseCancel()

	image, err := runtime.EnsureImage(baseCtx, oci.ImageSpec{Reference: "alpine:3.20"})
	if err != nil {
		t.Fatalf("EnsureImage: %v", err)
	}
	network, err := runtime.CreateNetwork(baseCtx, oci.NetworkSpec{
		Name:     fmt.Sprintf("skewsim-test-%d-network", time.Now().UnixNano()),
		Internal: true,
		Labels:   map[string]string{"skewsim.test": "true"},
	})
	if err != nil {
		t.Fatalf("CreateNetwork: %v", err)
	}
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cleanupCancel()
		if err := runtime.RemoveNetwork(cleanupCtx, network.ID); err != nil {
			t.Errorf("cleanup network: %v", err)
		}
	})

	container, err := runtime.CreateContainer(baseCtx, oci.ContainerSpec{
		Name:           fmt.Sprintf("skewsim-test-%d-container", time.Now().UnixNano()),
		Image:          image.Reference,
		NetworkMode:    network.Name,
		User:           "1000:1000",
		ReadOnlyRootfs: true,
		CapDrop:        []string{"ALL"},
		SecurityOpt:    []string{"no-new-privileges:true"},
		Command:        []string{"sh", "-c", "printf 'skewsim-integration'; exit 7"},
		MemoryBytes:    64 * 1024 * 1024,
		PidsLimit:      128,
		CPUs:           0.5,
		Tmpfs:          map[string]string{"/tmp": "size=64m,noexec,nosuid,nodev"},
	})
	if err != nil {
		t.Fatalf("CreateContainer: %v", err)
	}
	// Register cleanup immediately after the resource exists, before any
	// assertion can abort the test and leak the container.
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cleanupCancel()
		_ = runtime.StopContainer(cleanupCtx, container.ID, time.Second)
		if err := runtime.RemoveContainer(cleanupCtx, container.ID, true); err != nil {
			t.Errorf("cleanup container: %v", err)
		}
	})
	if container.Kind != oci.ObjectContainer || container.ID == "" || container.Name == "" {
		t.Fatalf("container resource = %+v", container)
	}

	if err := runtime.StartContainer(baseCtx, container.ID); err != nil {
		t.Fatalf("StartContainer: %v", err)
	}
	result, err := runtime.WaitContainer(baseCtx, container.ID)
	if err != nil {
		t.Fatalf("WaitContainer: %v", err)
	}
	if result.ExitCode != 7 {
		t.Errorf("exit code = %d, want 7", result.ExitCode)
	}
	if !result.OOMKnown {
		t.Error("OOMKnown = false for completed container")
	}

	info, err := runtime.InspectContainer(baseCtx, container.ID)
	if err != nil {
		t.Fatalf("InspectContainer: %v", err)
	}
	if info.Running {
		t.Error("container still running after wait")
	}
	if info.ExitCode != 7 {
		t.Errorf("inspect exit code = %d, want 7", info.ExitCode)
	}

	if err := runtime.RemoveContainer(baseCtx, container.ID, true); err != nil {
		t.Fatalf("RemoveContainer: %v", err)
	}
	if err := runtime.RemoveContainer(baseCtx, container.ID, true); err != nil {
		t.Fatalf("idempotent RemoveContainer: %v", err)
	}
}

func TestDockerRuntimeNetworkVolumeLifecycleIntegration(t *testing.T) {
	runtime := dockerRuntimeForTest(t)
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()

	base := fmt.Sprintf("skewsim-test-%d", time.Now().UnixNano())
	labels := map[string]string{
		"skewsim.test": "true",
	}

	network, err := runtime.CreateNetwork(ctx, oci.NetworkSpec{
		Name:     base + "-network",
		Internal: true,
		Labels:   labels,
	})
	if err != nil {
		t.Fatalf("CreateNetwork: %v", err)
	}
	// Register cleanup immediately after the resource exists, before any
	// assertion can abort the test and leak the network.
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cleanupCancel()
		if err := runtime.RemoveNetwork(cleanupCtx, network.ID); err != nil {
			t.Errorf("cleanup network: %v", err)
		}
	})
	if network.ID == "" || !strings.HasPrefix(network.Name, base) {
		t.Fatalf("network resource = %+v", network)
	}

	volume, err := runtime.CreateVolume(ctx, oci.VolumeSpec{
		Name:   base + "-volume",
		Labels: labels,
	})
	if err != nil {
		t.Fatalf("CreateVolume: %v", err)
	}
	// Register cleanup immediately after the resource exists, before any
	// assertion can abort the test and leak the volume.
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cleanupCancel()
		if err := runtime.RemoveVolume(cleanupCtx, volume.Name, true); err != nil {
			t.Errorf("cleanup volume: %v", err)
		}
	})
	if volume.ID == "" || volume.Name != base+"-volume" {
		t.Fatalf("volume resource = %+v", volume)
	}

	if err := runtime.RemoveNetwork(ctx, network.ID); err != nil {
		t.Fatalf("RemoveNetwork: %v", err)
	}
	if err := runtime.RemoveNetwork(ctx, network.ID); err != nil {
		t.Fatalf("idempotent RemoveNetwork: %v", err)
	}
	if err := runtime.RemoveVolume(ctx, volume.Name, true); err != nil {
		t.Fatalf("RemoveVolume: %v", err)
	}
	if err := runtime.RemoveVolume(ctx, volume.Name, true); err != nil {
		t.Fatalf("idempotent RemoveVolume: %v", err)
	}
}

// createIntegrationContainer creates a container and registers its cleanup
// immediately after creation, before any assertion can abort the test and
// leave the container behind.
func createIntegrationContainer(
	t *testing.T,
	runtime *oci.DockerRuntime,
	ctx context.Context,
	spec oci.ContainerSpec,
) oci.Resource {
	t.Helper()
	container, err := runtime.CreateContainer(ctx, spec)
	if err != nil {
		t.Fatalf("CreateContainer: %v", err)
	}
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cleanupCancel()
		_ = runtime.StopContainer(cleanupCtx, container.ID, time.Second)
		if err := runtime.RemoveContainer(cleanupCtx, container.ID, true); err != nil {
			t.Errorf("cleanup container: %v", err)
		}
	})
	return container
}

// logTestContainerSpec returns a hardened container spec for the log and
// exit-code integration tests.
func logTestContainerSpec(name, image string, command []string) oci.ContainerSpec {
	return oci.ContainerSpec{
		Name:           name,
		Image:          image,
		User:           "1000:1000",
		ReadOnlyRootfs: true,
		CapDrop:        []string{"ALL"},
		SecurityOpt:    []string{"no-new-privileges:true"},
		Command:        command,
		CPUs:           0.5,
		MemoryBytes:    64 * 1024 * 1024,
		PidsLimit:      128,
		Tmpfs:          map[string]string{"/tmp": "size=64m,noexec,nosuid,nodev"},
	}
}

func TestDockerRuntimeContainerLogsIntegration(t *testing.T) {
	runtime := dockerRuntimeForTest(t)
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()

	image, err := runtime.EnsureImage(ctx, oci.ImageSpec{Reference: "alpine:3.20"})
	if err != nil {
		t.Fatalf("EnsureImage: %v", err)
	}

	container := createIntegrationContainer(t, runtime, ctx, logTestContainerSpec(
		fmt.Sprintf("skewsim-test-%d-logs", time.Now().UnixNano()),
		image.Reference,
		[]string{"sh", "-c", "printf 'skewsim-stdout'; printf 'skewsim-stderr' 1>&2"},
	))
	if container.ID == "" {
		t.Fatal("container ID is empty")
	}

	if err := runtime.StartContainer(ctx, container.ID); err != nil {
		t.Fatalf("StartContainer: %v", err)
	}
	if _, err := runtime.WaitContainer(ctx, container.ID); err != nil {
		t.Fatalf("WaitContainer: %v", err)
	}

	logs, err := runtime.ReadContainerLogs(ctx, container.ID, oci.LogOptions{MaxBytesPerStream: 4096})
	if err != nil {
		t.Fatalf("ReadContainerLogs: %v", err)
	}
	if !strings.Contains(string(logs.Stdout), "skewsim-stdout") {
		t.Errorf("stdout = %q, want it to contain %q", logs.Stdout, "skewsim-stdout")
	}
	if strings.Contains(string(logs.Stdout), "skewsim-stderr") {
		t.Errorf("stdout = %q, want stderr content on a separate stream", logs.Stdout)
	}
	if !strings.Contains(string(logs.Stderr), "skewsim-stderr") {
		t.Errorf("stderr = %q, want it to contain %q", logs.Stderr, "skewsim-stderr")
	}
	if logs.StdoutTruncated || logs.StderrTruncated {
		t.Errorf("unexpected truncation: stdout=%v stderr=%v", logs.StdoutTruncated, logs.StderrTruncated)
	}
}

func TestDockerRuntimeContainerExitCodeIntegration(t *testing.T) {
	runtime := dockerRuntimeForTest(t)
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()

	image, err := runtime.EnsureImage(ctx, oci.ImageSpec{Reference: "alpine:3.20"})
	if err != nil {
		t.Fatalf("EnsureImage: %v", err)
	}

	container := createIntegrationContainer(t, runtime, ctx, logTestContainerSpec(
		fmt.Sprintf("skewsim-test-%d-exit", time.Now().UnixNano()),
		image.Reference,
		[]string{"sh", "-c", "exit 9"},
	))
	if container.ID == "" {
		t.Fatal("container ID is empty")
	}

	if err := runtime.StartContainer(ctx, container.ID); err != nil {
		t.Fatalf("StartContainer: %v", err)
	}
	result, err := runtime.WaitContainer(ctx, container.ID)
	if err != nil {
		t.Fatalf("WaitContainer: %v", err)
	}
	if result.ExitCode != 9 {
		t.Errorf("exit code = %d, want 9", result.ExitCode)
	}
}

func TestDockerRuntimeContainerLogsBoundedIntegration(t *testing.T) {
	runtime := dockerRuntimeForTest(t)
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()

	image, err := runtime.EnsureImage(ctx, oci.ImageSpec{Reference: "alpine:3.20"})
	if err != nil {
		t.Fatalf("EnsureImage: %v", err)
	}

	container := createIntegrationContainer(t, runtime, ctx, logTestContainerSpec(
		fmt.Sprintf("skewsim-test-%d-logs-bounded", time.Now().UnixNano()),
		image.Reference,
		[]string{
			"sh",
			"-c",
			"i=0; while [ $i -lt 100 ]; do printf '0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef'; i=$((i+1)); done",
		},
	))
	if container.ID == "" {
		t.Fatal("container ID is empty")
	}

	if err := runtime.StartContainer(ctx, container.ID); err != nil {
		t.Fatalf("StartContainer: %v", err)
	}
	if _, err := runtime.WaitContainer(ctx, container.ID); err != nil {
		t.Fatalf("WaitContainer: %v", err)
	}

	const limit = 64
	logs, err := runtime.ReadContainerLogs(ctx, container.ID, oci.LogOptions{MaxBytesPerStream: limit})
	if err != nil {
		t.Fatalf("ReadContainerLogs: %v", err)
	}
	if len(logs.Stdout) != limit {
		t.Errorf("stdout length = %d, want %d", len(logs.Stdout), limit)
	}
	if !logs.StdoutTruncated {
		t.Error("StdoutTruncated = false, want true")
	}
	if len(logs.Stderr) != 0 {
		t.Errorf("stderr = %q, want empty", logs.Stderr)
	}
	if logs.StderrTruncated {
		t.Error("StderrTruncated = true, want false")
	}
}
