package oci_test

import (
	"context"
	"errors"
	"testing"

	"github.com/dhjohan/skewsim/internal/oci"
)

func TestFailureClassification(t *testing.T) {
	cause := errors.New("socket missing")
	err := oci.NewError(oci.FailureRuntimeUnavailable, "ping", cause)
	if !oci.IsKind(err, oci.FailureRuntimeUnavailable) {
		t.Fatalf("IsKind = false for %v", err)
	}
	if !errors.Is(err, cause) {
		t.Fatal("classified error does not preserve its cause")
	}
	kind, ok := oci.KindOf(err)
	if !ok || kind != oci.FailureRuntimeUnavailable {
		t.Fatalf("KindOf = %q, %v", kind, ok)
	}
}

func TestClassifiedErrorPreservesCancellation(t *testing.T) {
	err := oci.NewError(oci.FailureContainerWait, "wait", context.Canceled)
	if !errors.Is(err, context.Canceled) {
		t.Fatal("classified error does not preserve context cancellation")
	}
}
