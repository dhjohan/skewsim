package oci

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// RuntimeInfo is the daemon-level capability snapshot used by readiness checks.
type RuntimeInfo struct {
	Name            string
	ServerVersion   string
	APIVersion      string
	OSType          string
	Architecture    string
	OperatingSystem string
	KernelVersion   string
	CgroupVersion   string
	CgroupDriver    string
	DefaultRuntime  string
	Rootless        bool
	Seccomp         bool
	SecurityOptions []string
	MemoryLimit     bool
	PidsLimit       bool
	CPUCfsQuota     bool
}

// Prober is the minimal dependency needed for readiness checks. Keeping it
// separate from Runtime makes runtime-policy tests small and deterministic.
type Prober interface {
	Probe(ctx context.Context) (RuntimeInfo, error)
}

// ObjectKind identifies an OCI object returned to the run ledger.
type ObjectKind string

const (
	ObjectContainer ObjectKind = "container"
	ObjectNetwork   ObjectKind = "network"
	ObjectVolume    ObjectKind = "volume"
	ObjectImage     ObjectKind = "image"
)

// Resource is a created OCI object.
type Resource struct {
	Kind   ObjectKind
	ID     string
	Name   string
	Labels map[string]string
}

// ImageSpec requests an image by reference. ExpectedDigest is optional but, if
// present, must match a local RepoDigest or image ID.
type ImageSpec struct {
	Reference      string
	Platform       string
	ExpectedDigest string
}

// ImageInfo is the locally resolved image metadata.
type ImageInfo struct {
	Reference    string
	ID           string
	Digest       string
	Architecture string
	OS           string
	Variant      string
	RepoDigests  []string
}

// ParsePlatform splits an OCI-style platform string into OS, architecture, and
// optional variant. It returns an error for empty or malformed values.
func ParsePlatform(platform string) (os, architecture, variant string, err error) {
	cleaned := strings.TrimSpace(platform)
	if cleaned == "" {
		return "", "", "", errors.New("platform must not be empty")
	}
	parts := strings.Split(cleaned, "/")
	if len(parts) < 2 || len(parts) > 3 {
		return "", "", "", fmt.Errorf("invalid platform %q; expected os/architecture[/variant]", platform)
	}
	os, architecture = strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1])
	if os == "" || architecture == "" {
		return "", "", "", fmt.Errorf("invalid platform %q; expected os/architecture[/variant]", platform)
	}
	if len(parts) == 3 {
		variant = strings.TrimSpace(parts[2])
		if variant == "" {
			return "", "", "", fmt.Errorf("invalid platform %q; variant must not be empty", platform)
		}
	}
	return os, architecture, variant, nil
}

// NetworkSpec describes a run-scoped network.
type NetworkSpec struct {
	Name       string
	Driver     string
	Internal   bool
	EnableIPv6 bool
	Labels     map[string]string
}

// VolumeSpec describes a run-scoped volume.
type VolumeSpec struct {
	Name   string
	Driver string
	Labels map[string]string
}

// MountType identifies a container mount type.
type MountType string

const (
	MountBind   MountType = "bind"
	MountVolume MountType = "volume"
	MountTmpfs  MountType = "tmpfs"
)

// MountSpec is a runtime-neutral container mount. The trusted sandbox policy
// layer decides which mounts are allowed; the adapter retains defense-in-depth
// validation so no caller can bypass the policy through this type.
type MountSpec struct {
	Type            MountType
	Source          string
	Target          string
	ReadOnly        bool
	BindPropagation string
	TmpfsSizeBytes  int64
}

// ContainerSpec contains the full lifecycle and security request for a
// container. Zero values must not silently weaken a caller's explicit policy;
// the Docker adapter validates the hardening contract before it invokes the
// daemon, and internal/sandbox compiles only fixed policy values.
type ContainerSpec struct {
	Name           string
	Image          string
	Platform       string
	Command        []string
	Entrypoint     []string
	Environment    []string
	WorkingDir     string
	User           string
	Labels         map[string]string
	NetworkMode    string
	ReadOnlyRootfs bool
	Privileged     bool
	CapDrop        []string
	SecurityOpt    []string
	Tmpfs          map[string]string
	Mounts         []MountSpec
	CPUs           float64
	MemoryBytes    int64
	PidsLimit      int64
}

// ContainerInfo is the inspected runtime state.
type ContainerInfo struct {
	ID         string
	Name       string
	Image      string
	Status     string
	Running    bool
	Paused     bool
	OOMKilled  bool
	ExitCode   int
	PID        int
	Error      string
	StartedAt  string
	FinishedAt string
}

// ContainerResult is returned after a container exits. OOMKnown reports whether
// OOMKilled is a known value rather than an unverified false.
type ContainerResult struct {
	ExitCode  int
	OOMKilled bool
	OOMKnown  bool
	Error     string
}

// LogOptions bounds a container log read.
type LogOptions struct {
	// MaxBytesPerStream is the maximum number of bytes captured from each of
	// stdout and stderr. It must be greater than zero so a caller can never
	// request an unbounded read.
	MaxBytesPerStream int64
}

// ContainerLogs holds captured container output. Stdout and Stderr stay
// separated, and the truncation flags report whether output was dropped
// because it exceeded the per-stream limit.
type ContainerLogs struct {
	Stdout          []byte
	Stderr          []byte
	StdoutTruncated bool
	StderrTruncated bool
}

// Runtime is the complete OCI boundary. Docker is the first implementation;
// Podman support must satisfy the same contract rather than leaking its API
// through orchestration code.
type Runtime interface {
	Prober
	Name() string
	Close() error

	EnsureImage(ctx context.Context, spec ImageSpec) (ImageInfo, error)

	CreateNetwork(ctx context.Context, spec NetworkSpec) (Resource, error)
	RemoveNetwork(ctx context.Context, id string) error

	CreateVolume(ctx context.Context, spec VolumeSpec) (Resource, error)
	RemoveVolume(ctx context.Context, name string, force bool) error

	CreateContainer(ctx context.Context, spec ContainerSpec) (Resource, error)
	StartContainer(ctx context.Context, id string) error
	WaitContainer(ctx context.Context, id string) (ContainerResult, error)
	ReadContainerLogs(ctx context.Context, id string, opts LogOptions) (ContainerLogs, error)
	StopContainer(ctx context.Context, id string, grace time.Duration) error
	KillContainer(ctx context.Context, id string) error
	InspectContainer(ctx context.Context, id string) (ContainerInfo, error)
	RemoveContainer(ctx context.Context, id string, force bool) error
}
