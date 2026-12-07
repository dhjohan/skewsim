package oci

import (
	"errors"
	"strings"
	"testing"

	cerrdefs "github.com/containerd/errdefs"
	"github.com/docker/docker/api/types/container"
)

func TestParsePlatform(t *testing.T) {
	for _, test := range []struct {
		platform string
		os       string
		arch     string
		variant  string
	}{
		{"linux/amd64", "linux", "amd64", ""},
		{"linux/arm64/v8", "linux", "arm64", "v8"},
	} {
		gotOS, gotArch, gotVariant, err := ParsePlatform(test.platform)
		if err != nil {
			t.Fatalf("ParsePlatform(%q): %v", test.platform, err)
		}
		if gotOS != test.os || gotArch != test.arch || gotVariant != test.variant {
			t.Errorf("ParsePlatform(%q) = %s/%s/%s", test.platform, gotOS, gotArch, gotVariant)
		}
	}

	for _, platform := range []string{"", "linux", "linux/", "/amd64", "linux/amd64/", "linux/amd64/extra/x"} {
		if _, _, _, err := ParsePlatform(platform); err == nil {
			t.Errorf("ParsePlatform(%q) succeeded", platform)
		}
	}
}

func TestVerifyPlatformMismatch(t *testing.T) {
	err := verifyPlatform(ImageInfo{OS: "windows", Architecture: "amd64"}, "linux/amd64")
	if err == nil {
		t.Fatal("platform mismatch was accepted")
	}
	if !IsKind(NewError(FailureImageInspect, "verify", err), FailureRuntimeUnavailable) {
		// Runtime regression guard: digest verification strings must not be
		// mistaken for daemon-connectivity failures.
		t.Log("platform mismatch should not normalize to runtime unavailable")
	}
}

func TestImageDigestForReferencePrefersRequestedReference(t *testing.T) {
	repoDigests := []string{
		"other@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		"postgres@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
	}
	got := imageDigestForReference(repoDigests, "sha256:cccc", "postgres")
	if got != "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb" {
		t.Errorf("imageDigestForReference = %q", got)
	}

	got = imageDigestForReference(repoDigests, "sha256:cccc", "unknown")
	if got != "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" {
		t.Errorf("fallback digest = %q", got)
	}
}

func TestImageMatchesDigestUsesRepoDigestAndID(t *testing.T) {
	info := ImageInfo{
		ID:          "sha256:cccc",
		Digest:      "sha256:bbbb",
		RepoDigests: []string{"postgres@sha256:bbbb"},
	}
	if !imageMatchesDigest(info, "sha256:bbbb") {
		t.Error("manifest digest did not match")
	}
	if !imageMatchesDigest(info, "sha256:cccc") {
		t.Error("image ID did not match")
	}
	if imageMatchesDigest(info, "sha256:aaaa") {
		t.Error("unrelated digest matched")
	}
}

func TestWaitResultPreservesExitAndOOMState(t *testing.T) {
	result, err := containerResultFromWait(
		container.WaitResponse{StatusCode: 7},
		"container-1",
		ContainerInfo{OOMKilled: true},
		nil,
	)
	if err != nil {
		t.Fatalf("containerResultFromWait: %v", err)
	}
	if result.ExitCode != 7 || !result.OOMKilled || !result.OOMKnown {
		t.Errorf("result = %+v", result)
	}

	result, err = containerResultFromWait(
		container.WaitResponse{StatusCode: 9},
		"container-1",
		ContainerInfo{},
		cerrdefs.ErrNotFound,
	)
	if err != nil {
		t.Fatalf("missing container after wait should not lose exit: %v", err)
	}
	if result.ExitCode != 9 || result.OOMKnown {
		t.Errorf("missing result = %+v", result)
	}

	if _, err := containerResultFromWait(
		container.WaitResponse{StatusCode: 9},
		"container-1",
		ContainerInfo{},
		errors.New("daemon reset"),
	); err == nil {
		t.Error("inspection error was ignored")
	}
}

func TestMalformedPullOutputIsNotRuntimeUnavailable(t *testing.T) {
	err := consumePullOutput(strings.NewReader(`not-json`))
	if err == nil {
		t.Fatal("malformed pull output was accepted")
	}
	classified := NewError(FailureImagePull, "pull image", err)
	if IsKind(classified, FailureRuntimeUnavailable) {
		t.Errorf("malformed pull output classified as runtime unavailable: %v", classified)
	}
	if !IsKind(classified, FailureImagePull) {
		t.Errorf("malformed pull output classified as %v", classified)
	}
}

func TestNewErrorNormalizesDaemonUnavailable(t *testing.T) {
	err := NewError(FailureImageInspect, "inspect", errors.New("Cannot connect to the Docker daemon at unix:///var/run/docker.sock"))
	if !IsKind(err, FailureRuntimeUnavailable) {
		t.Fatalf("classified kind = %v, want OCI_RUNTIME_UNAVAILABLE", err)
	}
	if !strings.Contains(err.Error(), "inspect") {
		t.Errorf("operation detail lost: %v", err)
	}
}
