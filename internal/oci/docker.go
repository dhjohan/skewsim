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
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/image"
	"github.com/docker/docker/api/types/mount"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/docker/api/types/volume"
	"github.com/docker/docker/client"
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
		client.WithAPIVersionNegotiation(),
	}
	if strings.TrimSpace(opts.Host) != "" {
		clientOpts = append(clientOpts, client.WithHost(opts.Host))
	}
	cli, err := client.NewClientWithOpts(clientOpts...)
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

// Probe validates daemon connectivity and captures security capabilities.
func (d *DockerRuntime) Probe(ctx context.Context) (RuntimeInfo, error) {
	if d == nil || d.client == nil {
		return RuntimeInfo{}, NewError(FailureRuntimeUnavailable, "probe", errors.New("Docker runtime is not initialized"))
	}

	ping, err := d.client.Ping(ctx)
	if err != nil {
		return RuntimeInfo{}, NewError(FailureRuntimeUnavailable, "ping Docker daemon", err)
	}
	info, err := d.client.Info(ctx)
	if err != nil {
		return RuntimeInfo{}, NewError(FailureRuntimeUnavailable, "query Docker daemon info", err)
	}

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

	inspect, err := d.client.ImageInspect(ctx, spec.Reference)
	if err != nil {
		if !errdefs.IsNotFound(err) {
			return ImageInfo{}, NewError(FailureImageInspect, "inspect image "+spec.Reference, err)
		}
		if err := d.pullImage(ctx, spec); err != nil {
			return ImageInfo{}, err
		}
		inspect, err = d.client.ImageInspect(ctx, spec.Reference)
		if err != nil {
			return ImageInfo{}, NewError(FailureImageInspect, "inspect pulled image "+spec.Reference, err)
		}
	}

	resolved := ImageInfo{
		Reference:    spec.Reference,
		ID:           inspect.ID,
		Digest:       imageDigest(inspect.RepoDigests, inspect.ID),
		Architecture: inspect.Architecture,
		OS:           inspect.Os,
		RepoDigests:  append([]string(nil), inspect.RepoDigests...),
	}
	if spec.ExpectedDigest != "" && !imageMatchesDigest(resolved, spec.ExpectedDigest) {
		return ImageInfo{}, NewError(
			FailureImageDigestMismatch,
			"verify image "+spec.Reference,
			fmt.Errorf("local image does not match expected digest %s", spec.ExpectedDigest),
		)
	}
	return resolved, nil
}

func (d *DockerRuntime) pullImage(ctx context.Context, spec ImageSpec) error {
	reader, err := d.client.ImagePull(ctx, spec.Reference, image.PullOptions{
		Platform: spec.Platform,
	})
	if err != nil {
		return NewError(FailureImagePull, "pull image "+spec.Reference, err)
	}
	defer reader.Close()

	if err := consumePullOutput(reader); err != nil {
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

func imageDigest(repoDigests []string, imageID string) string {
	for _, reference := range repoDigests {
		if index := strings.LastIndex(reference, "@"); index >= 0 && index+1 < len(reference) {
			return reference[index+1:]
		}
	}
	if strings.HasPrefix(imageID, "sha256:") {
		return imageID
	}
	return ""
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
	response, err := d.client.NetworkCreate(ctx, spec.Name, network.CreateOptions{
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
	if err := d.client.NetworkRemove(ctx, id); err != nil && !errdefs.IsNotFound(err) {
		return NewError(FailureNetworkRemove, "remove network "+id, err)
	}
	return nil
}

// CreateVolume creates a named run-scoped volume.
func (d *DockerRuntime) CreateVolume(ctx context.Context, spec VolumeSpec) (Resource, error) {
	if strings.TrimSpace(spec.Name) == "" {
		return Resource{}, NewError(FailureVolumeCreate, "validate volume", errors.New("volume name is required"))
	}
	created, err := d.client.VolumeCreate(ctx, volume.CreateOptions{
		Name:       spec.Name,
		Driver:     spec.Driver,
		Labels:     cloneLabels(spec.Labels),
		DriverOpts: nil,
	})
	if err != nil {
		return Resource{}, NewError(FailureVolumeCreate, "create volume "+spec.Name, err)
	}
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
	if err := d.client.VolumeRemove(ctx, name, force); err != nil && !errdefs.IsNotFound(err) {
		return NewError(FailureVolumeRemove, "remove volume "+name, err)
	}
	return nil
}

// CreateContainer creates but does not start a container. AutoRemove is always
// disabled so the orchestrator can inspect exit state and clean up explicitly.
func (d *DockerRuntime) CreateContainer(ctx context.Context, spec ContainerSpec) (Resource, error) {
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

	var pidsLimit *int64
	if spec.PidsLimit > 0 {
		value := spec.PidsLimit
		pidsLimit = &value
	}
	var nanoCPUs int64
	if spec.CPUs > 0 {
		nanoCPUs = int64(math.Round(spec.CPUs * 1_000_000_000))
	}

	response, err := d.client.ContainerCreate(
		ctx,
		&container.Config{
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
		&container.HostConfig{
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
		nil,
		nil,
		spec.Name,
	)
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
	if err := d.client.ContainerStart(ctx, id, container.StartOptions{}); err != nil {
		return NewError(FailureContainerStart, "start container "+id, err)
	}
	return nil
}

// WaitContainer waits for exit and enriches the result with OOM state.
func (d *DockerRuntime) WaitContainer(ctx context.Context, id string) (ContainerResult, error) {
	if strings.TrimSpace(id) == "" {
		return ContainerResult{}, NewError(FailureContainerWait, "validate container", errors.New("container ID is required"))
	}
	statusCh, errCh := d.client.ContainerWait(ctx, id, container.WaitConditionNotRunning)
	select {
	case <-ctx.Done():
		return ContainerResult{}, NewError(FailureContainerWait, "wait for container "+id, ctx.Err())
	case waitErr := <-errCh:
		if waitErr != nil {
			return ContainerResult{}, NewError(FailureContainerWait, "wait for container "+id, waitErr)
		}
		return ContainerResult{}, NewError(FailureContainerWait, "wait for container "+id, errors.New("wait stream ended without a status"))
	case status := <-statusCh:
		if status.Error != nil {
			return ContainerResult{}, NewError(FailureContainerWait, "wait for container "+id, errors.New(status.Error.Message))
		}
		info, err := d.InspectContainer(ctx, id)
		if err != nil {
			return ContainerResult{}, err
		}
		return ContainerResult{
			ExitCode:  int(status.StatusCode),
			OOMKilled: info.OOMKilled,
			Error:     info.Error,
		}, nil
	}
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
	if err := d.client.ContainerStop(ctx, id, container.StopOptions{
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
	if err := d.client.ContainerKill(ctx, id, "SIGKILL"); err != nil && !errdefs.IsNotFound(err) {
		return NewError(FailureContainerStop, "kill container "+id, err)
	}
	return nil
}

// InspectContainer returns current runtime state.
func (d *DockerRuntime) InspectContainer(ctx context.Context, id string) (ContainerInfo, error) {
	if strings.TrimSpace(id) == "" {
		return ContainerInfo{}, NewError(FailureContainerInspect, "validate container", errors.New("container ID is required"))
	}
	inspect, err := d.client.ContainerInspect(ctx, id)
	if err != nil {
		return ContainerInfo{}, NewError(FailureContainerInspect, "inspect container "+id, err)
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
	err := d.client.ContainerRemove(ctx, id, container.RemoveOptions{
		Force:         force,
		RemoveVolumes: false,
	})
	if err != nil && !errdefs.IsNotFound(err) {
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
