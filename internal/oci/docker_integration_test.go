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
	if network.ID == "" || !strings.HasPrefix(network.Name, base) {
		t.Fatalf("network resource = %+v", network)
	}
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cleanupCancel()
		if err := runtime.RemoveNetwork(cleanupCtx, network.ID); err != nil {
			t.Errorf("cleanup network: %v", err)
		}
	})

	volume, err := runtime.CreateVolume(ctx, oci.VolumeSpec{
		Name:   base + "-volume",
		Labels: labels,
	})
	if err != nil {
		t.Fatalf("CreateVolume: %v", err)
	}
	if volume.ID == "" || volume.Name != base+"-volume" {
		t.Fatalf("volume resource = %+v", volume)
	}
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cleanupCancel()
		if err := runtime.RemoveVolume(cleanupCtx, volume.Name, true); err != nil {
			t.Errorf("cleanup volume: %v", err)
		}
	})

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
