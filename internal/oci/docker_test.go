package oci

import (
	"context"
	"errors"
	"math"
	"strconv"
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
		{Type: MountTmpfs, Target: "/scratch", TmpfsSizeBytes: sandboxMaxTmpfsBytes},
	})
	if err != nil {
		t.Fatalf("dockerMounts: %v", err)
	}
	if len(mounts) != 4 {
		t.Fatalf("mounts = %d, want 4", len(mounts))
	}
	if mounts[3].Type != mount.TypeTmpfs || mounts[3].TmpfsOptions == nil || mounts[3].TmpfsOptions.SizeBytes != sandboxMaxTmpfsBytes {
		t.Errorf("bounded tmpfs mount = %+v", mounts[3])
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

	for i, specs := range [][]MountSpec{
		{{Type: MountBind, Target: "/x"}},
		{{Type: MountBind, Source: "/source", Target: "/target"}},
		{{Type: MountBind, Source: "/source", Target: "relative"}},
		{{Type: MountBind, Source: "/source", Target: "/target/", ReadOnly: true}},
		{{Type: MountBind, Source: "/source", Target: "/target"}},
		{{Type: MountVolume, Source: "cache", Target: "/cache"}},
		{{Type: MountBind, Source: "/run/secret.sock", Target: "/agent.sock", ReadOnly: true}},
		{{Type: MountBind, Source: `C:\host\pipe.sock`, Target: "/agent.sock", ReadOnly: true}},
		{{Type: MountBind, Source: "/source", Target: "/target", ReadOnly: true, BindPropagation: "rshared"}},
		{{Type: MountBind, Source: "/source", Target: "/proc", ReadOnly: true}},
		{{Type: MountBind, Source: "/source", Target: "/", ReadOnly: true}},
		{{Type: MountBind, Source: "/source", Target: "/sys", ReadOnly: true}},
		{{Type: MountBind, Source: "/source", Target: "/dev", ReadOnly: true}},
		{{Type: MountVolume, Source: "one", Target: "/data", ReadOnly: true}, {Type: MountVolume, Source: "two", Target: "/data", ReadOnly: true}},
		{{Type: MountVolume, Source: "one", Target: "/data", ReadOnly: true}, {Type: MountVolume, Source: "two", Target: "/data/nested", ReadOnly: true}},
		{{Type: MountVolume, Source: "one", Target: "/data/nested", ReadOnly: true}, {Type: MountVolume, Source: "two", Target: "/data", ReadOnly: true}},
		{{Type: MountVolume, Source: "one\x00", Target: "/data", ReadOnly: true}},
		{{Type: MountVolume, Source: "one", Target: "/data\x00", ReadOnly: true}},
		{{Type: MountVolume, Source: "x"}},
		{{Type: "nfs", Target: "/x"}},
		{{Type: MountTmpfs, Target: "/scratch", TmpfsSizeBytes: -1}},
		{{Type: MountTmpfs, Target: "/scratch"}},
		{{Type: MountTmpfs, Target: "/scratch", TmpfsSizeBytes: sandboxMaxTmpfsBytes + 1}},
		{{Type: MountVolume, Source: "cache", Target: "/data", ReadOnly: true}, {Type: MountTmpfs, Target: "/data/nested", TmpfsSizeBytes: 1024}},
	} {
		if _, err := dockerMounts(specs); err == nil {
			t.Errorf("invalid mount set %d accepted: %+v", i, specs)
		}
	}
}

func TestParseByteSize(t *testing.T) {
	sandboxMax := int64(sandboxMaxTmpfsBytes)
	accepted := []struct {
		value string
		want  int64
	}{
		{"512", 512},
		{"512b", 512},
		{"1k", 1024},
		{"1kb", 1024},
		{"1kib", 1024},
		{"64m", 64 * 1024 * 1024},
		{"512m", sandboxMax},
		{"512mb", sandboxMax},
		{"512mib", sandboxMax},
		{" 512m ", sandboxMax},
		{"512M", sandboxMax},
	}
	for _, test := range accepted {
		got, err := parseByteSize(test.value)
		if err != nil {
			t.Errorf("parseByteSize(%q) error = %v, want %d", test.value, err, test.want)
			continue
		}
		if got != test.want {
			t.Errorf("parseByteSize(%q) = %d, want %d", test.value, got, test.want)
		}
	}

	rejected := []struct {
		value string
		why   string
	}{
		{"600m", "final value is 600 MiB, above the 512 MiB bound"},
		{"1024g", "final value is 1 TiB, above the bound"},
		{"1t", "final value is 1 TiB, above the bound"},
		{"1tb", "final value is 1 TiB, above the bound"},
		{"8t", "final value is 8 TiB, above the bound"},
		{strconv.FormatInt(sandboxMax+1, 10), "byte value above the bound"},
		{"0", "size must be greater than zero"},
		{"-1", "no numeric token"},
		{"+512", "no numeric token"},
		{".5m", "no numeric token"},
		{"sixty-four", "no numeric token"},
		{"99999999999999999999", "numeric token too large to parse"},
		{"9223372036854775807", "numeric token parses but exceeds the bound"},
		{"1e", "unsupported unit"},
		{"64q", "unsupported unit"},
		{"m=64", "no numeric token"},
	}
	for _, test := range rejected {
		got, err := parseByteSize(test.value)
		if err == nil {
			t.Errorf("parseByteSize(%q) = %d, want rejection (%s)", test.value, got, test.why)
			continue
		}
		if got != 0 {
			t.Errorf("parseByteSize(%q) returned %d alongside an error", test.value, got)
		}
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
	// Policy validation precedes the client, so a rejected definition is never
	// reported as an unavailable runtime even for an uninitialized adapter.
	if _, err := runtime.CreateContainer(ctx, ContainerSpec{Name: "c", Image: "i"}); !IsKind(err, FailureSandboxPolicy) {
		t.Errorf("CreateContainer error = %v, want FailureSandboxPolicy", err)
	}
	if _, err := runtime.CreateContainer(ctx, hardenedContainerSpec()); !IsKind(err, FailureRuntimeUnavailable) {
		t.Errorf("CreateContainer error = %v, want FailureRuntimeUnavailable", err)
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

// hardenedContainerSpec is a definition that satisfies the sandbox contract.
func hardenedContainerSpec() ContainerSpec {
	return ContainerSpec{
		Name:           "build-1",
		Image:          "alpine:3.20",
		User:           "1000:1000",
		ReadOnlyRootfs: true,
		CapDrop:        []string{"all"},
		SecurityOpt:    []string{"no-new-privileges:true", "seccomp=/etc/seccomp-policy.json"},
		MemoryBytes:    128 * 1024 * 1024,
		PidsLimit:      256,
		CPUs:           0.5,
	}
}

func TestCreateContainerAcceptsHardenedDefinitions(t *testing.T) {
	runtime, err := NewDocker(DockerOptions{Host: "unix:///definitely-not-a-real-docker.sock"})
	if err != nil {
		t.Fatalf("NewDocker: %v", err)
	}
	ctx := context.Background()

	accepted := func(name string, spec ContainerSpec) {
		t.Helper()
		_, createErr := runtime.CreateContainer(ctx, spec)
		if createErr == nil {
			t.Errorf("%s: definition was rejected", name)
			return
		}
		if IsKind(createErr, FailureSandboxPolicy) {
			t.Errorf("%s: valid definition rejected by sandbox policy: %v", name, createErr)
			return
		}
		// The host is a socket that cannot exist, so reaching the daemon call
		// proves policy validation passed.
		if !IsKind(createErr, FailureRuntimeUnavailable) {
			t.Errorf("%s: unexpected classification %v", name, createErr)
		}
	}

	base := hardenedContainerSpec()
	accepted("hardened defaults", base)

	spec := base
	spec.Tmpfs = map[string]string{"/tmp": "size=64m,noexec,nosuid,nodev"}
	accepted("bounded tmpfs", spec)

	spec = base
	spec.Mounts = []MountSpec{
		{Type: MountBind, Source: "/host/source", Target: "/workspace/source", ReadOnly: true, BindPropagation: "rprivate"},
		{Type: MountVolume, Source: "cache", Target: "/cache", ReadOnly: true},
		{Type: MountTmpfs, Target: "/scratch", TmpfsSizeBytes: 1024 * 1024},
	}
	accepted("read-only mounts", spec)

	spec = base
	spec.CapDrop = []string{"NET_ADMIN", "ALL"}
	spec.SecurityOpt = []string{"seccomp=/etc/seccomp-policy.json", "no-new-privileges:true", "apparmor=docker-default"}
	accepted("case-insensitive capability drop", spec)

	spec = base
	spec.NetworkMode = "bridge"
	accepted("bridge network", spec)

	spec = base
	spec.Tmpfs = map[string]string{"/tmp": "size=512m"}
	accepted("maximum tmpfs size", spec)

	// Distinct tmpfs map targets, tmpfs mounts, and read-only mounts must not
	// trip the cross-target conflict check.
	spec = base
	spec.Tmpfs = map[string]string{"/tmp": "size=64m,noexec,nosuid,nodev"}
	spec.Mounts = []MountSpec{
		{Type: MountBind, Source: "/host/source", Target: "/workspace/source", ReadOnly: true, BindPropagation: "rprivate"},
		{Type: MountTmpfs, Target: "/scratch", TmpfsSizeBytes: sandboxMaxTmpfsBytes},
	}
	accepted("non-overlapping tmpfs and mounts", spec)
}

func TestCreateContainerRejectsUnsafeDefinitions(t *testing.T) {
	runtime, err := NewDocker(DockerOptions{Host: "unix:///definitely-not-a-real-docker.sock"})
	if err != nil {
		t.Fatalf("NewDocker: %v", err)
	}

	unsafe := []struct {
		name   string
		mutate func(*ContainerSpec)
	}{
		{"privileged mode", func(s *ContainerSpec) { s.Privileged = true }},
		{"missing name", func(s *ContainerSpec) { s.Name = "" }},
		{"blank name", func(s *ContainerSpec) { s.Name = "   " }},
		{"NUL in name", func(s *ContainerSpec) { s.Name = "build\x001" }},
		{"empty image", func(s *ContainerSpec) { s.Image = "" }},
		{"NUL in image", func(s *ContainerSpec) { s.Image = "alpine\x00:3.20" }},
		{"NUL in command", func(s *ContainerSpec) { s.Command = []string{"sh", "-c", "echo\x00hi"} }},
		{"NUL in entrypoint", func(s *ContainerSpec) { s.Entrypoint = []string{"/bin/sh\x00"} }},
		{"blank user", func(s *ContainerSpec) { s.User = "  " }},
		{"root user", func(s *ContainerSpec) { s.User = "0:0" }},
		{"root uid", func(s *ContainerSpec) { s.User = "0:1000" }},
		{"root gid", func(s *ContainerSpec) { s.User = "1000:0" }},
		{"named user", func(s *ContainerSpec) { s.User = "builder:builders" }},
		{"uid only", func(s *ContainerSpec) { s.User = "1000" }},
		{"extra user component", func(s *ContainerSpec) { s.User = "1000:1000:1000" }},
		{"negative uid", func(s *ContainerSpec) { s.User = "-1:1000" }},
		{"signed uid", func(s *ContainerSpec) { s.User = "+1000:1000" }},
		{"non-numeric gid", func(s *ContainerSpec) { s.User = "1000:groups" }},
		{"padded user", func(s *ContainerSpec) { s.User = " 1000:1000 " }},
		{"NUL in user", func(s *ContainerSpec) { s.User = "1000:1000\x00" }},
		{"writable root filesystem", func(s *ContainerSpec) { s.ReadOnlyRootfs = false }},
		{"missing capability drop", func(s *ContainerSpec) { s.CapDrop = []string{"NET_ADMIN"} }},
		{"empty capability drop", func(s *ContainerSpec) { s.CapDrop = nil }},
		{"single capability name", func(s *ContainerSpec) { s.CapDrop = []string{"all the things"} }},
		{"security option grants capability", func(s *ContainerSpec) {
			s.SecurityOpt = append([]string{s.SecurityOpt[0]}, "cap-add=NET_ADMIN")
		}},
		{"security option grants all capabilities", func(s *ContainerSpec) {
			s.SecurityOpt = append([]string{s.SecurityOpt[0]}, "capabilities=all")
		}},
		{"missing no-new-privileges", func(s *ContainerSpec) {
			s.SecurityOpt = []string{"seccomp=/etc/seccomp-policy.json"}
		}},
		{"no-new-privileges disabled", func(s *ContainerSpec) {
			s.SecurityOpt = []string{"no-new-privileges:false"}
		}},
		{"malformed no-new-privileges", func(s *ContainerSpec) {
			s.SecurityOpt = []string{"no-new-privileges"}
		}},
		{"empty no-new-privileges", func(s *ContainerSpec) {
			s.SecurityOpt = []string{"no-new-privileges:"}
		}},
		{"seccomp unconfined", func(s *ContainerSpec) {
			s.SecurityOpt = append([]string{s.SecurityOpt[0]}, "seccomp=unconfined")
		}},
		{"seccomp unconfined colon", func(s *ContainerSpec) {
			s.SecurityOpt = append([]string{s.SecurityOpt[0]}, "seccomp:unconfined")
		}},
		{"seccomp unconfined case", func(s *ContainerSpec) {
			s.SecurityOpt = append([]string{s.SecurityOpt[0]}, "SECCOMP=UNCONFINED")
		}},
		{"host network", func(s *ContainerSpec) { s.NetworkMode = "host" }},
		{"host namespace network", func(s *ContainerSpec) { s.NetworkMode = "host:builder" }},
		{"default network", func(s *ContainerSpec) { s.NetworkMode = "default" }},
		{"container namespace network", func(s *ContainerSpec) { s.NetworkMode = "container:other" }},
		{"zero memory", func(s *ContainerSpec) { s.MemoryBytes = 0 }},
		{"negative memory", func(s *ContainerSpec) { s.MemoryBytes = -1 }},
		{"oversized memory", func(s *ContainerSpec) { s.MemoryBytes = 4*1024*1024*1024 + 1 }},
		{"zero pids", func(s *ContainerSpec) { s.PidsLimit = 0 }},
		{"oversized pids", func(s *ContainerSpec) { s.PidsLimit = 513 }},
		{"zero cpus", func(s *ContainerSpec) { s.CPUs = 0 }},
		{"negative cpus", func(s *ContainerSpec) { s.CPUs = -0.5 }},
		{"oversized cpus", func(s *ContainerSpec) { s.CPUs = 4.5 }},
		{"NaN cpus", func(s *ContainerSpec) { s.CPUs = math.NaN() }},
		{"infinite cpus", func(s *ContainerSpec) { s.CPUs = math.Inf(1) }},
		{"negative infinite cpus", func(s *ContainerSpec) { s.CPUs = math.Inf(-1) }},
		{"relative tmpfs target", func(s *ContainerSpec) {
			s.Tmpfs = map[string]string{"tmp": "size=64m"}
		}},
		{"uncleaned tmpfs target", func(s *ContainerSpec) {
			s.Tmpfs = map[string]string{"/tmp/": "size=64m"}
		}},
		{"root tmpfs target", func(s *ContainerSpec) {
			s.Tmpfs = map[string]string{"/": "size=64m"}
		}},
		{"protected tmpfs target", func(s *ContainerSpec) {
			s.Tmpfs = map[string]string{"/proc": "size=64m"}
		}},
		{"etc tmpfs target", func(s *ContainerSpec) {
			s.Tmpfs = map[string]string{"/etc": "size=64m"}
		}},
		{"empty tmpfs options", func(s *ContainerSpec) {
			s.Tmpfs = map[string]string{"/tmp": ""}
		}},
		{"blank tmpfs option", func(s *ContainerSpec) {
			s.Tmpfs = map[string]string{"/tmp": "size=64m,"}
		}},
		{"tmpfs without size", func(s *ContainerSpec) {
			s.Tmpfs = map[string]string{"/tmp": "noexec"}
		}},
		{"tmpfs with two sizes", func(s *ContainerSpec) {
			s.Tmpfs = map[string]string{"/tmp": "size=64m,size=128m"}
		}},
		{"tmpfs zero size", func(s *ContainerSpec) {
			s.Tmpfs = map[string]string{"/tmp": "size=0"}
		}},
		{"tmpfs oversized", func(s *ContainerSpec) {
			s.Tmpfs = map[string]string{"/tmp": "size=600m"}
		}},
		{"tmpfs size 1t", func(s *ContainerSpec) {
			s.Tmpfs = map[string]string{"/tmp": "size=1t"}
		}},
		{"tmpfs size 1024g", func(s *ContainerSpec) {
			s.Tmpfs = map[string]string{"/tmp": "size=1024g"}
		}},
		{"tmpfs size token too large", func(s *ContainerSpec) {
			s.Tmpfs = map[string]string{"/tmp": "size=99999999999999999999"}
		}},
		{"tmpfs unparsable size", func(s *ContainerSpec) {
			s.Tmpfs = map[string]string{"/tmp": "size=sixty-four"}
		}},
		{"tmpfs unit without size", func(s *ContainerSpec) {
			s.Tmpfs = map[string]string{"/tmp": "m=64"}
		}},
		{"tmpfs suid option", func(s *ContainerSpec) {
			s.Tmpfs = map[string]string{"/tmp": "size=64m,suid"}
		}},
		{"tmpfs dev option", func(s *ContainerSpec) {
			s.Tmpfs = map[string]string{"/tmp": "size=64m,dev"}
		}},
		{"relative mount target", func(s *ContainerSpec) {
			s.Mounts = []MountSpec{{Type: MountVolume, Source: "cache", Target: "cache"}}
		}},
		{"uncleaned mount target", func(s *ContainerSpec) {
			s.Mounts = []MountSpec{{Type: MountVolume, Source: "cache", Target: "/cache/", ReadOnly: true}}
		}},
		{"missing mount target", func(s *ContainerSpec) {
			s.Mounts = []MountSpec{{Type: MountVolume, Source: "cache"}}
		}},
		{"protected mount target", func(s *ContainerSpec) {
			s.Mounts = []MountSpec{{Type: MountVolume, Source: "cache", Target: "/proc", ReadOnly: true}}
		}},
		{"duplicate mount target", func(s *ContainerSpec) {
			s.Mounts = []MountSpec{
				{Type: MountVolume, Source: "one", Target: "/data", ReadOnly: true},
				{Type: MountVolume, Source: "two", Target: "/data", ReadOnly: true},
			}
		}},
		{"nested mount target", func(s *ContainerSpec) {
			s.Mounts = []MountSpec{
				{Type: MountVolume, Source: "one", Target: "/data", ReadOnly: true},
				{Type: MountVolume, Source: "two", Target: "/data/children", ReadOnly: true},
			}
		}},
		{"writable bind mount", func(s *ContainerSpec) {
			s.Mounts = []MountSpec{{Type: MountBind, Source: "/host/source", Target: "/workspace/source"}}
		}},
		{"writable volume mount", func(s *ContainerSpec) {
			s.Mounts = []MountSpec{{Type: MountVolume, Source: "cache", Target: "/cache"}}
		}},
		{"unsafe bind propagation", func(s *ContainerSpec) {
			s.Mounts = []MountSpec{{Type: MountBind, Source: "/host/source", Target: "/workspace/source", ReadOnly: true, BindPropagation: "rshared"}}
		}},
		{"missing bind source", func(s *ContainerSpec) {
			s.Mounts = []MountSpec{{Type: MountBind, Target: "/workspace/source", ReadOnly: true}}
		}},
		{"missing volume source", func(s *ContainerSpec) {
			s.Mounts = []MountSpec{{Type: MountVolume, Target: "/cache", ReadOnly: true}}
		}},
		{"socket bind source", func(s *ContainerSpec) {
			s.Mounts = []MountSpec{{Type: MountBind, Source: "/run/secrets/agent.sock", Target: "/agent.sock", ReadOnly: true}}
		}},
		{"unsupported mount type", func(s *ContainerSpec) {
			s.Mounts = []MountSpec{{Type: MountType("nfs"), Target: "/cache", ReadOnly: true}}
		}},
		{"tmpfs mount without size", func(s *ContainerSpec) {
			s.Mounts = []MountSpec{{Type: MountTmpfs, Target: "/scratch"}}
		}},
		{"tmpfs mount oversized", func(s *ContainerSpec) {
			s.Mounts = []MountSpec{{Type: MountTmpfs, Target: "/scratch", TmpfsSizeBytes: sandboxMaxTmpfsBytes + 1}}
		}},
		{"identical tmpfs and mount target", func(s *ContainerSpec) {
			s.Tmpfs = map[string]string{"/scratch": "size=64m"}
			s.Mounts = []MountSpec{{Type: MountTmpfs, Target: "/scratch", TmpfsSizeBytes: 64 * 1024 * 1024}}
		}},
		{"nested tmpfs under mount", func(s *ContainerSpec) {
			s.Tmpfs = map[string]string{"/data/cache": "size=64m"}
			s.Mounts = []MountSpec{{Type: MountVolume, Source: "cache", Target: "/data", ReadOnly: true}}
		}},
		{"nested mount under tmpfs", func(s *ContainerSpec) {
			s.Tmpfs = map[string]string{"/data": "size=64m"}
			s.Mounts = []MountSpec{{Type: MountVolume, Source: "cache", Target: "/data/cache", ReadOnly: true}}
		}},
		{"empty seccomp profile", func(s *ContainerSpec) {
			s.SecurityOpt = append([]string{s.SecurityOpt[0]}, "seccomp=")
		}},
		{"empty seccomp profile colon", func(s *ContainerSpec) {
			s.SecurityOpt = append([]string{s.SecurityOpt[0]}, "seccomp:")
		}},
		{"apparmor unconfined", func(s *ContainerSpec) {
			s.SecurityOpt = append([]string{s.SecurityOpt[0]}, "apparmor=unconfined")
		}},
		{"apparmor unconfined case variant", func(s *ContainerSpec) {
			s.SecurityOpt = append([]string{s.SecurityOpt[0]}, "AppArmor=UNCONFINED")
		}},
		{"empty apparmor profile", func(s *ContainerSpec) {
			s.SecurityOpt = append([]string{s.SecurityOpt[0]}, "apparmor=")
		}},
	}

	for _, test := range unsafe {
		spec := hardenedContainerSpec()
		test.mutate(&spec)
		_, createErr := runtime.CreateContainer(context.Background(), spec)
		if createErr == nil {
			t.Errorf("%s: definition was accepted", test.name)
			continue
		}
		if !IsKind(createErr, FailureSandboxPolicy) {
			t.Errorf("%s: error %v, want FailureSandboxPolicy", test.name, createErr)
			continue
		}
		if IsKind(createErr, FailureRuntimeUnavailable) {
			t.Errorf("%s: judged unsafe definition masked as daemon failure: %v", test.name, createErr)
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
