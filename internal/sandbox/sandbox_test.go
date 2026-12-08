package sandbox_test

import (
	"context"
	"maps"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/dhjohan/skewsim/internal/oci"
	"github.com/dhjohan/skewsim/internal/sandbox"
)

const (
	testRunID     = "run_0123456789abcdef"
	testComponent = "build.base"
	testUser      = "1000:1000"
)

// validSpec is a spec that satisfies the complete sandbox policy. Every
// rejection test mutates one field of it.
func validSpec(t *testing.T) sandbox.SandboxSpec {
	t.Helper()

	root := t.TempDir()
	cacheRoot := filepath.Join(root, "caches")
	mustMkdirAll(t, filepath.Join(root, "source", "app", "nested"))
	mustMkdirAll(t, filepath.Join(cacheRoot, "gomodcache"))

	return sandbox.SandboxSpec{
		RunID:     testRunID,
		Component: testComponent,
		Image: oci.ImageSpec{
			Reference: "alpine:3.20",
			Platform:  "linux/amd64",
		},
		Command:    []string{"/bin/sh", "-c", "echo skewsim"},
		Entrypoint: []string{"/bin/sh"},
		User:       testUser,
		WorkingDir: "/workspace/scratch/build",
		Source: sandbox.SourceSpec{
			Root:         root,
			RelativePath: "source/app",
		},
		Caches: []sandbox.CacheSpec{
			{Root: cacheRoot, Name: "gomodcache"},
		},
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

func mustResolvePath(t *testing.T, dir string) string {
	t.Helper()
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatalf("EvalSymlinks %s: %v", dir, err)
	}
	return resolved
}

func requireSandboxPolicyViolation(t *testing.T, name string, err error) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s: spec was accepted", name)
	}
	if !oci.IsKind(err, oci.FailureSandboxPolicy) {
		t.Fatalf("%s: error = %v, want %s", name, err, oci.FailureSandboxPolicy)
	}
}

func TestCompileProducesHardenedContainerSpec(t *testing.T) {
	spec := validSpec(t)
	compiled, err := spec.Compile()
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}

	if compiled.NetworkName != "skewsim-run_0123456789abcdef-net" {
		t.Errorf("network name = %q", compiled.NetworkName)
	}
	if strings.Contains(compiled.NetworkName, "default") || strings.Contains(compiled.NetworkName, "host") {
		t.Errorf("network name selects a fixed internal network: %q", compiled.NetworkName)
	}

	container := compiled.ContainerSpec
	if container.Name != "skewsim-run_0123456789abcdef-build.base" {
		t.Errorf("container name = %q", container.Name)
	}
	if container.Image != "alpine:3.20" || container.Platform != "linux/amd64" {
		t.Errorf("image = %q platform = %q", container.Image, container.Platform)
	}
	if !slices.Equal(container.Command, spec.Command) {
		t.Errorf("command = %v, want %v", container.Command, spec.Command)
	}
	if !slices.Equal(container.Entrypoint, spec.Entrypoint) {
		t.Errorf("entrypoint = %v, want %v", container.Entrypoint, spec.Entrypoint)
	}
	if container.User != testUser {
		t.Errorf("user = %q, want %q", container.User, testUser)
	}
	if container.WorkingDir != spec.WorkingDir {
		t.Errorf("working dir = %q, want %q", container.WorkingDir, spec.WorkingDir)
	}
	if container.NetworkMode != compiled.NetworkName {
		t.Errorf("network mode = %q, want %q", container.NetworkMode, compiled.NetworkName)
	}
	if container.Privileged {
		t.Error("compiled container is privileged")
	}
	if !container.ReadOnlyRootfs {
		t.Error("compiled container does not use a read-only root filesystem")
	}
	if !slices.Equal(container.CapDrop, []string{"ALL"}) {
		t.Errorf("cap drop = %v, want [ALL]", container.CapDrop)
	}
	if !slices.Equal(container.SecurityOpt, []string{"no-new-privileges:true"}) {
		t.Errorf("security options = %v, want [no-new-privileges:true]", container.SecurityOpt)
	}
	if container.CPUs != 1 || container.MemoryBytes != 128*1024*1024 || container.PidsLimit != 128 {
		t.Errorf(
			"resources = cpus %v memory %d pids %d",
			container.CPUs, container.MemoryBytes, container.PidsLimit,
		)
	}

	wantTmpfs := map[string]string{
		"/tmp":               "size=67108864,noexec,nosuid,nodev,mode=1777",
		"/workspace/scratch": "size=134217728,noexec,nosuid,nodev,mode=1777",
	}
	if !reflect.DeepEqual(container.Tmpfs, wantTmpfs) {
		t.Errorf("tmpfs = %v, want %v", container.Tmpfs, wantTmpfs)
	}

	wantMounts := []oci.MountSpec{
		{
			Type:            oci.MountBind,
			Source:          mustResolvePath(t, filepath.Join(spec.Source.Root, "source", "app")),
			Target:          "/workspace/source",
			ReadOnly:        true,
			BindPropagation: "rprivate",
		},
		{
			Type:            oci.MountBind,
			Source:          mustResolvePath(t, filepath.Join(spec.Source.Root, "caches", "gomodcache")),
			Target:          "/cache/gomodcache",
			ReadOnly:        true,
			BindPropagation: "rprivate",
		},
	}
	if !reflect.DeepEqual(container.Mounts, wantMounts) {
		t.Errorf("mounts = %+v, want %+v", container.Mounts, wantMounts)
	}

	wantEnvironment := []string{
		"GOCACHE=/workspace/scratch/gocache",
		"GOTOOLCHAIN=local",
		"HOME=/workspace/scratch/home",
		"PATH=/usr/local/bin:/usr/bin:/bin",
		"TMPDIR=/tmp",
	}
	if !slices.Equal(container.Environment, wantEnvironment) {
		t.Errorf("environment = %v, want %v", container.Environment, wantEnvironment)
	}
}

func TestCompileEnvironmentUsesOnlyFixedDefaults(t *testing.T) {
	spec := validSpec(t)
	spec.Environment = nil

	compiled, err := spec.Compile()
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}

	wantEnvironment := []string{
		"GOTOOLCHAIN=local",
		"HOME=/workspace/scratch/home",
		"PATH=/usr/local/bin:/usr/bin:/bin:/usr/local/go/bin",
		"TMPDIR=/tmp",
	}
	if !slices.Equal(compiled.ContainerSpec.Environment, wantEnvironment) {
		t.Errorf(
			"environment = %v, want %v",
			compiled.ContainerSpec.Environment, wantEnvironment,
		)
	}
}

func TestCompileNeverCopiesHostEnvironment(t *testing.T) {
	t.Setenv("SKEWSIM_SANDBOX_PROBE", "host-value")
	t.Setenv("PATH", `C:\host\bin;/usr/host/bin`)
	t.Setenv("HOME", `C:\host\home`)
	t.Setenv("GOCACHE", `C:\host\gocache`)

	spec := validSpec(t)
	spec.Environment = nil
	compiled, err := spec.Compile()
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}

	for _, entry := range compiled.ContainerSpec.Environment {
		if strings.Contains(entry, "host") {
			t.Errorf("environment entry %q leaked a host value", entry)
		}
		if strings.ContainsRune(entry, '\\') {
			t.Errorf("environment entry %q contains a host path separator", entry)
		}
	}
}

func TestCompileIsDeterministicAndDoesNotMutateInput(t *testing.T) {
	spec := validSpec(t)
	commandCopy := slices.Clone(spec.Command)
	entrypointCopy := slices.Clone(spec.Entrypoint)
	environmentCopy := maps.Clone(spec.Environment)
	cachesCopy := slices.Clone(spec.Caches)
	sourceCopy := spec.Source
	imageCopy := spec.Image
	resourcesCopy := spec.Resources

	first, err := spec.Compile()
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	second, err := spec.Compile()
	if err != nil {
		t.Fatalf("Compile again: %v", err)
	}
	if !reflect.DeepEqual(first, second) {
		t.Errorf("compilation is not deterministic:\nfirst = %+v\nsecond = %+v", first, second)
	}

	if !slices.Equal(spec.Command, commandCopy) {
		t.Errorf("command mutated: %v, want %v", spec.Command, commandCopy)
	}
	if !slices.Equal(spec.Entrypoint, entrypointCopy) {
		t.Errorf("entrypoint mutated: %v, want %v", spec.Entrypoint, entrypointCopy)
	}
	if !reflect.DeepEqual(spec.Environment, environmentCopy) {
		t.Errorf("environment mutated: %v, want %v", spec.Environment, environmentCopy)
	}
	if !reflect.DeepEqual(spec.Caches, cachesCopy) {
		t.Errorf("caches mutated: %v, want %v", spec.Caches, cachesCopy)
	}
	if spec.Source != sourceCopy {
		t.Errorf("source mutated: %+v, want %+v", spec.Source, sourceCopy)
	}
	if spec.Image != imageCopy {
		t.Errorf("image mutated: %+v, want %+v", spec.Image, imageCopy)
	}
	if spec.Resources != resourcesCopy {
		t.Errorf("resources mutated: %+v, want %+v", spec.Resources, resourcesCopy)
	}
}

func TestCompileClonesReturnedCollections(t *testing.T) {
	spec := validSpec(t)
	command := slices.Clone(spec.Command)
	environment := maps.Clone(spec.Environment)

	compiled, err := spec.Compile()
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}

	compiled.ContainerSpec.Command[0] = "mutated"
	compiled.ContainerSpec.Entrypoint[0] = "mutated"
	compiled.ContainerSpec.Environment[0] = "mutated"
	compiled.ContainerSpec.Tmpfs["/tmp"] = "mutated"
	compiled.ContainerSpec.Mounts[0].Target = "mutated"

	if !slices.Equal(spec.Command, command) {
		t.Errorf("input command changed through compiled spec: %v", spec.Command)
	}
	if !reflect.DeepEqual(spec.Environment, environment) {
		t.Errorf("input environment changed through compiled spec: %v", spec.Environment)
	}
}

func TestSandboxSpecExposesNoPrivilegedEscapeHatches(t *testing.T) {
	forbidden := []string{
		"Privileged",
		"CapAdd",
		"Capabilities",
		"SecurityOpt",
		"SecurityOptions",
		"Network",
		"NetworkMode",
		"Mounts",
		"Mount",
		"Binds",
		"Volumes",
		"Devices",
		"Sysctls",
		"Docker",
		"HostConfig",
	}

	specType := reflect.TypeOf(sandbox.SandboxSpec{})
	for i := range specType.NumField() {
		name := specType.Field(i).Name
		if slices.Contains(forbidden, name) {
			t.Errorf("SandboxSpec.%s would let a caller relax the sandbox policy", name)
		}
	}
}

func TestZeroSandboxSpecIsRejected(t *testing.T) {
	var spec sandbox.SandboxSpec
	requireSandboxPolicyViolation(t, "zero spec", spec.Validate())

	compiled, err := spec.Compile()
	if err == nil {
		t.Fatalf("Compile accepted the zero spec: %+v", compiled)
	}
	if !oci.IsKind(err, oci.FailureSandboxPolicy) {
		t.Errorf("Compile error = %v, want %s", err, oci.FailureSandboxPolicy)
	}
}

func TestValidateAcceptsHardenedVariants(t *testing.T) {
	root := t.TempDir()
	mustMkdirAll(t, filepath.Join(root, "source", "app", "nested"))
	moduleCache := t.TempDir()
	buildCache := t.TempDir()
	mustMkdirAll(t, filepath.Join(moduleCache, "gomodcache"))
	mustMkdirAll(t, filepath.Join(buildCache, "cache", "tools"))

	cases := []struct {
		name   string
		mutate func(*sandbox.SandboxSpec)
	}{
		{
			name: "entrypoint only",
			mutate: func(s *sandbox.SandboxSpec) {
				s.Command = nil
			},
		},
		{
			name: "command only",
			mutate: func(s *sandbox.SandboxSpec) {
				s.Entrypoint = nil
			},
		},
		{
			name: "multi-line shell command",
			mutate: func(s *sandbox.SandboxSpec) {
				s.Command = []string{"/bin/sh", "-c", "printf first\\nprintf second\\n"}
			},
		},
		{
			name: "working directory is the source root",
			mutate: func(s *sandbox.SandboxSpec) {
				s.WorkingDir = "/workspace/source"
			},
		},
		{
			name: "nested source working directory",
			mutate: func(s *sandbox.SandboxSpec) {
				s.Source.RelativePath = "source/app/nested"
				s.WorkingDir = "/workspace/source/nested"
			},
		},
		{
			name: "no caches and no environment",
			mutate: func(s *sandbox.SandboxSpec) {
				s.Caches = nil
				s.Environment = nil
			},
		},
		{
			name: "several caches with distinct roots",
			mutate: func(s *sandbox.SandboxSpec) {
				s.Caches = []sandbox.CacheSpec{
					{Root: moduleCache, Name: "gomodcache"},
					{Root: buildCache, Name: "cache/tools"},
				}
			},
		},
		{
			name: "maximum resource bounds",
			mutate: func(s *sandbox.SandboxSpec) {
				s.Resources = sandbox.ResourceLimits{
					CPUs:         4,
					MemoryBytes:  4 * 1024 * 1024 * 1024,
					PidsLimit:    512,
					TempBytes:    512 * 1024 * 1024,
					ScratchBytes: 512 * 1024 * 1024,
				}
			},
		},
		{
			name: "locale and toolchain environment",
			mutate: func(s *sandbox.SandboxSpec) {
				s.Environment = map[string]string{
					"LANG":          "C.UTF-8",
					"LC_ALL":        "C.UTF-8",
					"GOTOOLCHAIN":   "local",
					"GOMODCACHE":    "/workspace/scratch/gomodcache",
					"GOPATH":        "/workspace/scratch/gopath",
					"PIP_CACHE_DIR": "/tmp/pip-cache",
				}
			},
		},
		{
			name: "long but bounded identifiers",
			mutate: func(s *sandbox.SandboxSpec) {
				s.RunID = "run_" + strings.Repeat("a", 92)
			},
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			spec := validSpec(t)
			testCase.mutate(&spec)
			if err := spec.Validate(); err != nil {
				t.Fatalf("Validate: %v", err)
			}
			if _, err := spec.Compile(); err != nil {
				t.Fatalf("Compile: %v", err)
			}
		})
	}
}

func TestValidateRejectsPolicyViolations(t *testing.T) {
	longRunID := strings.Repeat("a", 97)
	longComponent := strings.Repeat("a", 64)
	longCacheName := strings.Repeat("a", 129)

	cases := []struct {
		name   string
		mutate func(*sandbox.SandboxSpec)
	}{
		{name: "empty run ID", mutate: func(s *sandbox.SandboxSpec) { s.RunID = "" }},
		{name: "blank run ID", mutate: func(s *sandbox.SandboxSpec) { s.RunID = "   " }},
		{name: "run ID with separator", mutate: func(s *sandbox.SandboxSpec) { s.RunID = "run/../escape" }},
		{name: "run ID with backslash", mutate: func(s *sandbox.SandboxSpec) { s.RunID = `run\x` }},
		{name: "run ID with traversal", mutate: func(s *sandbox.SandboxSpec) { s.RunID = "run..id" }},
		{name: "run ID with control character", mutate: func(s *sandbox.SandboxSpec) { s.RunID = "run\x00id" }},
		{name: "run ID too long", mutate: func(s *sandbox.SandboxSpec) { s.RunID = longRunID }},
		{name: "run ID with invalid start", mutate: func(s *sandbox.SandboxSpec) { s.RunID = "-run" }},
		{name: "empty component", mutate: func(s *sandbox.SandboxSpec) { s.Component = "" }},
		{name: "uppercase component", mutate: func(s *sandbox.SandboxSpec) { s.Component = "Build" }},
		{name: "component with separator", mutate: func(s *sandbox.SandboxSpec) { s.Component = "build/base" }},
		{name: "component too long", mutate: func(s *sandbox.SandboxSpec) { s.Component = longComponent }},
		{name: "component with traversal", mutate: func(s *sandbox.SandboxSpec) { s.Component = "build..x" }},

		{name: "empty image reference", mutate: func(s *sandbox.SandboxSpec) { s.Image.Reference = "" }},
		{name: "blank image reference", mutate: func(s *sandbox.SandboxSpec) { s.Image.Reference = "   " }},
		{name: "padded image reference", mutate: func(s *sandbox.SandboxSpec) { s.Image.Reference = " alpine:3.20" }},
		{name: "invalid image platform", mutate: func(s *sandbox.SandboxSpec) { s.Image.Platform = "linux" }},
		{name: "blank image digest", mutate: func(s *sandbox.SandboxSpec) { s.Image.ExpectedDigest = "  " }},

		{name: "no command", mutate: func(s *sandbox.SandboxSpec) { s.Command = nil; s.Entrypoint = nil }},
		{name: "NUL in command", mutate: func(s *sandbox.SandboxSpec) { s.Command = []string{"echo\x00hi"} }},
		{name: "control character in entrypoint", mutate: func(s *sandbox.SandboxSpec) { s.Entrypoint = []string{"/bin/sh\x1b"} }},

		{name: "empty user", mutate: func(s *sandbox.SandboxSpec) { s.User = "" }},
		{name: "root user", mutate: func(s *sandbox.SandboxSpec) { s.User = "0:1000" }},
		{name: "root group", mutate: func(s *sandbox.SandboxSpec) { s.User = "1000:0" }},
		{name: "named user", mutate: func(s *sandbox.SandboxSpec) { s.User = "builder:builder" }},
		{name: "user without group", mutate: func(s *sandbox.SandboxSpec) { s.User = "1000" }},
		{name: "user with extra component", mutate: func(s *sandbox.SandboxSpec) { s.User = "1000:1000:1000" }},
		{name: "negative user", mutate: func(s *sandbox.SandboxSpec) { s.User = "-1:1000" }},
		{name: "padded user", mutate: func(s *sandbox.SandboxSpec) { s.User = " 1000:1000" }},

		{name: "zero CPUs", mutate: func(s *sandbox.SandboxSpec) { s.Resources.CPUs = 0 }},
		{name: "negative CPUs", mutate: func(s *sandbox.SandboxSpec) { s.Resources.CPUs = -1 }},
		{name: "excessive CPUs", mutate: func(s *sandbox.SandboxSpec) { s.Resources.CPUs = 4.5 }},
		{name: "NaN CPUs", mutate: func(s *sandbox.SandboxSpec) { s.Resources.CPUs = math.NaN() }},
		{name: "infinite CPUs", mutate: func(s *sandbox.SandboxSpec) { s.Resources.CPUs = math.Inf(1) }},
		{name: "zero memory", mutate: func(s *sandbox.SandboxSpec) { s.Resources.MemoryBytes = 0 }},
		{
			name: "excessive memory",
			mutate: func(s *sandbox.SandboxSpec) {
				s.Resources.MemoryBytes = 4*1024*1024*1024 + 1
			},
		},
		{name: "zero pids limit", mutate: func(s *sandbox.SandboxSpec) { s.Resources.PidsLimit = 0 }},
		{name: "excessive pids limit", mutate: func(s *sandbox.SandboxSpec) { s.Resources.PidsLimit = 513 }},
		{name: "zero temp bytes", mutate: func(s *sandbox.SandboxSpec) { s.Resources.TempBytes = 0 }},
		{
			name: "excessive temp bytes",
			mutate: func(s *sandbox.SandboxSpec) {
				s.Resources.TempBytes = 512*1024*1024 + 1
			},
		},
		{name: "zero scratch bytes", mutate: func(s *sandbox.SandboxSpec) { s.Resources.ScratchBytes = 0 }},
		{
			name: "excessive scratch bytes",
			mutate: func(s *sandbox.SandboxSpec) {
				s.Resources.ScratchBytes = 512*1024*1024 + 1
			},
		},

		{name: "relative source root", mutate: func(s *sandbox.SandboxSpec) { s.Source.Root = "source" }},
		{
			name: "missing source root",
			mutate: func(s *sandbox.SandboxSpec) {
				s.Source.Root = filepath.Join(t.TempDir(), "absent")
			},
		},
		{name: "empty source path", mutate: func(s *sandbox.SandboxSpec) { s.Source.RelativePath = "" }},
		{name: "source path traversal", mutate: func(s *sandbox.SandboxSpec) { s.Source.RelativePath = "../escape" }},
		{name: "absolute source path", mutate: func(s *sandbox.SandboxSpec) { s.Source.RelativePath = "/etc" }},
		{name: "source path with backslash", mutate: func(s *sandbox.SandboxSpec) { s.Source.RelativePath = `source\app` }},
		{name: "unclean source path", mutate: func(s *sandbox.SandboxSpec) { s.Source.RelativePath = "source//app" }},
		{name: "source path with parent element", mutate: func(s *sandbox.SandboxSpec) { s.Source.RelativePath = "source/./app" }},
		{name: "missing source directory", mutate: func(s *sandbox.SandboxSpec) { s.Source.RelativePath = "source/absent" }},
		{
			name: "source path is a file",
			mutate: func(s *sandbox.SandboxSpec) {
				root := s.Source.Root
				if err := os.WriteFile(filepath.Join(root, "source", "file.txt"), []byte("x"), 0o600); err != nil {
					t.Fatalf("WriteFile: %v", err)
				}
				s.Source.RelativePath = "source/file.txt"
			},
		},

		{name: "relative cache root", mutate: func(s *sandbox.SandboxSpec) { s.Caches[0].Root = "caches" }},
		{name: "cache name traversal", mutate: func(s *sandbox.SandboxSpec) { s.Caches[0].Name = "../escape" }},
		{name: "absolute cache name", mutate: func(s *sandbox.SandboxSpec) { s.Caches[0].Name = "/var/cache" }},
		{name: "cache name with backslash", mutate: func(s *sandbox.SandboxSpec) { s.Caches[0].Name = `cache\name` }},
		{name: "cache name too long", mutate: func(s *sandbox.SandboxSpec) { s.Caches[0].Name = longCacheName }},
		{name: "missing cache directory", mutate: func(s *sandbox.SandboxSpec) { s.Caches[0].Name = "absent" }},
		{
			name: "duplicate cache name",
			mutate: func(s *sandbox.SandboxSpec) {
				s.Caches = append(s.Caches, sandbox.CacheSpec{Root: s.Caches[0].Root, Name: "gomodcache"})
			},
		},
		{
			name: "conflicting cache targets",
			mutate: func(s *sandbox.SandboxSpec) {
				root := s.Caches[0].Root
				mustMkdirAll(t, filepath.Join(root, "nested", "inner"))
				s.Caches = append(s.Caches, sandbox.CacheSpec{Root: root, Name: "nested/inner"})
				s.Caches[0].Name = "nested"
			},
		},

		{name: "empty working directory", mutate: func(s *sandbox.SandboxSpec) { s.WorkingDir = "" }},
		{name: "root working directory", mutate: func(s *sandbox.SandboxSpec) { s.WorkingDir = "/" }},
		{name: "workspace working directory", mutate: func(s *sandbox.SandboxSpec) { s.WorkingDir = "/workspace" }},
		{name: "sibling of the source path", mutate: func(s *sandbox.SandboxSpec) { s.WorkingDir = "/workspace/sourcex" }},
		{name: "relative working directory", mutate: func(s *sandbox.SandboxSpec) { s.WorkingDir = "workspace/scratch" }},
		{name: "unclean working directory", mutate: func(s *sandbox.SandboxSpec) { s.WorkingDir = "/workspace/source/../scratch" }},
		{name: "protected cache working directory", mutate: func(s *sandbox.SandboxSpec) { s.WorkingDir = "/cache/gomodcache" }},
		{name: "temp working directory", mutate: func(s *sandbox.SandboxSpec) { s.WorkingDir = "/tmp" }},
		{name: "system working directory", mutate: func(s *sandbox.SandboxSpec) { s.WorkingDir = "/etc" }},

		{name: "unknown environment key", mutate: func(s *sandbox.SandboxSpec) { s.Environment["SKEWSIM_PROBE"] = "x" }},
		{name: "lowercase environment key", mutate: func(s *sandbox.SandboxSpec) { s.Environment["path"] = "/bin" }},
		{name: "empty environment value", mutate: func(s *sandbox.SandboxSpec) { s.Environment["GOCACHE"] = "" }},
		{
			name: "control character in environment value",
			mutate: func(s *sandbox.SandboxSpec) {
				s.Environment["GOCACHE"] = "/workspace/scratch/cache\x00"
			},
		},
		{
			name: "newline in environment value",
			mutate: func(s *sandbox.SandboxSpec) {
				s.Environment["LANG"] = "C\nPATH=/usr/bin"
			},
		},
		{name: "relative PATH component", mutate: func(s *sandbox.SandboxSpec) { s.Environment["PATH"] = "bin:/usr/bin" }},
		{name: "PATH component outside allowlist", mutate: func(s *sandbox.SandboxSpec) { s.Environment["PATH"] = "/opt/bin:/usr/bin" }},
		{name: "empty PATH component", mutate: func(s *sandbox.SandboxSpec) { s.Environment["PATH"] = "/usr/bin::/bin" }},
		{name: "unclean PATH component", mutate: func(s *sandbox.SandboxSpec) { s.Environment["PATH"] = "/usr/bin/../bin" }},
		{name: "HOME outside scratch", mutate: func(s *sandbox.SandboxSpec) { s.Environment["HOME"] = "/workspace/home" }},
		{
			name: "HOME under read-only source",
			mutate: func(s *sandbox.SandboxSpec) {
				s.Environment["HOME"] = "/workspace/source"
			},
		},
		{
			name: "GOCACHE under read-only cache",
			mutate: func(s *sandbox.SandboxSpec) {
				s.Environment["GOCACHE"] = "/cache/gomodcache"
			},
		},
		{name: "foreign toolchain", mutate: func(s *sandbox.SandboxSpec) { s.Environment["GOTOOLCHAIN"] = "go1.22.0" }},
		{name: "locale with control character", mutate: func(s *sandbox.SandboxSpec) { s.Environment["LANG"] = "C\x01" }},
		{name: "non-ASCII locale", mutate: func(s *sandbox.SandboxSpec) { s.Environment["LC_ALL"] = "C.UTF-8é" }},
		{name: "empty locale", mutate: func(s *sandbox.SandboxSpec) { s.Environment["LANG"] = "" }},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			spec := validSpec(t)
			testCase.mutate(&spec)
			err := spec.Validate()
			requireSandboxPolicyViolation(t, "validate "+testCase.name, err)

			_, compileErr := spec.Compile()
			requireSandboxPolicyViolation(t, "compile "+testCase.name, compileErr)
		})
	}
}

func TestValidateRejectsSymlinkEscape(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	link := filepath.Join(root, "source")
	if err := os.Symlink(outside, link); err != nil {
		t.Skipf("symlinks are unavailable on this host: %v", err)
	}

	spec := validSpec(t)
	spec.Source.Root = root
	spec.Source.RelativePath = "source"
	requireSandboxPolicyViolation(t, "source symlink escape", spec.Validate())

	spec.Source.RelativePath = "source/../../../etc"
	requireSandboxPolicyViolation(t, "source traversal escape", spec.Validate())
}

func TestValidateRejectsCacheSymlinkEscape(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(root, "cache")); err != nil {
		t.Skipf("symlinks are unavailable on this host: %v", err)
	}

	spec := validSpec(t)
	spec.Caches = []sandbox.CacheSpec{{Root: root, Name: "cache"}}
	requireSandboxPolicyViolation(t, "cache symlink escape", spec.Validate())
}

func TestValidateAllowsSymlinkInsideTrustedRoot(t *testing.T) {
	root := t.TempDir()
	mustMkdirAll(t, filepath.Join(root, "real"))
	if err := os.Symlink(filepath.Join(root, "real"), filepath.Join(root, "alias")); err != nil {
		t.Skipf("symlinks are unavailable on this host: %v", err)
	}

	spec := validSpec(t)
	spec.Source.Root = root
	spec.Source.RelativePath = "alias"
	if err := spec.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
}

func TestEnvironmentPolicyErrorsDoNotEchoValues(t *testing.T) {
	secrets := []string{
		"/workspace/secret-gocache",
		"/etc/ld.so.preload:/bin",
		"token=supersecret",
		"C\x00",
	}

	for _, secret := range secrets {
		spec := validSpec(t)
		spec.Environment = map[string]string{"GOCACHE": secret}
		err := spec.Validate()
		requireSandboxPolicyViolation(t, "environment value", err)
		if strings.Contains(err.Error(), secret) {
			t.Errorf("error %q echoes the rejected value", err)
		}
	}
}

func TestCompiledNetworkAndContainerNamesAreFixedPolicy(t *testing.T) {
	spec := validSpec(t)
	spec.RunID = "run_deadbeef"
	spec.Component = "migrate"

	compiled, err := spec.Compile()
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	if compiled.NetworkName != "skewsim-run_deadbeef-net" {
		t.Errorf("network name = %q, want skewsim-run_deadbeef-net", compiled.NetworkName)
	}
	if compiled.ContainerSpec.Name != "skewsim-run_deadbeef-migrate" {
		t.Errorf("container name = %q, want skewsim-run_deadbeef-migrate", compiled.ContainerSpec.Name)
	}
	if compiled.ContainerSpec.NetworkMode != compiled.NetworkName {
		t.Errorf("network mode = %q, want %q", compiled.ContainerSpec.NetworkMode, compiled.NetworkName)
	}
}

// TestCompiledSpecPassesOCIPolicy proves the compiled definition also satisfies
// the oci adapter's local sandbox policy. A Docker client is created against a
// socket that cannot exist, so reaching the daemon call is the proof.
func TestCompiledSpecPassesOCIPolicy(t *testing.T) {
	spec := validSpec(t)
	compiled, err := spec.Compile()
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}

	dockerRuntime, err := oci.NewDocker(oci.DockerOptions{Host: "unix:///definitely-not-a-real-docker.sock"})
	if err != nil {
		t.Skipf("Docker client cannot be constructed on this host: %v", err)
	}
	t.Cleanup(func() {
		if err := dockerRuntime.Close(); err != nil {
			t.Errorf("close Docker runtime: %v", err)
		}
	})

	_, createErr := dockerRuntime.CreateContainer(context.Background(), compiled.ContainerSpec)
	if createErr == nil {
		t.Fatal("CreateContainer succeeded against a missing daemon")
	}
	if oci.IsKind(createErr, oci.FailureSandboxPolicy) {
		t.Fatalf("compiled spec rejected by the oci sandbox policy: %v", createErr)
	}
	if !oci.IsKind(createErr, oci.FailureRuntimeUnavailable) {
		t.Errorf("CreateContainer error = %v, want %s", createErr, oci.FailureRuntimeUnavailable)
	}
}
