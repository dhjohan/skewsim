package oci

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/containerd/errdefs"
	"github.com/moby/moby/api/pkg/stdcopy"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/client"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

// DockerOptions configures the Docker Engine adapter.
type DockerOptions struct {
	// Host overrides DOCKER_HOST. TLS configuration is intentionally delegated
	// to Docker's standard environment handling for Phase 2.
	Host string
}

// DockerRuntime implements Runtime using the Docker Engine API.
type DockerRuntime struct {
	client *client.Client
}

var _ Runtime = (*DockerRuntime)(nil)

// NewDocker creates a client without contacting the daemon. Readiness is a
// separate, explicit operation so failures are classified consistently.
func NewDocker(opts DockerOptions) (*DockerRuntime, error) {
	clientOpts := []client.Opt{
		client.FromEnv,
	}
	if strings.TrimSpace(opts.Host) != "" {
		clientOpts = append(clientOpts, client.WithHost(opts.Host))
	}
	cli, err := client.New(clientOpts...)
	if err != nil {
		return nil, NewError(FailureRuntimeUnavailable, "create Docker client", err)
	}
	return &DockerRuntime{client: cli}, nil
}

// Name returns the runtime implementation name.
func (d *DockerRuntime) Name() string { return "docker" }

// Close releases the underlying HTTP client.
func (d *DockerRuntime) Close() error {
	if d == nil || d.client == nil {
		return nil
	}
	return d.client.Close()
}

// runtime returns the initialized Docker client or a classified error. Every
// exported operation uses this guard so a zero-value adapter cannot panic.
func (d *DockerRuntime) runtime(operation string) (*client.Client, error) {
	if d == nil || d.client == nil {
		return nil, NewError(FailureRuntimeUnavailable, operation, errors.New("Docker runtime is not initialized"))
	}
	return d.client, nil
}

// Probe validates daemon connectivity and captures security capabilities.
func (d *DockerRuntime) Probe(ctx context.Context) (RuntimeInfo, error) {
	cli, err := d.runtime("probe")
	if err != nil {
		return RuntimeInfo{}, err
	}

	ping, err := cli.Ping(ctx, client.PingOptions{})
	if err != nil {
		return RuntimeInfo{}, NewError(FailureRuntimeUnavailable, "ping Docker daemon", err)
	}
	infoResult, err := cli.Info(ctx, client.InfoOptions{})
	if err != nil {
		return RuntimeInfo{}, NewError(FailureRuntimeUnavailable, "query Docker daemon info", err)
	}
	info := infoResult.Info

	osType := info.OSType
	if osType == "" {
		osType = ping.OSType
	}
	return RuntimeInfo{
		Name:            "docker",
		ServerVersion:   info.ServerVersion,
		APIVersion:      ping.APIVersion,
		OSType:          osType,
		Architecture:    info.Architecture,
		OperatingSystem: info.OperatingSystem,
		KernelVersion:   info.KernelVersion,
		CgroupVersion:   info.CgroupVersion,
		CgroupDriver:    info.CgroupDriver,
		DefaultRuntime:  info.DefaultRuntime,
		Rootless:        securityOptionHas(info.SecurityOptions, "rootless"),
		Seccomp:         hasSeccomp(info.SecurityOptions),
		SecurityOptions: append([]string(nil), info.SecurityOptions...),
		MemoryLimit:     info.MemoryLimit,
		PidsLimit:       info.PidsLimit,
		CPUCfsQuota:     info.CPUCfsQuota,
	}, nil
}

// EnsureImage verifies a local image by reference, pulls it if needed, and
// enforces a caller-supplied digest when present.
func (d *DockerRuntime) EnsureImage(ctx context.Context, spec ImageSpec) (ImageInfo, error) {
	if strings.TrimSpace(spec.Reference) == "" {
		return ImageInfo{}, NewError(FailureImageInspect, "validate image", errors.New("image reference is required"))
	}
	cli, err := d.runtime("ensure image")
	if err != nil {
		return ImageInfo{}, err
	}

	inspectResult, err := cli.ImageInspect(ctx, spec.Reference)
	if err != nil {
		if !errdefs.IsNotFound(err) {
			return ImageInfo{}, NewError(FailureImageInspect, "inspect image "+spec.Reference, err)
		}
		if err := d.pullImage(ctx, spec); err != nil {
			return ImageInfo{}, err
		}
		inspectResult, err = cli.ImageInspect(ctx, spec.Reference)
		if err != nil {
			return ImageInfo{}, NewError(FailureImageInspect, "inspect pulled image "+spec.Reference, err)
		}
	}
	inspect := inspectResult.InspectResponse

	resolved := ImageInfo{
		Reference:    spec.Reference,
		ID:           inspect.ID,
		Digest:       imageDigestForReference(inspect.RepoDigests, inspect.ID, spec.Reference),
		Architecture: inspect.Architecture,
		OS:           inspect.Os,
		Variant:      inspect.Variant,
		RepoDigests:  append([]string(nil), inspect.RepoDigests...),
	}
	if spec.ExpectedDigest != "" && !imageMatchesDigest(resolved, spec.ExpectedDigest) {
		return ImageInfo{}, NewError(
			FailureImageDigestMismatch,
			"verify image "+spec.Reference,
			fmt.Errorf("local image does not match expected digest %s", spec.ExpectedDigest),
		)
	}
	if spec.Platform != "" {
		if err := verifyPlatform(resolved, spec.Platform); err != nil {
			return ImageInfo{}, NewError(
				FailureImagePlatformMismatch,
				"verify image platform "+spec.Reference,
				err,
			)
		}
	}
	return resolved, nil
}

func (d *DockerRuntime) pullImage(ctx context.Context, spec ImageSpec) error {
	cli, err := d.runtime("pull image")
	if err != nil {
		return err
	}
	pullOptions := client.ImagePullOptions{}
	if spec.Platform != "" {
		platformOS, platformArch, platformVariant, err := ParsePlatform(spec.Platform)
		if err != nil {
			return NewError(FailureImagePull, "validate pull platform "+spec.Reference, err)
		}
		pullOptions.Platforms = []ocispec.Platform{{
			OS:           platformOS,
			Architecture: platformArch,
			Variant:      platformVariant,
		}}
	}

	reader, err := cli.ImagePull(ctx, spec.Reference, pullOptions)
	if err != nil {
		return NewError(FailureImagePull, "pull image "+spec.Reference, err)
	}
	defer reader.Close()

	if err := consumePullOutput(reader); err != nil {
		return NewError(FailureImagePull, "pull image "+spec.Reference, err)
	}
	if err := reader.Wait(ctx); err != nil {
		return NewError(FailureImagePull, "pull image "+spec.Reference, err)
	}
	return nil
}

type pullMessage struct {
	Status      string `json:"status"`
	Error       string `json:"error"`
	ErrorDetail *struct {
		Message string `json:"message"`
	} `json:"errorDetail"`
}

func consumePullOutput(reader io.Reader) error {
	decoder := json.NewDecoder(reader)
	for {
		var message pullMessage
		if err := decoder.Decode(&message); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return fmt.Errorf("decode image pull output: %w", err)
		}
		if message.ErrorDetail != nil && message.ErrorDetail.Message != "" {
			return errors.New(message.ErrorDetail.Message)
		}
		if message.Error != "" {
			return errors.New(message.Error)
		}
	}
}

func imageDigestForReference(repoDigests []string, imageID, reference string) string {
	requested := repositoryName(reference)
	if requested != "" {
		for _, repoDigest := range repoDigests {
			name, digest, ok := splitRepoDigest(repoDigest)
			if ok && name == requested && digest != "" {
				return digest
			}
		}
	}
	for _, repoDigest := range repoDigests {
		if index := strings.LastIndex(repoDigest, "@"); index >= 0 && index+1 < len(repoDigest) {
			return repoDigest[index+1:]
		}
	}
	if strings.HasPrefix(imageID, "sha256:") {
		return imageID
	}
	return ""
}

func repositoryName(reference string) string {
	cleaned := strings.TrimSpace(reference)
	if cleaned == "" {
		return ""
	}
	if index := strings.LastIndex(cleaned, "@"); index >= 0 {
		cleaned = cleaned[:index]
	}
	// Tag and registry distinction do not matter for repo digest comparison;
	// strip a suffix after the final colon when a path separator follows or the
	// value has no port-like prefix.
	if index := strings.LastIndex(cleaned, ":"); index > 0 && !strings.Contains(cleaned[index+1:], "/") {
		cleaned = cleaned[:index]
	}
	return cleaned
}

func splitRepoDigest(value string) (name, digest string, ok bool) {
	index := strings.LastIndex(value, "@")
	if index <= 0 || index+1 >= len(value) {
		return "", "", false
	}
	return value[:index], value[index+1:], true
}

func imageMatchesDigest(info ImageInfo, expected string) bool {
	expected = strings.TrimSpace(expected)
	if expected == "" {
		return true
	}
	if info.ID == expected || info.Digest == expected {
		return true
	}
	for _, reference := range info.RepoDigests {
		if reference == expected || strings.HasSuffix(reference, "@"+expected) {
			return true
		}
	}
	return false
}

func verifyPlatform(info ImageInfo, requested string) error {
	wantOS, wantArch, wantVariant, err := ParsePlatform(requested)
	if err != nil {
		return err
	}
	if !strings.EqualFold(info.OS, wantOS) || !strings.EqualFold(info.Architecture, wantArch) {
		return fmt.Errorf("resolved %s/%s, requested %s/%s", strings.ToLower(info.OS), strings.ToLower(info.Architecture), wantOS, wantArch)
	}
	if wantVariant != "" && info.Variant != "" && !strings.EqualFold(info.Variant, wantVariant) {
		return fmt.Errorf("resolved variant %q, requested %q", info.Variant, wantVariant)
	}
	return nil
}

// CreateNetwork creates a run-scoped network.
func (d *DockerRuntime) CreateNetwork(ctx context.Context, spec NetworkSpec) (Resource, error) {
	if strings.TrimSpace(spec.Name) == "" {
		return Resource{}, NewError(FailureNetworkCreate, "validate network", errors.New("network name is required"))
	}
	driver := spec.Driver
	if driver == "" {
		driver = "bridge"
	}
	enableIPv6 := spec.EnableIPv6
	cli, err := d.runtime("create network")
	if err != nil {
		return Resource{}, err
	}
	response, err := cli.NetworkCreate(ctx, spec.Name, client.NetworkCreateOptions{
		Driver:     driver,
		Internal:   spec.Internal,
		EnableIPv6: &enableIPv6,
		Labels:     cloneLabels(spec.Labels),
	})
	if err != nil {
		return Resource{}, NewError(FailureNetworkCreate, "create network "+spec.Name, err)
	}
	return Resource{
		Kind:   ObjectNetwork,
		ID:     response.ID,
		Name:   spec.Name,
		Labels: cloneLabels(spec.Labels),
	}, nil
}

// RemoveNetwork is idempotent for already-absent resources.
func (d *DockerRuntime) RemoveNetwork(ctx context.Context, id string) error {
	if strings.TrimSpace(id) == "" {
		return NewError(FailureNetworkRemove, "validate network", errors.New("network ID is required"))
	}
	cli, err := d.runtime("remove network")
	if err != nil {
		return err
	}
	if _, err := cli.NetworkRemove(ctx, id, client.NetworkRemoveOptions{}); err != nil && !errdefs.IsNotFound(err) {
		return NewError(FailureNetworkRemove, "remove network "+id, err)
	}
	return nil
}

// CreateVolume creates a named run-scoped volume.
func (d *DockerRuntime) CreateVolume(ctx context.Context, spec VolumeSpec) (Resource, error) {
	if strings.TrimSpace(spec.Name) == "" {
		return Resource{}, NewError(FailureVolumeCreate, "validate volume", errors.New("volume name is required"))
	}
	cli, err := d.runtime("create volume")
	if err != nil {
		return Resource{}, err
	}
	createdResult, err := cli.VolumeCreate(ctx, client.VolumeCreateOptions{
		Name:       spec.Name,
		Driver:     spec.Driver,
		Labels:     cloneLabels(spec.Labels),
		DriverOpts: nil,
	})
	if err != nil {
		return Resource{}, NewError(FailureVolumeCreate, "create volume "+spec.Name, err)
	}
	created := createdResult.Volume
	return Resource{
		Kind:   ObjectVolume,
		ID:     created.Name,
		Name:   created.Name,
		Labels: cloneLabels(spec.Labels),
	}, nil
}

// RemoveVolume is idempotent for already-absent resources.
func (d *DockerRuntime) RemoveVolume(ctx context.Context, name string, force bool) error {
	if strings.TrimSpace(name) == "" {
		return NewError(FailureVolumeRemove, "validate volume", errors.New("volume name is required"))
	}
	cli, err := d.runtime("remove volume")
	if err != nil {
		return err
	}
	if _, err := cli.VolumeRemove(ctx, name, client.VolumeRemoveOptions{Force: force}); err != nil && !errdefs.IsNotFound(err) {
		return NewError(FailureVolumeRemove, "remove volume "+name, err)
	}
	return nil
}

// CreateContainer creates but does not start a container. AutoRemove is always
// disabled so the orchestrator can inspect exit state and clean up explicitly.
//
// The complete sandbox policy is evaluated locally first. A definition that
// violates the contract is reported as FailureSandboxPolicy before the Docker
// client is consulted, never as a daemon-connectivity failure, so callers can
// distinguish a rejected build definition from an unavailable runtime.
func (d *DockerRuntime) CreateContainer(ctx context.Context, spec ContainerSpec) (Resource, error) {
	if err := validateContainerPolicy(spec); err != nil {
		return Resource{}, err
	}
	cli, err := d.runtime("create container")
	if err != nil {
		return Resource{}, err
	}

	var containerPlatform *ocispec.Platform
	if spec.Platform != "" {
		platformOS, platformArch, platformVariant, platformErr := ParsePlatform(spec.Platform)
		if platformErr != nil {
			return Resource{}, NewError(FailureContainerCreate, "validate container platform", platformErr)
		}
		containerPlatform = &ocispec.Platform{
			OS:           platformOS,
			Architecture: platformArch,
			Variant:      platformVariant,
		}
	}

	var pidsLimit *int64
	if spec.PidsLimit > 0 {
		value := spec.PidsLimit
		pidsLimit = &value
	}
	var nanoCPUs int64
	if spec.CPUs > 0 {
		nanoCPUs = int64(math.Round(spec.CPUs * 1_000_000_000))
	}
	mounts, err := dockerMounts(spec.Mounts)
	if err != nil {
		// Unreachable through CreateContainer: policy validation already
		// rejected the definition. Fail closed rather than weaken it.
		return Resource{}, NewError(FailureSandboxPolicy, "validate container mounts", err)
	}

	response, err := cli.ContainerCreate(ctx, client.ContainerCreateOptions{
		Config: &container.Config{
			Image:      spec.Image,
			Cmd:        append([]string(nil), spec.Command...),
			Entrypoint: append([]string(nil), spec.Entrypoint...),
			Env:        append([]string(nil), spec.Environment...),
			WorkingDir: spec.WorkingDir,
			User:       spec.User,
			Labels:     cloneLabels(spec.Labels),
			OpenStdin:  false,
			Tty:        false,
		},
		HostConfig: &container.HostConfig{
			AutoRemove:     false,
			NetworkMode:    container.NetworkMode(sandboxNetworkMode(spec.NetworkMode)),
			Privileged:     spec.Privileged,
			ReadonlyRootfs: spec.ReadOnlyRootfs,
			CapDrop:        append([]string(nil), spec.CapDrop...),
			SecurityOpt:    append([]string(nil), spec.SecurityOpt...),
			Tmpfs:          cloneLabels(spec.Tmpfs),
			Mounts:         mounts,
			Resources: container.Resources{
				NanoCPUs:  nanoCPUs,
				Memory:    spec.MemoryBytes,
				PidsLimit: pidsLimit,
			},
		},
		NetworkingConfig: nil,
		Platform:         containerPlatform,
		Name:             spec.Name,
	})
	if err != nil {
		return Resource{}, NewError(FailureContainerCreate, "create container "+spec.Name, err)
	}
	return Resource{
		Kind:   ObjectContainer,
		ID:     response.ID,
		Name:   spec.Name,
		Labels: cloneLabels(spec.Labels),
	}, nil
}

// Sandbox policy bounds. Every value is finite and small enough that a rejected
// build definition is a policy decision rather than an operational tuning knob.
const (
	sandboxMaxMemoryBytes int64   = 4 * 1024 * 1024 * 1024
	sandboxMaxPidsLimit   int64   = 512
	sandboxMaxTmpfsBytes  int64   = 512 * 1024 * 1024
	sandboxMaxCPUs        float64 = 4
)

// sandboxProtectedPaths are mount targets that would expose or shadow the
// runtime namespace and are rejected for every mount type.
var sandboxProtectedPaths = []string{"/", "/proc", "/sys", "/dev"}

// sandboxProtectedTmpfsPaths extends the mount blacklist with /etc: an empty
// tmpfs there hides container identity and breaks tooling that reads it.
var sandboxProtectedTmpfsPaths = []string{"/", "/proc", "/sys", "/dev", "/etc"}

// sandboxCapabilityOptions are security options that grant capabilities rather
// than drop them. Capabilities belong to CapAdd, which the sandbox contract
// does not expose.
var sandboxCapabilityOptions = []string{"cap-add", "cap_add", "capabilities", "caps"}

// validateContainerPolicy enforces the complete sandbox contract locally. It
// runs before any Docker client interaction so an invalid definition is always
// classified as FailureSandboxPolicy, never as an unavailable daemon.
func validateContainerPolicy(spec ContainerSpec) error {
	if err := validateContainerIdentity(spec); err != nil {
		return NewError(FailureSandboxPolicy, "validate container", err)
	}
	if err := validateExecutionMode(spec); err != nil {
		return NewError(FailureSandboxPolicy, "validate container execution mode", err)
	}
	if err := validateSecurityPolicy(spec); err != nil {
		return NewError(FailureSandboxPolicy, "validate container security", err)
	}
	if err := validateResourcePolicy(spec); err != nil {
		return NewError(FailureSandboxPolicy, "validate container resources", err)
	}
	if err := validateTmpfsPolicy(spec.Tmpfs); err != nil {
		return NewError(FailureSandboxPolicy, "validate container tmpfs", err)
	}
	if _, err := dockerMounts(spec.Mounts); err != nil {
		return NewError(FailureSandboxPolicy, "validate container mounts", err)
	}
	// Tmpfs and mount targets are validated separately above, then checked
	// against each other: an overlap silently changes what the build can write.
	if err := validateTargetOverlap(spec.Tmpfs, spec.Mounts); err != nil {
		return NewError(FailureSandboxPolicy, "validate container mount targets", err)
	}
	return nil
}

// validateTargetOverlap rejects a definition where a tmpfs target duplicates or
// nests a mount target, in either direction. Both collections are individually
// valid by the time this runs, so only the pairwise relationship remains.
func validateTargetOverlap(tmpfs map[string]string, specs []MountSpec) error {
	if len(tmpfs) == 0 || len(specs) == 0 {
		return nil
	}
	tmpfsTargets := make([]string, 0, len(tmpfs))
	for target := range tmpfs {
		cleaned := strings.TrimSpace(target)
		// Malformed targets are reported by their own validators.
		if cleaned == "" || !isAbsoluteCleanPath(cleaned) {
			continue
		}
		tmpfsTargets = append(tmpfsTargets, cleaned)
	}
	slices.Sort(tmpfsTargets)
	for i, spec := range specs {
		target := strings.TrimSpace(spec.Target)
		if target == "" || !isAbsoluteCleanPath(target) {
			continue
		}
		// targetsConflict is symmetric, so one pass covers both orderings.
		for _, tmpfsTarget := range tmpfsTargets {
			if targetsConflict(target, tmpfsTarget) {
				return fmt.Errorf("mount %d target %q conflicts with tmpfs target %q", i, target, tmpfsTarget)
			}
		}
	}
	return nil
}

// validateContainerIdentity rejects empty definitions and control characters in
// every string the daemon would interpret.
func validateContainerIdentity(spec ContainerSpec) error {
	if err := requireNoControlCharacters("container name", spec.Name); err != nil {
		return err
	}
	if strings.TrimSpace(spec.Name) == "" {
		return errors.New("container name is required")
	}
	if err := requireNoControlCharacters("container image", spec.Image); err != nil {
		return err
	}
	if strings.TrimSpace(spec.Image) == "" {
		return errors.New("container image is required")
	}
	for i, argument := range spec.Command {
		if err := requireNoShellControlCharacters(fmt.Sprintf("command argument %d", i), argument); err != nil {
			return err
		}
	}
	for i, argument := range spec.Entrypoint {
		if err := requireNoShellControlCharacters(fmt.Sprintf("entrypoint argument %d", i), argument); err != nil {
			return err
		}
	}
	return nil
}

// validateExecutionMode rejects privileged containers and network modes that
// share a namespace with the host or another container.
func validateExecutionMode(spec ContainerSpec) error {
	if spec.Privileged {
		return errors.New("privileged containers are not permitted")
	}
	mode := strings.ToLower(strings.TrimSpace(spec.NetworkMode))
	switch {
	case mode == "default":
		return errors.New(`network mode "default" is not permitted`)
	case strings.HasPrefix(mode, "host"):
		return errors.New("host network mode is not permitted")
	case strings.HasPrefix(mode, "container:"):
		return fmt.Errorf("container namespace network mode %q is not permitted", spec.NetworkMode)
	}
	return nil
}

// validateSecurityPolicy enforces the non-negotiable hardening contract: a
// numeric non-root user, a read-only root filesystem, a full capability drop,
// explicit no-new-privileges, and a real seccomp profile.
func validateSecurityPolicy(spec ContainerSpec) error {
	if err := validateSandboxUser(spec.User); err != nil {
		return err
	}
	if !spec.ReadOnlyRootfs {
		return errors.New("read-only root filesystem is required")
	}
	if !hasCapabilityDrop(spec.CapDrop) {
		return errors.New(`capability drop must include "ALL"`)
	}
	return validateSecurityOptions(spec.SecurityOpt)
}

// validateSandboxUser requires an explicit numeric uid:gid. Names resolve
// differently per image, so the sandbox refuses to guess an identity.
func validateSandboxUser(user string) error {
	if user == "" {
		return errors.New("container user must be numeric uid:gid")
	}
	parts := strings.Split(user, ":")
	if len(parts) != 2 {
		return fmt.Errorf("container user %q must be exactly uid:gid", user)
	}
	uid, uidErr := parsePositiveID(parts[0])
	if uidErr != nil {
		return fmt.Errorf("container user %q: uid %w", user, uidErr)
	}
	gid, gidErr := parsePositiveID(parts[1])
	if gidErr != nil {
		return fmt.Errorf("container user %q: gid %w", user, gidErr)
	}
	if uid == 0 || gid == 0 {
		return fmt.Errorf("container user %q must not run as root", user)
	}
	return nil
}

// parsePositiveID accepts only decimal digits, so signs, whitespace, NUL bytes,
// and name components are all rejected before they reach the runtime.
func parsePositiveID(value string) (int64, error) {
	if value == "" {
		return 0, errors.New("must be a positive decimal number")
	}
	for _, digit := range value {
		if digit < '0' || digit > '9' {
			return 0, fmt.Errorf("must be a positive decimal number, got %q", value)
		}
	}
	id, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("must be a positive decimal number, got %q", value)
	}
	if id <= 0 {
		return 0, errors.New("must be greater than zero")
	}
	return id, nil
}

// hasCapabilityDrop reports whether every capability is dropped.
func hasCapabilityDrop(capDrop []string) bool {
	for _, capability := range capDrop {
		if strings.EqualFold(strings.TrimSpace(capability), "ALL") {
			return true
		}
	}
	return false
}

// validateSecurityOptions rejects capability grants, disabled seccomp, disabled
// AppArmor, and a missing or malformed no-new-privileges option. Hardening is
// never added implicitly: a caller who does not ask for it does not get it.
func validateSecurityOptions(options []string) error {
	noNewPrivileges := false
	for i, option := range options {
		if err := requireNoControlCharacters(fmt.Sprintf("security option %d", i), option); err != nil {
			return err
		}
		key, value := splitSecurityOption(option)
		if containsString(sandboxCapabilityOptions, key) {
			return fmt.Errorf("security option %d (%q) grants capabilities", i, option)
		}
		switch key {
		case "no-new-privileges":
			if value != "true" {
				return fmt.Errorf("security option %d (%q) must be exactly no-new-privileges:true", i, option)
			}
			noNewPrivileges = true
		case "seccomp":
			// An unnamed profile is meaningless and "unconfined" turns the
			// defense off, so both are policy violations rather than daemon
			// rejections.
			if strings.TrimSpace(value) == "" {
				return fmt.Errorf("security option %d (%q) must name a seccomp profile", i, option)
			}
			if strings.EqualFold(strings.TrimSpace(value), "unconfined") {
				return fmt.Errorf("security option %d (%q) disables seccomp", i, option)
			}
		case "apparmor":
			// "unconfined" disables mandatory access control, in any casing.
			if strings.TrimSpace(value) == "" {
				return fmt.Errorf("security option %d (%q) must name an apparmor profile", i, option)
			}
			if strings.EqualFold(strings.TrimSpace(value), "unconfined") {
				return fmt.Errorf("security option %d (%q) disables AppArmor", i, option)
			}
		}
	}
	if !noNewPrivileges {
		return errors.New(`security option no-new-privileges:true is required`)
	}
	return nil
}

// splitSecurityOption returns the normalized key and the raw value of a
// Docker security option. Docker accepts both "key=value" and "key:value".
func splitSecurityOption(option string) (key, value string) {
	trimmed := strings.TrimSpace(option)
	index := strings.IndexAny(trimmed, "=:")
	if index < 0 {
		return strings.ToLower(trimmed), ""
	}
	return strings.ToLower(strings.TrimSpace(trimmed[:index])), trimmed[index+1:]
}

// validateResourcePolicy bounds the finite resource contract.
func validateResourcePolicy(spec ContainerSpec) error {
	if math.IsNaN(spec.CPUs) || math.IsInf(spec.CPUs, 0) {
		return fmt.Errorf("CPU limit must be a finite number, got %v", spec.CPUs)
	}
	if spec.CPUs <= 0 || spec.CPUs > sandboxMaxCPUs {
		return fmt.Errorf("CPU limit must be greater than zero and at most %g", sandboxMaxCPUs)
	}
	if spec.MemoryBytes <= 0 {
		return errors.New("memory limit must be greater than zero")
	}
	if spec.MemoryBytes > sandboxMaxMemoryBytes {
		return fmt.Errorf("memory limit %d exceeds the %d byte maximum", spec.MemoryBytes, sandboxMaxMemoryBytes)
	}
	if spec.PidsLimit <= 0 {
		return errors.New("PID limit must be greater than zero")
	}
	if spec.PidsLimit > sandboxMaxPidsLimit {
		return fmt.Errorf("PID limit %d exceeds the maximum of %d", spec.PidsLimit, sandboxMaxPidsLimit)
	}
	return nil
}

// validateTmpfsPolicy bounds tmpfs mount points declared with the container.
func validateTmpfsPolicy(entries map[string]string) error {
	for target, optionValue := range entries {
		if err := requireNoControlCharacters("tmpfs target", target); err != nil {
			return err
		}
		cleaned := strings.TrimSpace(target)
		if cleaned == "" {
			return errors.New("tmpfs target is required")
		}
		if !isAbsoluteCleanPath(cleaned) {
			return fmt.Errorf("tmpfs target %q must be an absolute cleaned path", target)
		}
		if isProtectedPath(cleaned, sandboxProtectedTmpfsPaths) {
			return fmt.Errorf("tmpfs target %q is a protected path", target)
		}
		if err := validateTmpfsOptions(cleaned, optionValue); err != nil {
			return err
		}
	}
	return nil
}

// validateTmpfsOptions requires exactly one bounded size option and rejects
// options that relax the tmpfs hardening.
func validateTmpfsOptions(target, optionValue string) error {
	if err := requireNoControlCharacters("tmpfs options for "+target, optionValue); err != nil {
		return err
	}
	if strings.TrimSpace(optionValue) == "" {
		return fmt.Errorf("tmpfs %s: options must not be empty", target)
	}
	sizes := 0
	for _, option := range strings.Split(optionValue, ",") {
		entry := strings.TrimSpace(option)
		if entry == "" {
			return fmt.Errorf("tmpfs %s: options must not contain empty entries", target)
		}
		name, value := splitSecurityOption(entry)
		switch strings.ToLower(name) {
		case "suid", "dev":
			return fmt.Errorf("tmpfs %s: option %q is not permitted", target, name)
		case "size":
			sizes++
			size, err := parseByteSize(value)
			if err != nil {
				return fmt.Errorf("tmpfs %s: %w", target, err)
			}
			if size <= 0 || size > sandboxMaxTmpfsBytes {
				return fmt.Errorf("tmpfs %s: size must be greater than zero and at most %d bytes, got %q", target, sandboxMaxTmpfsBytes, value)
			}
		}
	}
	if sizes != 1 {
		return fmt.Errorf("tmpfs %s: exactly one size option is required, found %d", target, sizes)
	}
	return nil
}

// parseByteSize reads a Docker-style RAM size: an integer optionally followed
// by a binary unit suffix. The sandbox bound applies to the multiplied result,
// so "600m" is rejected even though 600 alone is below the limit, and the bound
// is compared against the scaled quotient first so an oversized numeric token
// is rejected before it can overflow int64.
func parseByteSize(value string) (int64, error) {
	cleaned := strings.TrimSpace(value)
	digits := 0
	for digits < len(cleaned) && cleaned[digits] >= '0' && cleaned[digits] <= '9' {
		digits++
	}
	if digits == 0 {
		return 0, fmt.Errorf("size %q must start with a positive integer", value)
	}
	size, err := strconv.ParseInt(cleaned[:digits], 10, 64)
	if err != nil {
		return 0, fmt.Errorf("size %q is not a valid integer", value)
	}
	multiplier, ok := byteSizeMultiplier(cleaned[digits:])
	if !ok {
		return 0, fmt.Errorf("size %q has an unsupported unit", value)
	}
	// Dividing the bound by the multiplier first rejects any value whose scaled
	// result would exceed the bound, and guarantees the multiply below overflows
	// only for values already rejected above.
	if size > sandboxMaxTmpfsBytes/multiplier {
		return 0, fmt.Errorf("size %q exceeds the maximum of %d bytes", value, sandboxMaxTmpfsBytes)
	}
	size *= multiplier
	if size <= 0 {
		return 0, fmt.Errorf("size %q must be greater than zero", value)
	}
	return size, nil
}

// byteSizeMultiplier maps a Docker RAM unit suffix to its binary multiplier.
func byteSizeMultiplier(unit string) (int64, bool) {
	switch strings.ToLower(unit) {
	case "", "b":
		return 1, true
	case "k", "kb", "kib":
		return 1024, true
	case "m", "mb", "mib":
		return 1024 * 1024, true
	case "g", "gb", "gib":
		return 1024 * 1024 * 1024, true
	case "t", "tb", "tib":
		return 1024 * 1024 * 1024 * 1024, true
	default:
		return 0, false
	}
}

func dockerMounts(specs []MountSpec) ([]mount.Mount, error) {
	if len(specs) == 0 {
		return nil, nil
	}
	out := make([]mount.Mount, 0, len(specs))
	targets := make(map[string]int, len(specs))
	for i, spec := range specs {
		target := strings.TrimSpace(spec.Target)
		if err := requireNoControlCharacters(fmt.Sprintf("mount %d target", i), spec.Target); err != nil {
			return nil, err
		}
		if target == "" {
			return nil, fmt.Errorf("mount %d: target is required", i)
		}
		if !isAbsoluteCleanPath(target) {
			return nil, fmt.Errorf("mount %d: target %q must be an absolute cleaned path", i, spec.Target)
		}
		if isProtectedPath(target, sandboxProtectedPaths) {
			return nil, fmt.Errorf("mount %d: target %q is a protected path", i, target)
		}
		for existing := range targets {
			if targetsConflict(existing, target) {
				return nil, fmt.Errorf("mount %d: target %q conflicts with mount %d target %q", i, target, targets[existing], existing)
			}
		}
		targets[target] = i

		switch spec.Type {
		case MountBind:
			source := strings.TrimSpace(spec.Source)
			if err := requireNoControlCharacters(fmt.Sprintf("mount %d bind source", i), spec.Source); err != nil {
				return nil, err
			}
			if source == "" {
				return nil, fmt.Errorf("mount %d: bind source is required", i)
			}
			if !spec.ReadOnly {
				return nil, fmt.Errorf("mount %d: bind mounts must be read-only", i)
			}
			if strings.EqualFold(pathExtension(baseName(source)), ".sock") {
				return nil, fmt.Errorf("mount %d: bind source %q is a unix socket path", i, source)
			}
			if spec.BindPropagation != "" && spec.BindPropagation != "private" && spec.BindPropagation != "rprivate" {
				return nil, fmt.Errorf("mount %d: unsupported bind propagation %q", i, spec.BindPropagation)
			}
			out = append(out, mount.Mount{
				Type:     mount.TypeBind,
				Source:   spec.Source,
				Target:   target,
				ReadOnly: spec.ReadOnly,
				BindOptions: &mount.BindOptions{
					Propagation: mount.Propagation(spec.BindPropagation),
				},
			})
		case MountVolume:
			source := strings.TrimSpace(spec.Source)
			if err := requireNoControlCharacters(fmt.Sprintf("mount %d volume source", i), spec.Source); err != nil {
				return nil, err
			}
			if source == "" {
				return nil, fmt.Errorf("mount %d: volume source is required", i)
			}
			if !spec.ReadOnly {
				return nil, fmt.Errorf("mount %d: volume mounts must be read-only", i)
			}
			out = append(out, mount.Mount{
				Type:     mount.TypeVolume,
				Source:   spec.Source,
				Target:   target,
				ReadOnly: spec.ReadOnly,
			})
		case MountTmpfs:
			// A mount-form tmpfs must declare a positive bounded size: zero
			// means an unbounded writable tmpfs in the container mount table.
			if spec.TmpfsSizeBytes <= 0 {
				return nil, fmt.Errorf("mount %d: tmpfs size must be greater than zero", i)
			}
			if spec.TmpfsSizeBytes > sandboxMaxTmpfsBytes {
				return nil, fmt.Errorf("mount %d: tmpfs size %d exceeds the maximum of %d bytes", i, spec.TmpfsSizeBytes, sandboxMaxTmpfsBytes)
			}
			out = append(out, mount.Mount{
				Type:   mount.TypeTmpfs,
				Target: target,
				TmpfsOptions: &mount.TmpfsOptions{
					SizeBytes: spec.TmpfsSizeBytes,
				},
			})
		default:
			return nil, fmt.Errorf("mount %d: unsupported type %q", i, spec.Type)
		}
	}
	return out, nil
}

// sandboxNetworkMode normalizes the requested network mode, defaulting to no
// network rather than inheriting the daemon default.
func sandboxNetworkMode(requested string) string {
	mode := strings.TrimSpace(requested)
	if mode == "" {
		return "none"
	}
	return mode
}

// isAbsoluteCleanPath reports whether value is a POSIX absolute path with no
// redundant or traversed components.
func isAbsoluteCleanPath(value string) bool {
	if !strings.HasPrefix(value, "/") || strings.Contains(value, `\`) {
		return false
	}
	return value == path.Clean(value)
}

// isProtectedPath reports whether target is one of the blacklisted paths.
func isProtectedPath(target string, protected []string) bool {
	for _, candidate := range protected {
		if target == candidate {
			return true
		}
	}
	return false
}

// targetsConflict reports whether two mount targets are identical or nested, so
// a mount cannot shadow or be shadowed by another.
func targetsConflict(existing, candidate string) bool {
	if existing == candidate {
		return true
	}
	return strings.HasPrefix(candidate, existing+"/") || strings.HasPrefix(existing, candidate+"/")
}

// baseName returns the final path element, accepting both separators because
// mount sources are host paths.
func baseName(value string) string {
	trimmed := strings.TrimRight(value, `/\`)
	if index := strings.LastIndexAny(trimmed, `/\`); index >= 0 {
		return trimmed[index+1:]
	}
	return trimmed
}

// pathExtension returns the suffix of the final path element, including the dot.
func pathExtension(name string) string {
	if index := strings.LastIndex(name, "."); index >= 0 {
		return name[index:]
	}
	return ""
}

// requireNoControlCharacters rejects control characters in values the daemon
// interprets, so a definition cannot smuggle a control sequence to the runtime.
func requireNoControlCharacters(label, value string) error {
	for _, letter := range value {
		if letter < 0x20 || letter == 0x7f {
			return fmt.Errorf("%s must not contain control characters", label)
		}
	}
	return nil
}

// requireNoShellControlCharacters permits newlines and tabs in command and
// entrypoint payloads, because a shell script may legitimately span lines. It
// still rejects NUL and every other runtime-interpretable control character.
func requireNoShellControlCharacters(label, value string) error {
	for _, letter := range value {
		if letter == '\n' || letter == '\t' {
			continue
		}
		if letter < 0x20 || letter == 0x7f {
			return fmt.Errorf("%s must not contain control characters other than newline and tab", label)
		}
	}
	return nil
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

// StartContainer starts a created container.
func (d *DockerRuntime) StartContainer(ctx context.Context, id string) error {
	if strings.TrimSpace(id) == "" {
		return NewError(FailureContainerStart, "validate container", errors.New("container ID is required"))
	}
	cli, err := d.runtime("start container")
	if err != nil {
		return err
	}
	if _, err := cli.ContainerStart(ctx, id, client.ContainerStartOptions{}); err != nil {
		return NewError(FailureContainerStart, "start container "+id, err)
	}
	return nil
}

// WaitContainer waits for exit and enriches the result with OOM state.
func (d *DockerRuntime) WaitContainer(ctx context.Context, id string) (ContainerResult, error) {
	if strings.TrimSpace(id) == "" {
		return ContainerResult{}, NewError(FailureContainerWait, "validate container", errors.New("container ID is required"))
	}
	cli, err := d.runtime("wait for container")
	if err != nil {
		return ContainerResult{}, err
	}
	waiter := cli.ContainerWait(ctx, id, client.ContainerWaitOptions{
		Condition: container.WaitConditionNotRunning,
	})
	status, err := waitForContainerStatus(ctx, id, waiter.Result, waiter.Error)
	if err != nil {
		return ContainerResult{}, err
	}

	// Inspect with a detached context so a caller that cancels immediately
	// after wait does not lose the valid exit result.
	inspectCtx, inspectCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer inspectCancel()
	info, inspectErr := d.InspectContainer(inspectCtx, id)
	return containerResultFromWait(status, id, info, inspectErr)
}

// waitForContainerStatus resolves the daemon wait outcome from the status and
// error channels returned by the client. A closed status channel without a
// status is a failure, never a successful zero exit.
func waitForContainerStatus(
	ctx context.Context,
	id string,
	statusCh <-chan container.WaitResponse,
	errCh <-chan error,
) (container.WaitResponse, error) {
	select {
	case <-ctx.Done():
		return container.WaitResponse{}, NewError(FailureContainerWait, "wait for container "+id, ctx.Err())
	case waitErr := <-errCh:
		if waitErr != nil {
			return container.WaitResponse{}, NewError(FailureContainerWait, "wait for container "+id, waitErr)
		}
		return container.WaitResponse{}, NewError(FailureContainerWait, "wait for container "+id, errors.New("wait stream ended without a status"))
	case status, ok := <-statusCh:
		if !ok {
			return container.WaitResponse{}, NewError(FailureContainerWait, "wait for container "+id, errors.New("wait channel closed without a status"))
		}
		if status.Error != nil {
			return container.WaitResponse{}, NewError(FailureContainerWait, "wait for container "+id, errors.New(status.Error.Message))
		}
		return status, nil
	}
}

func containerResultFromWait(
	status container.WaitResponse,
	id string,
	inspect ContainerInfo,
	inspectErr error,
) (ContainerResult, error) {
	result := ContainerResult{
		ExitCode: int(status.StatusCode),
		OOMKnown: false,
	}
	if inspectErr != nil {
		if errdefs.IsNotFound(inspectErr) {
			// The container was removed after exiting; the exit code is
			// authoritative but OOM state cannot be recovered.
			return result, nil
		}
		return result, NewError(FailureContainerInspect, "inspect container after wait "+id, inspectErr)
	}
	// The wait response is authoritative for the exit code. Inspection only
	// enriches the result with OOM and liveness metadata.
	result.OOMKilled = inspect.OOMKilled
	result.OOMKnown = true
	result.Error = inspect.Error
	return result, nil
}

// ReadContainerLogs captures a bounded amount of stdout and stderr from a
// container. The daemon multiplexes both streams over a single HTTP body, so
// the response is demultiplexed per stream and truncated independently. On a
// demultiplexing failure the partially captured output is returned together
// with the classified error.
func (d *DockerRuntime) ReadContainerLogs(ctx context.Context, id string, opts LogOptions) (ContainerLogs, error) {
	if strings.TrimSpace(id) == "" {
		return ContainerLogs{}, NewError(FailureContainerLogs, "validate container", errors.New("container ID is required"))
	}
	if opts.MaxBytesPerStream <= 0 {
		return ContainerLogs{}, NewError(FailureContainerLogs, "validate log options", errors.New("MaxBytesPerStream must be greater than zero"))
	}
	cli, err := d.runtime("read container logs")
	if err != nil {
		return ContainerLogs{}, err
	}
	stream, err := cli.ContainerLogs(ctx, id, client.ContainerLogsOptions{
		ShowStdout: true,
		ShowStderr: true,
	})
	if err != nil {
		return ContainerLogs{}, NewError(FailureContainerLogs, "read logs for container "+id, err)
	}
	defer stream.Close()

	logs, err := demultiplexContainerLogs(stream, opts.MaxBytesPerStream)
	if err != nil {
		return logs, NewError(FailureContainerLogs, "read logs for container "+id, err)
	}
	return logs, nil
}

// demultiplexContainerLogs splits a Docker multiplexed log stream into its
// stdout and stderr streams. Each stream is captured up to maxBytesPerStream
// bytes; overflow is reported through the truncation flags instead of growing
// the capture without bound.
func demultiplexContainerLogs(src io.Reader, maxBytesPerStream int64) (ContainerLogs, error) {
	stdout := &boundedLogWriter{limit: maxBytesPerStream}
	stderr := &boundedLogWriter{limit: maxBytesPerStream}
	_, err := stdcopy.StdCopy(stdout, stderr, src)
	return ContainerLogs{
		Stdout:          stdout.bytes(),
		Stderr:          stderr.bytes(),
		StdoutTruncated: stdout.truncated,
		StderrTruncated: stderr.truncated,
	}, err
}

// boundedLogWriter captures at most limit bytes. It reports the full write
// length so the demultiplexer keeps consuming frames for the other stream
// after one stream reaches its limit.
type boundedLogWriter struct {
	buf       bytes.Buffer
	limit     int64
	truncated bool
}

func (w *boundedLogWriter) Write(p []byte) (int, error) {
	remaining := w.limit - int64(w.buf.Len())
	if remaining <= 0 {
		if len(p) > 0 {
			w.truncated = true
		}
		return len(p), nil
	}
	if int64(len(p)) <= remaining {
		w.buf.Write(p)
		return len(p), nil
	}
	w.buf.Write(p[:remaining])
	w.truncated = true
	return len(p), nil
}

func (w *boundedLogWriter) bytes() []byte {
	if w.buf.Len() == 0 {
		return nil
	}
	return w.buf.Bytes()
}

// StopContainer requests graceful termination. A zero grace period requests an
// immediate forced stop; a positive value is rounded up to whole seconds.
func (d *DockerRuntime) StopContainer(ctx context.Context, id string, grace time.Duration) error {
	if strings.TrimSpace(id) == "" {
		return NewError(FailureContainerStop, "validate container", errors.New("container ID is required"))
	}
	seconds := 0
	if grace > 0 {
		seconds = int(math.Ceil(grace.Seconds()))
	}
	cli, err := d.runtime("stop container")
	if err != nil {
		return err
	}
	if _, err := cli.ContainerStop(ctx, id, client.ContainerStopOptions{
		Signal:  "SIGTERM",
		Timeout: &seconds,
	}); err != nil && !errdefs.IsNotFound(err) {
		return NewError(FailureContainerStop, "stop container "+id, err)
	}
	return nil
}

// KillContainer forcibly terminates a container.
func (d *DockerRuntime) KillContainer(ctx context.Context, id string) error {
	if strings.TrimSpace(id) == "" {
		return NewError(FailureContainerKill, "validate container", errors.New("container ID is required"))
	}
	cli, err := d.runtime("kill container")
	if err != nil {
		return err
	}
	if _, err := cli.ContainerKill(ctx, id, client.ContainerKillOptions{Signal: "SIGKILL"}); err != nil && !errdefs.IsNotFound(err) {
		return NewError(FailureContainerKill, "kill container "+id, err)
	}
	return nil
}

// InspectContainer returns current runtime state.
func (d *DockerRuntime) InspectContainer(ctx context.Context, id string) (ContainerInfo, error) {
	if strings.TrimSpace(id) == "" {
		return ContainerInfo{}, NewError(FailureContainerInspect, "validate container", errors.New("container ID is required"))
	}
	cli, err := d.runtime("inspect container")
	if err != nil {
		return ContainerInfo{}, err
	}
	inspectResult, err := cli.ContainerInspect(ctx, id, client.ContainerInspectOptions{})
	if err != nil {
		return ContainerInfo{}, NewError(FailureContainerInspect, "inspect container "+id, err)
	}
	inspect := inspectResult.Container
	if inspect.State == nil {
		return ContainerInfo{}, NewError(FailureContainerInspect, "inspect container "+id, errors.New("container state is missing"))
	}
	info := ContainerInfo{
		ID:    inspect.ID,
		Name:  inspect.Name,
		Image: inspect.Image,
	}
	if inspect.State != nil {
		info.Status = string(inspect.State.Status)
		info.Running = inspect.State.Running
		info.Paused = inspect.State.Paused
		info.OOMKilled = inspect.State.OOMKilled
		info.ExitCode = inspect.State.ExitCode
		info.PID = inspect.State.Pid
		info.Error = inspect.State.Error
		info.StartedAt = inspect.State.StartedAt
		info.FinishedAt = inspect.State.FinishedAt
	}
	return info, nil
}

// RemoveContainer is idempotent for already-absent resources.
func (d *DockerRuntime) RemoveContainer(ctx context.Context, id string, force bool) error {
	if strings.TrimSpace(id) == "" {
		return NewError(FailureContainerRemove, "validate container", errors.New("container ID is required"))
	}
	cli, err := d.runtime("remove container")
	if err != nil {
		return err
	}
	if _, err := cli.ContainerRemove(ctx, id, client.ContainerRemoveOptions{
		Force:         force,
		RemoveVolumes: false,
	}); err != nil && !errdefs.IsNotFound(err) {
		return NewError(FailureContainerRemove, "remove container "+id, err)
	}
	return nil
}

func securityOptionHas(options []string, needle string) bool {
	needle = strings.ToLower(needle)
	for _, option := range options {
		if strings.Contains(strings.ToLower(option), needle) {
			return true
		}
	}
	return false
}

func hasSecurityOption(options []string, needle string) bool {
	needle = strings.ToLower(needle)
	for _, option := range options {
		if strings.Contains(strings.ToLower(option), needle) {
			return true
		}
	}
	return false
}

func hasSeccomp(options []string) bool {
	for _, option := range options {
		lower := strings.ToLower(option)
		if strings.Contains(lower, "seccomp") && !strings.Contains(lower, "unconfined") {
			return true
		}
	}
	return false
}

func cloneLabels(labels map[string]string) map[string]string {
	if len(labels) == 0 {
		return nil
	}
	out := make(map[string]string, len(labels))
	for key, value := range labels {
		out[key] = value
	}
	return out
}
