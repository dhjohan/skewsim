package oci

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"
	"time"

	"github.com/containerd/errdefs"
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
func (d *DockerRuntime) CreateContainer(ctx context.Context, spec ContainerSpec) (Resource, error) {
	if spec.Privileged {
		return Resource{}, NewError(FailureContainerCreate, "validate container privileges", errors.New("privileged containers are not permitted"))
	}
	mounts, err := dockerMounts(spec.Mounts)
	if err != nil {
		return Resource{}, NewError(FailureContainerCreate, "validate mounts", err)
	}
	if strings.TrimSpace(spec.Name) == "" {
		return Resource{}, NewError(FailureContainerCreate, "validate container", errors.New("container name is required"))
	}
	if strings.TrimSpace(spec.Image) == "" {
		return Resource{}, NewError(FailureContainerCreate, "validate container", errors.New("container image is required"))
	}

	networkMode := strings.TrimSpace(spec.NetworkMode)
	if networkMode == "" {
		networkMode = "none"
	}
	if networkMode == "host" {
		return Resource{}, NewError(FailureContainerCreate, "validate container network", errors.New("host network mode is not permitted"))
	}
	cli, err := d.runtime("create container")
	if err != nil {
		return Resource{}, err
	}
	if spec.MemoryBytes <= 0 {
		return Resource{}, NewError(FailureContainerCreate, "validate container resources", errors.New("memory limit must be greater than zero"))
	}
	if spec.PidsLimit <= 0 {
		return Resource{}, NewError(FailureContainerCreate, "validate container resources", errors.New("PID limit must be greater than zero"))
	}
	if spec.CPUs <= 0 {
		return Resource{}, NewError(FailureContainerCreate, "validate container resources", errors.New("CPU limit must be greater than zero"))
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
	if !hasSecurityOption(spec.SecurityOpt, "no-new-privileges") {
		spec.SecurityOpt = append(append([]string(nil), spec.SecurityOpt...), "no-new-privileges:true")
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
			NetworkMode:    container.NetworkMode(networkMode),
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

func dockerMounts(specs []MountSpec) ([]mount.Mount, error) {
	if len(specs) == 0 {
		return nil, nil
	}
	out := make([]mount.Mount, 0, len(specs))
	for i, spec := range specs {
		if strings.TrimSpace(spec.Target) == "" {
			return nil, fmt.Errorf("mount %d: target is required", i)
		}
		switch spec.Type {
		case MountBind:
			if strings.TrimSpace(spec.Source) == "" {
				return nil, fmt.Errorf("mount %d: bind source is required", i)
			}
			if spec.BindPropagation != "" && spec.BindPropagation != "private" && spec.BindPropagation != "rprivate" {
				return nil, fmt.Errorf("mount %d: unsupported bind propagation %q", i, spec.BindPropagation)
			}
			out = append(out, mount.Mount{
				Type:     mount.TypeBind,
				Source:   spec.Source,
				Target:   spec.Target,
				ReadOnly: spec.ReadOnly,
				BindOptions: &mount.BindOptions{
					Propagation: mount.Propagation(spec.BindPropagation),
				},
			})
		case MountVolume:
			if strings.TrimSpace(spec.Source) == "" {
				return nil, fmt.Errorf("mount %d: volume source is required", i)
			}
			out = append(out, mount.Mount{
				Type:     mount.TypeVolume,
				Source:   spec.Source,
				Target:   spec.Target,
				ReadOnly: spec.ReadOnly,
			})
		case MountTmpfs:
			out = append(out, mount.Mount{
				Type:   mount.TypeTmpfs,
				Target: spec.Target,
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
	statusCh := waiter.Result
	errCh := waiter.Error
	select {
	case <-ctx.Done():
		return ContainerResult{}, NewError(FailureContainerWait, "wait for container "+id, ctx.Err())
	case waitErr := <-errCh:
		if waitErr != nil {
			return ContainerResult{}, NewError(FailureContainerWait, "wait for container "+id, waitErr)
		}
		return ContainerResult{}, NewError(FailureContainerWait, "wait for container "+id, errors.New("wait stream ended without a status"))
	case status, ok := <-statusCh:
		if !ok {
			return ContainerResult{}, NewError(FailureContainerWait, "wait for container "+id, errors.New("wait channel closed without a status"))
		}
		if status.Error != nil {
			return ContainerResult{}, NewError(FailureContainerWait, "wait for container "+id, errors.New(status.Error.Message))
		}

		// Inspect with a detached context so a caller that cancels immediately
		// after wait does not lose the valid exit result.
		inspectCtx, inspectCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer inspectCancel()
		info, inspectErr := d.InspectContainer(inspectCtx, id)
		return containerResultFromWait(status, id, info, inspectErr)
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
	result.OOMKilled = inspect.OOMKilled
	result.OOMKnown = true
	result.Error = inspect.Error
	if inspect.Running && inspect.ExitCode != result.ExitCode {
		result.ExitCode = inspect.ExitCode
	}
	return result, nil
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
		return NewError(FailureContainerStop, "validate container", errors.New("container ID is required"))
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
