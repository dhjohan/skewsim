// Package oci defines skewsim's container-runtime boundary and a Docker
// implementation. Repository build commands are not executed by this package
// yet; it provides the lifecycle and readiness primitives used by later phases.
package oci

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/moby/moby/client"
)

// FailureKind is a stable classification for reports and CI. Values align with
// the external finding vocabulary rather than exposing raw Docker errors.
type FailureKind string

const (
	FailureRuntimeUnavailable    FailureKind = "OCI_RUNTIME_UNAVAILABLE"
	FailureRuntimeUnsupported    FailureKind = "OCI_RUNTIME_UNSUPPORTED"
	FailureImageInspect          FailureKind = "IMAGE_INSPECT_FAILED"
	FailureImagePull             FailureKind = "IMAGE_PULL_FAILED"
	FailureImageDigestMismatch   FailureKind = "IMAGE_DIGEST_MISMATCH"
	FailureImagePlatformMismatch FailureKind = "IMAGE_PLATFORM_MISMATCH"
	FailureContainerCreate       FailureKind = "CONTAINER_CREATE_FAILED"
	FailureContainerStart        FailureKind = "CONTAINER_START_FAILED"
	FailureContainerWait         FailureKind = "CONTAINER_WAIT_FAILED"
	FailureContainerInspect      FailureKind = "CONTAINER_INSPECT_FAILED"
	FailureContainerStop         FailureKind = "CONTAINER_STOP_FAILED"
	FailureContainerKill         FailureKind = "CONTAINER_KILL_FAILED"
	FailureContainerRemove       FailureKind = "CONTAINER_REMOVE_FAILED"
	FailureContainerLogs         FailureKind = "CONTAINER_LOGS_FAILED"
	FailureSandboxPolicy         FailureKind = "SANDBOX_POLICY_VIOLATION"
	FailureNetworkCreate         FailureKind = "NETWORK_CREATION_FAILED"
	FailureNetworkRemove         FailureKind = "NETWORK_REMOVE_FAILED"
	FailureVolumeCreate          FailureKind = "VOLUME_CREATION_FAILED"
	FailureVolumeRemove          FailureKind = "VOLUME_REMOVE_FAILED"
)

// Error preserves the classification, operation, and original cause.
type Error struct {
	Kind      FailureKind
	Operation string
	Err       error
}

func (e *Error) Error() string {
	if e == nil {
		return "<nil>"
	}
	switch {
	case e.Operation == "" && e.Err == nil:
		return string(e.Kind)
	case e.Operation == "":
		return fmt.Sprintf("%s: %v", e.Kind, e.Err)
	case e.Err == nil:
		return fmt.Sprintf("%s: %s", e.Kind, e.Operation)
	default:
		return fmt.Sprintf("%s: %s: %v", e.Kind, e.Operation, e.Err)
	}
}

func (e *Error) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// NewError classifies an operation failure while preserving errors.Is/As.
// Daemon-connectivity failures are normalized to FailureRuntimeUnavailable
// regardless of the operation that encountered them.
func NewError(kind FailureKind, operation string, err error) error {
	if err == nil {
		err = errors.New("operation failed")
	}
	if isRuntimeUnavailableError(err) {
		kind = FailureRuntimeUnavailable
	}
	return &Error{Kind: kind, Operation: operation, Err: err}
}

// KindOf returns the stable failure classification, if one exists.
func KindOf(err error) (FailureKind, bool) {
	var target *Error
	if errors.As(err, &target) {
		return target.Kind, true
	}
	return "", false
}

// IsKind reports whether err has the requested classification.
func IsKind(err error, kind FailureKind) bool {
	actual, ok := KindOf(err)
	return ok && actual == kind
}

func isRuntimeUnavailableError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if client.IsErrConnectionFailed(err) {
		return true
	}

	message := strings.ToLower(err.Error())
	for _, substring := range []string{
		"cannot connect to the docker daemon",
		"dial unix",
		"connection refused",
		"connection reset",
	} {
		if strings.Contains(message, substring) {
			return true
		}
	}
	return false
}
