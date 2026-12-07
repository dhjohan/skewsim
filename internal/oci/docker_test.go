package oci

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/moby/moby/api/types/mount"
)

func TestConsumePullOutputSuccess(t *testing.T) {
	stream := strings.NewReader(`{"status":"Pulling from library/postgres"}
{"status":"Download complete"}
`)
	if err := consumePullOutput(stream); err != nil {
		t.Fatalf("consumePullOutput: %v", err)
	}
}

func TestConsumePullOutputReportsStreamError(t *testing.T) {
	stream := strings.NewReader(`{"status":"Pulling"}
{"error":"manifest unknown","errorDetail":{"message":"manifest unknown"}}
`)
	err := consumePullOutput(stream)
	if err == nil || !strings.Contains(err.Error(), "manifest unknown") {
		t.Fatalf("error = %v, want stream error", err)
	}
}

func TestConsumePullOutputRejectsMalformedJSON(t *testing.T) {
	err := consumePullOutput(strings.NewReader(`not-json`))
	if err == nil {
		t.Fatal("malformed pull output was accepted")
	}
}

func TestImageDigestAndMatching(t *testing.T) {
	info := ImageInfo{
		ID:          "sha256:image-id",
		Digest:      "sha256:manifest-digest",
		RepoDigests: []string{"postgres@sha256:manifest-digest"},
	}
	if got := imageDigestForReference(info.RepoDigests, info.ID, "postgres"); got != "sha256:manifest-digest" {
		t.Errorf("imageDigestForReference = %q", got)
	}
	for _, expected := range []string{
		"sha256:image-id",
		"sha256:manifest-digest",
		"postgres@sha256:manifest-digest",
	} {
		if !imageMatchesDigest(info, expected) {
			t.Errorf("digest %q did not match", expected)
		}
	}
	if imageMatchesDigest(info, "sha256:other") {
		t.Error("unrelated digest matched")
	}
}

func TestDockerMountsMapsAndValidates(t *testing.T) {
	mounts, err := dockerMounts([]MountSpec{
		{Type: MountBind, Source: "/host/source", Target: "/workspace/source", ReadOnly: true, BindPropagation: "rprivate"},
		{Type: MountVolume, Source: "cache", Target: "/cache", ReadOnly: true},
		{Type: MountTmpfs, Target: "/tmp", TmpfsSizeBytes: 1024},
	})
	if err != nil {
		t.Fatalf("dockerMounts: %v", err)
	}
	if len(mounts) != 3 {
		t.Fatalf("mounts = %d, want 3", len(mounts))
	}
	if mounts[0].Type != mount.TypeBind || !mounts[0].ReadOnly {
		t.Errorf("bind mount = %+v", mounts[0])
	}
	if mounts[1].Type != mount.TypeVolume {
		t.Errorf("volume mount = %+v", mounts[1])
	}
	if mounts[2].Type != mount.TypeTmpfs || mounts[2].TmpfsOptions == nil {
		t.Errorf("tmpfs mount = %+v", mounts[2])
	}

	if _, err := dockerMounts([]MountSpec{{Type: MountBind, Target: "/x"}}); err == nil {
		t.Error("bind mount without source was accepted")
	}
	if _, err := dockerMounts([]MountSpec{{Type: MountVolume, Source: "x"}}); err == nil {
		t.Error("mount without target was accepted")
	}
	if _, err := dockerMounts([]MountSpec{{Type: "nfs", Target: "/x"}}); err == nil {
		t.Error("unsupported mount type was accepted")
	}
	if _, err := dockerMounts([]MountSpec{{Type: MountBind, Source: "/source", Target: "/target", BindPropagation: "rshared"}}); err == nil {
		t.Error("unsafe bind propagation was accepted")
	}
}

func TestZeroDockerRuntimeFailsClosed(t *testing.T) {
	runtime := &DockerRuntime{}
	ctx := context.Background()
	if _, err := runtime.EnsureImage(ctx, ImageSpec{Reference: "alpine:3.20"}); !IsKind(err, FailureRuntimeUnavailable) {
		t.Errorf("EnsureImage error = %v, want FailureRuntimeUnavailable", err)
	}
	if err := runtime.StartContainer(ctx, "container-id"); !IsKind(err, FailureRuntimeUnavailable) {
		t.Errorf("StartContainer error = %v, want FailureRuntimeUnavailable", err)
	}
	if _, err := runtime.WaitContainer(ctx, "container-id"); !IsKind(err, FailureRuntimeUnavailable) {
		t.Errorf("WaitContainer error = %v, want FailureRuntimeUnavailable", err)
	}
}

func TestNewDockerDoesNotContactDaemon(t *testing.T) {
	runtime, err := NewDocker(DockerOptions{Host: "unix:///definitely-not-a-real-docker.sock"})
	if err != nil {
		t.Fatalf("NewDocker: %v", err)
	}
	if runtime.Name() != "docker" {
		t.Errorf("Name = %q", runtime.Name())
	}
	if err := runtime.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
}

func TestCreateContainerRejectsUnsafeDefinitions(t *testing.T) {
	runtime, err := NewDocker(DockerOptions{Host: "unix:///definitely-not-a-real-docker.sock"})
	if err != nil {
		t.Fatalf("NewDocker: %v", err)
	}

	unsafe := []ContainerSpec{
		{Name: "container", Image: "image", Privileged: true},
		{Name: "container", Image: "image", NetworkMode: "host", MemoryBytes: 1, PidsLimit: 1, CPUs: 1},
		{Name: "container", Image: "image", MemoryBytes: 0, PidsLimit: 1, CPUs: 1},
		{Name: "container", Image: "image", MemoryBytes: 1, PidsLimit: 0, CPUs: 1},
		{Name: "container", Image: "image", MemoryBytes: 1, PidsLimit: 1, CPUs: 0},
		{Name: "container", Image: "image", Mounts: []MountSpec{{Type: MountBind, Source: "/source", Target: "/target", BindPropagation: "rshared"}}},
	}
	for i, spec := range unsafe {
		if _, err := runtime.CreateContainer(context.Background(), spec); err == nil {
			t.Errorf("unsafe container %d accepted", i)
		} else if IsKind(err, FailureRuntimeUnavailable) {
			t.Errorf("unsafe container %d classified as daemon unavailable: %v", i, err)
		}
	}
}

func TestSecurityOptionDetection(t *testing.T) {
	if !securityOptionHas([]string{"name=rootless", "name=seccomp,profile=builtin"}, "rootless") {
		t.Error("rootless option not detected")
	}
	if securityOptionHas([]string{"name=apparmor"}, "rootless") {
		t.Error("rootless false positive")
	}
	if !hasSeccomp([]string{"name=seccomp,profile=builtin"}) {
		t.Error("seccomp not detected")
	}
	if hasSeccomp([]string{"name=seccomp,profile=unconfined"}) {
		t.Error("unconfined seccomp marked available")
	}
}

func TestClassifiedErrorsAreComparable(t *testing.T) {
	err := NewError(FailureImagePull, "pull", errors.New("rate limited"))
	if !IsKind(err, FailureImagePull) {
		t.Fatalf("IsKind = false for %v", err)
	}
	if IsKind(err, FailureRuntimeUnavailable) {
		t.Fatal("wrong kind matched")
	}
}
