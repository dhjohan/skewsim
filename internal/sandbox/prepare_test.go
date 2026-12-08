package sandbox_test

import (
	"context"
	"errors"
	"maps"
	"os"
	"reflect"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/dhjohan/skewsim/internal/oci"
	"github.com/dhjohan/skewsim/internal/run"
	"github.com/dhjohan/skewsim/internal/sandbox"
)

const (
	fakeNetworkID   = "net-runtime-1"
	fakeContainerID = "container-runtime-1"
)

// sandboxReadinessPolicy keeps every capability the sandbox mandates but omits
// RequireHostLinux so unit tests are not tied to the host OS. The strict host
// policy is covered by TestPrepareWithStrictPolicyOnLinuxHost and by the oci
// package's readiness tests.
func sandboxReadinessPolicy() oci.ReadinessPolicy {
	return oci.ReadinessPolicy{
		RequireLinux:       true,
		RequireSeccomp:     true,
		RequirePidsLimit:   true,
		RequireMemoryLimit: true,
		RequireRootless:    true,
		MinAPIVersion:      oci.MinimumAPIVersion,
	}
}

func healthyRuntimeInfo() oci.RuntimeInfo {
	return oci.RuntimeInfo{
		Name:            "fake",
		ServerVersion:   "28.5.2",
		APIVersion:      "1.51",
		OSType:          "linux",
		Architecture:    "amd64",
		CgroupVersion:   "2",
		Rootless:        true,
		Seccomp:         true,
		SecurityOptions: []string{"name=seccomp,profile=builtin", "name=rootless"},
		MemoryLimit:     true,
		PidsLimit:       true,
		CPUCfsQuota:     true,
	}
}

// fakeRuntime records every call so tests can assert preparation ordering,
// ledger contents, and cleanup behavior without a daemon.
type fakeRuntime struct {
	info oci.RuntimeInfo

	probeCalls          int
	ensureImages        []oci.ImageSpec
	ensureImageErr      error
	networks            []oci.NetworkSpec
	networkErr          error
	containers          []oci.ContainerSpec
	containerErr        error
	removedNetworks     []string
	removeNetworkErr    error
	removedContainers   []string
	removeContainerErr  error
	startedContainers   []string
	stoppedContainers   []string
	killedContainers    []string
	inspectedContainers []string
	waitedContainers    []string
	closed              bool
	order               []string
}

var _ oci.Runtime = (*fakeRuntime)(nil)

func (f *fakeRuntime) record(operation string) { f.order = append(f.order, operation) }

func (f *fakeRuntime) Probe(context.Context) (oci.RuntimeInfo, error) {
	f.probeCalls++
	f.record("probe")
	return f.info, nil
}

func (f *fakeRuntime) Name() string { return "fake" }

func (f *fakeRuntime) Close() error {
	f.closed = true
	f.record("close")
	return nil
}

func (f *fakeRuntime) EnsureImage(_ context.Context, spec oci.ImageSpec) (oci.ImageInfo, error) {
	f.ensureImages = append(f.ensureImages, spec)
	f.record("ensure-image")
	if f.ensureImageErr != nil {
		return oci.ImageInfo{}, f.ensureImageErr
	}
	return oci.ImageInfo{Reference: spec.Reference, ID: "sha256:fake-image-id"}, nil
}

func (f *fakeRuntime) CreateNetwork(_ context.Context, spec oci.NetworkSpec) (oci.Resource, error) {
	f.networks = append(f.networks, spec)
	f.record("create-network")
	if f.networkErr != nil {
		return oci.Resource{}, f.networkErr
	}
	return oci.Resource{Kind: oci.ObjectNetwork, ID: fakeNetworkID, Name: spec.Name, Labels: spec.Labels}, nil
}

func (f *fakeRuntime) RemoveNetwork(_ context.Context, id string) error {
	f.removedNetworks = append(f.removedNetworks, id)
	f.record("remove-network")
	return f.removeNetworkErr
}

func (f *fakeRuntime) CreateVolume(_ context.Context, spec oci.VolumeSpec) (oci.Resource, error) {
	f.record("create-volume")
	return oci.Resource{Kind: oci.ObjectVolume, ID: spec.Name, Name: spec.Name}, nil
}

func (f *fakeRuntime) RemoveVolume(_ context.Context, name string, force bool) error {
	f.record("remove-volume")
	return nil
}

func (f *fakeRuntime) CreateContainer(_ context.Context, spec oci.ContainerSpec) (oci.Resource, error) {
	f.containers = append(f.containers, spec)
	f.record("create-container")
	if f.containerErr != nil {
		return oci.Resource{}, f.containerErr
	}
	return oci.Resource{Kind: oci.ObjectContainer, ID: fakeContainerID, Name: spec.Name}, nil
}

func (f *fakeRuntime) StartContainer(_ context.Context, id string) error {
	f.startedContainers = append(f.startedContainers, id)
	f.record("start-container")
	return nil
}

func (f *fakeRuntime) WaitContainer(_ context.Context, id string) (oci.ContainerResult, error) {
	f.waitedContainers = append(f.waitedContainers, id)
	f.record("wait-container")
	return oci.ContainerResult{}, nil
}

func (f *fakeRuntime) ReadContainerLogs(_ context.Context, id string, _ oci.LogOptions) (oci.ContainerLogs, error) {
	f.record("read-container-logs")
	return oci.ContainerLogs{}, nil
}

func (f *fakeRuntime) StopContainer(_ context.Context, id string, _ time.Duration) error {
	f.stoppedContainers = append(f.stoppedContainers, id)
	f.record("stop-container")
	return nil
}

func (f *fakeRuntime) KillContainer(_ context.Context, id string) error {
	f.killedContainers = append(f.killedContainers, id)
	f.record("kill-container")
	return nil
}

func (f *fakeRuntime) InspectContainer(_ context.Context, id string) (oci.ContainerInfo, error) {
	f.inspectedContainers = append(f.inspectedContainers, id)
	f.record("inspect-container")
	return oci.ContainerInfo{}, nil
}

func (f *fakeRuntime) RemoveContainer(_ context.Context, id string, force bool) error {
	f.removedContainers = append(f.removedContainers, id)
	f.record("remove-container")
	return f.removeContainerErr
}

func newTestRun(t *testing.T) *run.Run {
	t.Helper()

	stateRoot := t.TempDir()
	workRoot := t.TempDir()
	t.Cleanup(func() {
		removeAllWithRetry(t, stateRoot)
		removeAllWithRetry(t, workRoot)
	})

	store, err := run.NewStore(run.StoreOptions{StateDir: stateRoot, WorkDir: workRoot})
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	activeRun, err := store.Create(t.Context())
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() {
		if err := activeRun.Cleanup(); err != nil {
			t.Errorf("cleanup run: %v", err)
		}
		if err := store.Shutdown(); err != nil {
			t.Errorf("shutdown store: %v", err)
		}
	})
	return activeRun
}

func removeAllWithRetry(t *testing.T, path string) {
	t.Helper()
	if path == "" {
		return
	}
	var err error
	for range 10 {
		err = os.RemoveAll(path)
		if err == nil {
			return
		}
	}
	t.Errorf("remove %s: %v", path, err)
}

// prepareOptions builds the complete trusted input for Prepare together with
// the fake runtime that records the calls.
func prepareOptions(t *testing.T) (sandbox.PrepareOptions, *fakeRuntime) {
	t.Helper()

	policy := sandboxReadinessPolicy()
	options := sandbox.PrepareOptions{
		Runtime:     &fakeRuntime{info: healthyRuntimeInfo()},
		Run:         newTestRun(t),
		Spec:        validSpec(t),
		ToolVersion: "phase2-step3",
		Readiness:   &policy,
	}
	return options, options.Runtime.(*fakeRuntime)
}

func outstandingByKey(t *testing.T, activeRun *run.Run) map[string]run.Resource {
	t.Helper()
	outstanding, err := activeRun.OutstandingResources(t.Context())
	if err != nil {
		t.Fatalf("OutstandingResources: %v", err)
	}
	byKey := make(map[string]run.Resource, len(outstanding))
	for _, resource := range outstanding {
		byKey[resource.Key] = resource
	}
	return byKey
}

func TestPrepareCreatesResourcesInTrustedOrder(t *testing.T) {
	options, fake := prepareOptions(t)

	prepared, err := sandbox.Prepare(t.Context(), options)
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}

	wantOrder := []string{"probe", "ensure-image", "create-network", "create-container"}
	if !slices.Equal(fake.order, wantOrder) {
		t.Errorf("call order = %v, want %v", fake.order, wantOrder)
	}
	if fake.probeCalls != 1 {
		t.Errorf("probe calls = %d, want 1", fake.probeCalls)
	}
	if len(fake.startedContainers) != 0 || len(fake.stoppedContainers) != 0 ||
		len(fake.killedContainers) != 0 || len(fake.waitedContainers) != 0 ||
		len(fake.inspectedContainers) != 0 {
		t.Errorf("Prepare drove the container lifecycle: %+v", fake)
	}

	if prepared.Network.ID != fakeNetworkID || prepared.Network.Name != "skewsim-run_0123456789abcdef-net" {
		t.Errorf("network resource = %+v", prepared.Network)
	}
	if prepared.Container.ID != fakeContainerID || prepared.Container.Name != prepared.ContainerSpec.Name {
		t.Errorf("container resource = %+v", prepared.Container)
	}

	if len(fake.ensureImages) != 1 || fake.ensureImages[0] != options.Spec.Image {
		t.Errorf("EnsureImage calls = %+v, want [%+v]", fake.ensureImages, options.Spec.Image)
	}

	if len(fake.networks) != 1 {
		t.Fatalf("CreateNetwork calls = %d, want 1", len(fake.networks))
	}
	network := fake.networks[0]
	if network.Name != prepared.Network.Name {
		t.Errorf("network name = %q, want %q", network.Name, prepared.Network.Name)
	}
	if network.Driver != "bridge" {
		t.Errorf("network driver = %q, want bridge", network.Driver)
	}
	if !network.Internal {
		t.Error("network is not internal")
	}
	if network.EnableIPv6 {
		t.Error("network has IPv6 enabled")
	}
	if wantLabels := options.Run.ResourceLabels(options.Spec.Component, options.ToolVersion); !maps.Equal(network.Labels, wantLabels) {
		t.Errorf("network labels = %v, want %v", network.Labels, wantLabels)
	}

	if len(fake.containers) != 1 {
		t.Fatalf("CreateContainer calls = %d, want 1", len(fake.containers))
	}
	container := fake.containers[0]
	if wantLabels := options.Run.ResourceLabels(options.Spec.Component, options.ToolVersion); !maps.Equal(container.Labels, wantLabels) {
		t.Errorf("container labels = %v, want %v", container.Labels, wantLabels)
	}
	if !reflect.DeepEqual(container, prepared.ContainerSpec) {
		t.Errorf("CreateContainer spec = %+v, want %+v", container, prepared.ContainerSpec)
	}

	byKey := outstandingByKey(t, options.Run)
	if len(byKey) != 2 {
		t.Fatalf("outstanding resources = %d, want 2", len(byKey))
	}
	if resource := byKey["network"]; resource.Kind != run.ResourceNetwork ||
		resource.State != run.ResourceCreated ||
		resource.RuntimeID != fakeNetworkID {
		t.Errorf("network ledger entry = %+v", resource)
	}
	if resource := byKey["container"]; resource.Kind != run.ResourceContainer ||
		resource.State != run.ResourceCreated ||
		resource.RuntimeID != fakeContainerID {
		t.Errorf("container ledger entry = %+v", resource)
	}
}

func TestPrepareWithStrictPolicyOnLinuxHost(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("strict readiness policy requires a Linux host")
	}

	options, fake := prepareOptions(t)
	options.Readiness = sandbox.UntrustedExecutionReadinessPolicy()

	prepared, err := sandbox.Prepare(t.Context(), options)
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	if prepared.Network.ID == "" || prepared.Container.ID == "" {
		t.Errorf("prepared resources = %+v", prepared)
	}
	if fake.probeCalls != 1 {
		t.Errorf("probe calls = %d, want 1", fake.probeCalls)
	}
}

func TestUntrustedExecutionReadinessPolicy(t *testing.T) {
	policy := sandbox.UntrustedExecutionReadinessPolicy()
	if policy == nil {
		t.Fatal("UntrustedExecutionReadinessPolicy returned nil")
	}
	if !policy.RequireLinux || !policy.RequireHostLinux || !policy.RequireRootless ||
		!policy.RequireSeccomp || !policy.RequirePidsLimit || !policy.RequireMemoryLimit {
		t.Fatalf("policy = %+v, want every capability required", *policy)
	}
	if policy.MinAPIVersion != oci.MinimumAPIVersion {
		t.Errorf("minimum API version = %q, want %q", policy.MinAPIVersion, oci.MinimumAPIVersion)
	}
}

func TestPrepareRejectsIncompleteReadinessPolicyBeforeProbe(t *testing.T) {
	incomplete := map[string]oci.ReadinessPolicy{
		"zero policy":     {},
		"without linux":   {RequireSeccomp: true, RequirePidsLimit: true, RequireMemoryLimit: true},
		"without seccomp": {RequireLinux: true, RequirePidsLimit: true, RequireMemoryLimit: true},
		"without pids":    {RequireLinux: true, RequireSeccomp: true, RequireMemoryLimit: true},
		"without memory":  {RequireLinux: true, RequireSeccomp: true, RequirePidsLimit: true},
		"advisory only":   {RequireRootless: true, MinAPIVersion: oci.MinimumAPIVersion},
	}

	for name, policy := range incomplete {
		t.Run(name, func(t *testing.T) {
			options, fake := prepareOptions(t)
			options.Readiness = &policy

			_, err := sandbox.Prepare(t.Context(), options)
			requireSandboxPolicyViolation(t, name, err)
			if fake.probeCalls != 0 {
				t.Errorf("probe calls = %d, want 0", fake.probeCalls)
			}
			if len(fake.ensureImages) != 0 || len(fake.networks) != 0 || len(fake.containers) != 0 {
				t.Errorf("unready policy created resources: %v", fake.order)
			}
			if len(outstandingByKey(t, options.Run)) != 0 {
				t.Error("unready policy planned ledger resources")
			}
		})
	}
}

func TestPrepareRejectsMissingOptions(t *testing.T) {
	t.Run("nil runtime", func(t *testing.T) {
		options, _ := prepareOptions(t)
		options.Runtime = nil
		_, err := sandbox.Prepare(t.Context(), options)
		requireSandboxPolicyViolation(t, "nil runtime", err)
	})
	t.Run("nil run", func(t *testing.T) {
		options, fake := prepareOptions(t)
		options.Run = nil
		_, err := sandbox.Prepare(t.Context(), options)
		requireSandboxPolicyViolation(t, "nil run", err)
		if fake.probeCalls != 0 {
			t.Errorf("probe calls = %d, want 0", fake.probeCalls)
		}
	})
	t.Run("nil readiness", func(t *testing.T) {
		options, fake := prepareOptions(t)
		options.Readiness = nil
		_, err := sandbox.Prepare(t.Context(), options)
		requireSandboxPolicyViolation(t, "nil readiness", err)
		if fake.probeCalls != 0 {
			t.Errorf("probe calls = %d, want 0", fake.probeCalls)
		}
	})
	t.Run("empty tool version", func(t *testing.T) {
		options, fake := prepareOptions(t)
		options.ToolVersion = ""
		_, err := sandbox.Prepare(t.Context(), options)
		requireSandboxPolicyViolation(t, "empty tool version", err)
		if fake.probeCalls != 0 {
			t.Errorf("probe calls = %d, want 0", fake.probeCalls)
		}
	})
}

func TestPrepareCompilesSpecBeforeTouchingRuntime(t *testing.T) {
	options, fake := prepareOptions(t)
	options.Spec.User = "root:root"

	_, err := sandbox.Prepare(t.Context(), options)
	requireSandboxPolicyViolation(t, "invalid spec", err)
	if fake.probeCalls != 0 {
		t.Errorf("probe calls = %d, want 0", fake.probeCalls)
	}
	if len(fake.ensureImages) != 0 {
		t.Errorf("EnsureImage called for an invalid spec: %+v", fake.ensureImages)
	}
	if len(outstandingByKey(t, options.Run)) != 0 {
		t.Error("invalid spec planned ledger resources")
	}
}

func TestPrepareStopsWhenRuntimeIsNotReady(t *testing.T) {
	options, fake := prepareOptions(t)
	fake.info = oci.RuntimeInfo{
		Name:        "fake",
		APIVersion:  "1.51",
		OSType:      "windows",
		Rootless:    false,
		MemoryLimit: true,
		PidsLimit:   true,
	}

	_, err := sandbox.Prepare(t.Context(), options)
	if err == nil {
		t.Fatal("Prepare succeeded with an unready runtime")
	}
	if !oci.IsKind(err, oci.FailureRuntimeUnsupported) {
		t.Errorf("Prepare error = %v, want %s", err, oci.FailureRuntimeUnsupported)
	}
	if len(fake.ensureImages) != 0 || len(fake.networks) != 0 || len(fake.containers) != 0 {
		t.Errorf("unready runtime created resources: %v", fake.order)
	}
	if len(outstandingByKey(t, options.Run)) != 0 {
		t.Error("unready runtime planned ledger resources")
	}
}

func TestPrepareStopsWhenImageIsUnavailable(t *testing.T) {
	options, fake := prepareOptions(t)
	fake.ensureImageErr = oci.NewError(oci.FailureImagePull, "pull image", errors.New("image not found"))

	_, err := sandbox.Prepare(t.Context(), options)
	if !oci.IsKind(err, oci.FailureImagePull) {
		t.Fatalf("Prepare error = %v, want %s", err, oci.FailureImagePull)
	}
	if len(fake.networks) != 0 || len(fake.containers) != 0 {
		t.Errorf("image failure created resources: %v", fake.order)
	}
	if len(outstandingByKey(t, options.Run)) != 0 {
		t.Error("image failure planned ledger resources")
	}
}

func TestPrepareLeavesNetworkWhenContainerCreateFails(t *testing.T) {
	options, fake := prepareOptions(t)
	createErr := oci.NewError(oci.FailureContainerCreate, "create container", errors.New("daemon refused"))
	fake.containerErr = createErr

	_, err := sandbox.Prepare(t.Context(), options)
	if !oci.IsKind(err, oci.FailureContainerCreate) {
		t.Fatalf("Prepare error = %v, want %s", err, oci.FailureContainerCreate)
	}
	if !errors.Is(err, createErr) {
		t.Errorf("Prepare masked the create failure: %v", err)
	}

	if len(fake.removedNetworks) != 0 || len(fake.removedContainers) != 0 {
		t.Errorf("Prepare removed resources after a create failure: %v", fake.order)
	}

	byKey := outstandingByKey(t, options.Run)
	if len(byKey) != 2 {
		t.Fatalf("outstanding resources = %d, want 2", len(byKey))
	}
	if resource := byKey["network"]; resource.State != run.ResourceCreated ||
		resource.RuntimeID != fakeNetworkID {
		t.Errorf("network ledger entry = %+v, want created with runtime ID", resource)
	}
	if resource := byKey["container"]; resource.State != run.ResourcePlanned || resource.RuntimeID != "" {
		t.Errorf("container ledger entry = %+v, want planned without runtime ID", resource)
	}
}

func TestPrepareLeavesNetworkWhenContainerPlanIsRejected(t *testing.T) {
	options, fake := prepareOptions(t)

	// Pre-record a conflicting container under the same name so the ledger
	// refuses the planned resource.
	if err := options.Run.AddResource(t.Context(), run.Resource{
		Kind:      run.ResourceContainer,
		Key:       "container",
		Name:      "skewsim-run_0123456789abcdef-build.base",
		Component: options.Spec.Component,
	}); err != nil {
		t.Fatalf("AddResource: %v", err)
	}

	_, err := sandbox.Prepare(t.Context(), options)
	if err == nil {
		t.Fatal("Prepare succeeded despite an unusable ledger")
	}
	if len(fake.removedNetworks) != 0 {
		t.Errorf("Prepare removed the network after a ledger failure: %v", fake.removedNetworks)
	}
	if len(fake.containers) != 0 {
		t.Errorf("CreateContainer called although the ledger rejected the plan: %+v", fake.containers)
	}

	byKey := outstandingByKey(t, options.Run)
	if resource := byKey["network"]; resource.State != run.ResourceCreated {
		t.Errorf("network ledger entry = %+v, want created", resource)
	}
}

func TestRuntimeCleanupRemovesCreatedResources(t *testing.T) {
	options, fake := prepareOptions(t)

	prepared, err := sandbox.Prepare(t.Context(), options)
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}

	cleanup := sandbox.RuntimeCleanup(fake)
	if err := cleanup(t.Context(), run.Resource{
		Kind:      run.ResourceNetwork,
		Key:       "network",
		RuntimeID: prepared.Network.ID,
		Name:      prepared.Network.Name,
	}); err != nil {
		t.Fatalf("cleanup network: %v", err)
	}
	if err := cleanup(t.Context(), run.Resource{
		Kind:      run.ResourceContainer,
		Key:       "container",
		RuntimeID: prepared.Container.ID,
		Name:      prepared.Container.Name,
	}); err != nil {
		t.Fatalf("cleanup container: %v", err)
	}

	if !slices.Equal(fake.removedNetworks, []string{fakeNetworkID}) {
		t.Errorf("removed networks = %v, want [%s]", fake.removedNetworks, fakeNetworkID)
	}
	if !slices.Equal(fake.removedContainers, []string{fakeContainerID}) {
		t.Errorf("removed containers = %v, want [%s]", fake.removedContainers, fakeContainerID)
	}
}

func TestRuntimeCleanupFallsBackToNames(t *testing.T) {
	_, fake := prepareOptions(t)
	cleanup := sandbox.RuntimeCleanup(fake)

	if err := cleanup(t.Context(), run.Resource{
		Kind: run.ResourceNetwork,
		Key:  "network",
		Name: "skewsim-run-planned-net",
	}); err != nil {
		t.Fatalf("cleanup planned network: %v", err)
	}
	if err := cleanup(t.Context(), run.Resource{
		Kind: run.ResourceContainer,
		Key:  "container",
		Name: "skewsim-run-planned-build",
	}); err != nil {
		t.Fatalf("cleanup planned container: %v", err)
	}

	if !slices.Equal(fake.removedNetworks, []string{"skewsim-run-planned-net"}) {
		t.Errorf("removed networks = %v", fake.removedNetworks)
	}
	if !slices.Equal(fake.removedContainers, []string{"skewsim-run-planned-build"}) {
		t.Errorf("removed containers = %v", fake.removedContainers)
	}
}

func TestRuntimeCleanupRejectsUnusableResources(t *testing.T) {
	_, fake := prepareOptions(t)
	cleanup := sandbox.RuntimeCleanup(fake)

	if err := cleanup(t.Context(), run.Resource{Kind: run.ResourceNetwork, Key: "network"}); err == nil {
		t.Error("cleanup accepted a network without identity")
	}
	if err := cleanup(t.Context(), run.Resource{Kind: run.ResourceContainer, Key: "container"}); err == nil {
		t.Error("cleanup accepted a container without identity")
	}

	volumeErr := cleanup(t.Context(), run.Resource{
		Kind: run.ResourceVolume,
		Key:  "volume",
		Name: "skewsim-volume",
	})
	if volumeErr == nil {
		t.Fatal("cleanup accepted a volume this layer never creates")
	}
	if !oci.IsKind(volumeErr, oci.FailureVolumeRemove) {
		t.Errorf("volume cleanup error = %v, want %s", volumeErr, oci.FailureVolumeRemove)
	}

	if err := cleanup(t.Context(), run.Resource{Kind: run.ResourceImage, Key: "image", Name: "alpine:3.20"}); err != nil {
		t.Errorf("image cleanup error = %v, want nil", err)
	}

	if err := cleanup(t.Context(), run.Resource{Kind: run.ResourceKind("mystery"), Key: "mystery"}); err == nil {
		t.Error("cleanup accepted an unsupported resource kind")
	}
	if len(fake.removedNetworks) != 0 || len(fake.removedContainers) != 0 {
		t.Errorf("cleanup removed resources for rejected kinds: %v", fake.order)
	}
}

func TestRuntimeCleanupPreservesClassification(t *testing.T) {
	_, fake := prepareOptions(t)
	fake.removeNetworkErr = oci.NewError(oci.FailureNetworkRemove, "remove network", errors.New("network in use"))

	err := sandbox.RuntimeCleanup(fake)(t.Context(), run.Resource{
		Kind:      run.ResourceNetwork,
		Key:       "network",
		RuntimeID: fakeNetworkID,
	})
	if !oci.IsKind(err, oci.FailureNetworkRemove) {
		t.Errorf("cleanup error = %v, want %s", err, oci.FailureNetworkRemove)
	}

	fake.removeContainerErr = oci.NewError(oci.FailureContainerRemove, "remove container", errors.New("container running"))
	err = sandbox.RuntimeCleanup(fake)(t.Context(), run.Resource{
		Kind:      run.ResourceContainer,
		Key:       "container",
		RuntimeID: fakeContainerID,
	})
	if !oci.IsKind(err, oci.FailureContainerRemove) {
		t.Errorf("cleanup error = %v, want %s", err, oci.FailureContainerRemove)
	}
}

func TestRuntimeCleanupRequiresRuntime(t *testing.T) {
	err := sandbox.RuntimeCleanup(nil)(t.Context(), run.Resource{
		Kind:      run.ResourceNetwork,
		Key:       "network",
		RuntimeID: fakeNetworkID,
	})
	if !oci.IsKind(err, oci.FailureSandboxPolicy) {
		t.Errorf("cleanup error = %v, want %s", err, oci.FailureSandboxPolicy)
	}
}

func TestRuntimeCleanupReconcilesPreparedRun(t *testing.T) {
	options, fake := prepareOptions(t)

	if _, err := sandbox.Prepare(t.Context(), options); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	options.Run.SetResourceCleanup(sandbox.RuntimeCleanup(fake))

	outstanding, err := options.Run.OutstandingResources(t.Context())
	if err != nil {
		t.Fatalf("OutstandingResources: %v", err)
	}
	cleanup := sandbox.RuntimeCleanup(fake)
	for _, resource := range outstanding {
		if err := cleanup(t.Context(), resource); err != nil {
			t.Errorf("cleanup %s %s: %v", resource.Kind, resource.Key, err)
		}
		if err := options.Run.MarkResourceRemoved(t.Context(), resource.Kind, resource.Key); err != nil {
			t.Errorf("mark %s removed: %v", resource.Kind, err)
		}
	}

	outstanding, err = options.Run.OutstandingResources(t.Context())
	if err != nil {
		t.Fatalf("OutstandingResources: %v", err)
	}
	if len(outstanding) != 0 {
		t.Errorf("outstanding resources = %+v, want none", outstanding)
	}
	if !slices.Equal(fake.removedNetworks, []string{fakeNetworkID}) ||
		!slices.Equal(fake.removedContainers, []string{fakeContainerID}) {
		t.Errorf("removed networks %v containers %v", fake.removedNetworks, fake.removedContainers)
	}
}
