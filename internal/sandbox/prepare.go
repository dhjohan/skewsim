package sandbox

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/dhjohan/skewsim/internal/oci"
	"github.com/dhjohan/skewsim/internal/run"
)

// Ledger keys are orchestrator-selected and stable across retries. They are
// deliberately independent of runtime IDs, which do not exist until creation
// succeeds.
const (
	networkResourceKey   = "network"
	containerResourceKey = "container"
	// containerNetworkDriver is the only accepted network driver.
	containerNetworkDriver = "bridge"
)

// PrepareOptions is the complete trusted input for sandbox preparation. The
// caller supplies the runtime, the durable run record, and the readiness
// policy; everything else is fixed policy.
type PrepareOptions struct {
	Runtime     oci.Runtime
	Run         *run.Run
	Spec        SandboxSpec
	ToolVersion string
	Readiness   *oci.ReadinessPolicy
}

// PreparedSandbox is the created, not-yet-started sandbox infrastructure. The
// container is deliberately not started, waited on, or stopped by this layer.
type PreparedSandbox struct {
	Network       oci.Resource
	Container     oci.Resource
	ContainerSpec oci.ContainerSpec
}

// UntrustedExecutionReadinessPolicy returns the production readiness policy for
// executing untrusted repository code. Callers receive an explicit pointer so
// the choice of policy is auditable and never silently defaulted.
func UntrustedExecutionReadinessPolicy() *oci.ReadinessPolicy {
	policy := oci.StrictReadinessPolicy()
	return &policy
}

// Prepare compiles the spec, verifies runtime readiness, ensures the image, and
// creates the run-scoped network and container. Every creation is recorded in
// the durable run ledger before the runtime call so a crash leaves a named
// resource that cleanup can reconcile instead of an unowned object.
func Prepare(ctx context.Context, options PrepareOptions) (PreparedSandbox, error) {
	if options.Runtime == nil {
		return PreparedSandbox{}, sandboxPolicyError("prepare", errors.New("runtime is required"))
	}
	if options.Run == nil {
		return PreparedSandbox{}, sandboxPolicyError("prepare", errors.New("run is required"))
	}
	if options.Readiness == nil {
		return PreparedSandbox{}, sandboxPolicyError("prepare", errors.New("readiness policy is required"))
	}
	if strings.TrimSpace(options.ToolVersion) == "" {
		return PreparedSandbox{}, sandboxPolicyError("prepare", errors.New("tool version is required"))
	}
	if err := validateReadinessPolicy(*options.Readiness); err != nil {
		return PreparedSandbox{}, sandboxPolicyError("validate readiness policy", err)
	}

	compiled, err := options.Spec.Compile()
	if err != nil {
		return PreparedSandbox{}, err
	}

	// Readiness and image availability are verified before any resource exists,
	// so an unusable runtime never leaves a partially prepared run behind.
	if _, err := oci.CheckReadiness(ctx, options.Runtime, *options.Readiness); err != nil {
		return PreparedSandbox{}, err
	}
	if _, err := options.Runtime.EnsureImage(ctx, options.Spec.Image); err != nil {
		return PreparedSandbox{}, err
	}

	network, err := createNetwork(ctx, options, compiled)
	if err != nil {
		return PreparedSandbox{}, err
	}
	container, containerSpec, err := createContainer(ctx, options, compiled)
	if err != nil {
		// The network stays in the ledger: reconciliation owns cleanup, and
		// masking a create failure with a removal error would lose the cause.
		return PreparedSandbox{}, err
	}

	return PreparedSandbox{
		Network:       network,
		Container:     container,
		ContainerSpec: containerSpec,
	}, nil
}

// validateReadinessPolicy enforces the non-negotiable capabilities of the
// sandbox. RequireRootless is caller-supplied and is never defaulted here.
func validateReadinessPolicy(policy oci.ReadinessPolicy) error {
	var missing []string
	if !policy.RequireLinux {
		missing = append(missing, "RequireLinux")
	}
	if !policy.RequireSeccomp {
		missing = append(missing, "RequireSeccomp")
	}
	if !policy.RequirePidsLimit {
		missing = append(missing, "RequirePidsLimit")
	}
	if !policy.RequireMemoryLimit {
		missing = append(missing, "RequireMemoryLimit")
	}
	if len(missing) > 0 {
		return fmt.Errorf("readiness policy must require %s", strings.Join(missing, ", "))
	}
	return nil
}

// createNetwork records the planned network, creates it, and records the
// runtime identity. A ledger failure before creation leaves nothing behind.
func createNetwork(ctx context.Context, options PrepareOptions, compiled CompiledSandbox) (oci.Resource, error) {
	planned := run.Resource{
		Kind:      run.ResourceNetwork,
		Key:       networkResourceKey,
		Name:      compiled.NetworkName,
		Component: options.Spec.Component,
	}
	if err := options.Run.AddResource(ctx, planned); err != nil {
		return oci.Resource{}, fmt.Errorf("record network %s in run ledger: %w", compiled.NetworkName, err)
	}

	network, err := options.Runtime.CreateNetwork(ctx, oci.NetworkSpec{
		Name:       compiled.NetworkName,
		Driver:     containerNetworkDriver,
		Internal:   true,
		EnableIPv6: false,
		Labels:     options.Run.ResourceLabels(options.Spec.Component, options.ToolVersion),
	})
	if err != nil {
		return oci.Resource{}, err
	}
	if err := options.Run.MarkResourceCreated(ctx, run.ResourceNetwork, networkResourceKey, network.ID); err != nil {
		return oci.Resource{}, fmt.Errorf("record network %s creation in run ledger: %w", compiled.NetworkName, err)
	}
	return network, nil
}

// createContainer records the planned container, creates it, and records the
// runtime identity. A create failure leaves the planned entry in the ledger so
// cleanup can look for the named container.
func createContainer(ctx context.Context, options PrepareOptions, compiled CompiledSandbox) (oci.Resource, oci.ContainerSpec, error) {
	planned := run.Resource{
		Kind:      run.ResourceContainer,
		Key:       containerResourceKey,
		Name:      compiled.ContainerSpec.Name,
		Component: options.Spec.Component,
	}
	if err := options.Run.AddResource(ctx, planned); err != nil {
		return oci.Resource{}, oci.ContainerSpec{}, fmt.Errorf("record container %s in run ledger: %w", compiled.ContainerSpec.Name, err)
	}

	// Run labels make the container reconcilable as an owned resource even if
	// the ledger read and daemon state disagree after a crash.
	containerSpec := compiled.ContainerSpec
	containerSpec.Labels = options.Run.ResourceLabels(options.Spec.Component, options.ToolVersion)
	container, err := options.Runtime.CreateContainer(ctx, containerSpec)
	if err != nil {
		return oci.Resource{}, oci.ContainerSpec{}, err
	}
	if err := options.Run.MarkResourceCreated(ctx, run.ResourceContainer, containerResourceKey, container.ID); err != nil {
		return oci.Resource{}, containerSpec, fmt.Errorf("record container %s creation in run ledger: %w", compiled.ContainerSpec.Name, err)
	}
	return container, containerSpec, nil
}

// RuntimeCleanup returns the run.ResourceCleanupFunc that removes the resources
// this layer creates. It is registered on the run so Close reconciles the
// ledger even after a crash.
func RuntimeCleanup(runtime oci.Runtime) run.ResourceCleanupFunc {
	return func(ctx context.Context, resource run.Resource) error {
		if runtime == nil {
			return sandboxPolicyError("cleanup", errors.New("runtime is required"))
		}
		switch resource.Kind {
		case run.ResourceNetwork:
			id := cleanupIdentifier(resource)
			if id == "" {
				return fmt.Errorf("network resource %s has no runtime ID or name", resource.Key)
			}
			if err := runtime.RemoveNetwork(ctx, id); err != nil {
				return fmt.Errorf("remove network %s: %w", id, err)
			}
			return nil
		case run.ResourceContainer:
			id := cleanupIdentifier(resource)
			if id == "" {
				return fmt.Errorf("container resource %s has no runtime ID or name", resource.Key)
			}
			if err := runtime.RemoveContainer(ctx, id, true); err != nil {
				return fmt.Errorf("remove container %s: %w", id, err)
			}
			return nil
		case run.ResourceImage:
			// Images are shared daemon resources rather than run-owned objects:
			// removing one could break a concurrent run using the same
			// reference, and the ledger records the intent only.
			return nil
		case run.ResourceVolume:
			return oci.NewError(
				oci.FailureVolumeRemove,
				"cleanup volume",
				fmt.Errorf("sandbox preparation does not create volumes"),
			)
		default:
			return fmt.Errorf("unsupported resource kind %q", resource.Kind)
		}
	}
}

// cleanupIdentifier prefers the runtime ID and falls back to the stable name,
// which is what a planned-but-unmarked resource can be reconciled by.
func cleanupIdentifier(resource run.Resource) string {
	if id := strings.TrimSpace(resource.RuntimeID); id != "" {
		return id
	}
	return strings.TrimSpace(resource.Name)
}

// sandboxPolicyError classifies a policy decision. It is the single place the
// sandbox layer decides that a caller supplied an untenable request.
func sandboxPolicyError(operation string, err error) error {
	return oci.NewError(oci.FailureSandboxPolicy, operation, err)
}
