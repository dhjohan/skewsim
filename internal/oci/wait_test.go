package oci

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
)

func TestWaitContainerStatusClosedChannelIsClassifiedError(t *testing.T) {
	statusCh := make(chan container.WaitResponse)
	close(statusCh)
	errCh := make(chan error)

	status, err := waitForContainerStatus(context.Background(), "container-1", statusCh, errCh)
	if err == nil {
		t.Fatal("closed wait channel was treated as a successful wait")
	}
	if !IsKind(err, FailureContainerWait) {
		t.Errorf("kind = %v, want %v", err, FailureContainerWait)
	}
	if status.StatusCode != 0 {
		t.Errorf("status = %+v, want no status", status)
	}
}

func TestWaitContainerStatusCancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	statusCh := make(chan container.WaitResponse)
	errCh := make(chan error)

	_, err := waitForContainerStatus(ctx, "container-1", statusCh, errCh)
	if err == nil {
		t.Fatal("cancelled wait returned no error")
	}
	if !IsKind(err, FailureContainerWait) {
		t.Errorf("kind = %v, want %v", err, FailureContainerWait)
	}
	if !errors.Is(err, context.Canceled) {
		t.Errorf("error = %v, want context.Canceled", err)
	}
}

func TestWaitContainerStatusReportsDaemonError(t *testing.T) {
	statusCh := make(chan container.WaitResponse)
	errCh := make(chan error, 1)
	errCh <- errors.New("daemon exploded")
	close(errCh)

	_, err := waitForContainerStatus(context.Background(), "container-1", statusCh, errCh)
	if err == nil {
		t.Fatal("daemon error was ignored")
	}
	if !IsKind(err, FailureContainerWait) {
		t.Errorf("kind = %v, want %v", err, FailureContainerWait)
	}
}

func TestWaitContainerStatusAcceptsExitStatus(t *testing.T) {
	statusCh := make(chan container.WaitResponse, 1)
	statusCh <- container.WaitResponse{StatusCode: 7}
	errCh := make(chan error)

	status, err := waitForContainerStatus(context.Background(), "container-1", statusCh, errCh)
	if err != nil {
		t.Fatalf("waitForContainerStatus: %v", err)
	}
	if status.StatusCode != 7 {
		t.Errorf("status code = %d, want 7", status.StatusCode)
	}
}

func TestContainerResultFromWaitKeepsWaitExitCode(t *testing.T) {
	// Inspection may still report the container as running, or report a stale
	// exit code. The wait response is authoritative.
	result, err := containerResultFromWait(
		container.WaitResponse{StatusCode: 7},
		"container-1",
		ContainerInfo{Running: true, ExitCode: 0},
		nil,
	)
	if err != nil {
		t.Fatalf("containerResultFromWait: %v", err)
	}
	if result.ExitCode != 7 {
		t.Errorf("exit code = %d, want 7", result.ExitCode)
	}
	if !result.OOMKnown {
		t.Error("OOMKnown = false for inspected container")
	}
}

func TestContainerResultFromWaitKeepsNonZeroExitCodeWhenInspectDisagrees(t *testing.T) {
	result, err := containerResultFromWait(
		container.WaitResponse{StatusCode: 42},
		"container-1",
		ContainerInfo{ExitCode: 0},
		nil,
	)
	if err != nil {
		t.Fatalf("containerResultFromWait: %v", err)
	}
	if result.ExitCode != 42 {
		t.Errorf("exit code = %d, want 42", result.ExitCode)
	}
}

func TestContainerResultFromWaitMissingContainerKeepsExitCode(t *testing.T) {
	result, err := containerResultFromWait(
		container.WaitResponse{StatusCode: 9},
		"container-1",
		ContainerInfo{},
		errdefs.ErrNotFound,
	)
	if err != nil {
		t.Fatalf("containerResultFromWait: %v", err)
	}
	if result.ExitCode != 9 {
		t.Errorf("exit code = %d, want 9", result.ExitCode)
	}
	if result.OOMKnown {
		t.Error("OOMKnown = true for missing container")
	}
}

func TestKillContainerRejectsInvalidID(t *testing.T) {
	runtime := &DockerRuntime{}
	for _, id := range []string{"", "   "} {
		err := runtime.KillContainer(context.Background(), id)
		if err == nil {
			t.Fatalf("KillContainer(%q) succeeded", id)
		}
		if !IsKind(err, FailureContainerKill) {
			t.Errorf("KillContainer(%q) kind = %v, want %v", id, err, FailureContainerKill)
		}
	}
}

func TestKillContainerClassifiesDaemonFailure(t *testing.T) {
	runtime := dockerRuntimeWithTransport(t, roundTripperFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusInternalServerError,
			Header:     make(http.Header),
			Body:       http.NoBody,
		}, nil
	}))

	err := runtime.KillContainer(context.Background(), "container-1")
	if err == nil {
		t.Fatal("daemon kill failure was ignored")
	}
	if !IsKind(err, FailureContainerKill) {
		t.Errorf("kind = %v, want %v", err, FailureContainerKill)
	}
}

func TestWaitContainerClassifiesDaemonStreamFailure(t *testing.T) {
	runtime := dockerRuntimeForServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/containers/container-1/wait") {
			t.Errorf("request path = %q, want container wait path", r.URL.Path)
		}
		// An empty body is not a valid wait status.
	}))

	result, err := runtime.WaitContainer(context.Background(), "container-1")
	if err == nil {
		t.Fatalf("WaitContainer succeeded with result %+v", result)
	}
	if !IsKind(err, FailureContainerWait) {
		t.Errorf("kind = %v, want %v", err, FailureContainerWait)
	}
	if result.ExitCode != 0 || result.OOMKnown {
		t.Errorf("result = %+v, want empty result", result)
	}
}

func TestWaitContainerCancelledContextIsClassified(t *testing.T) {
	runtime := dockerRuntimeForServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	result, err := runtime.WaitContainer(ctx, "container-1")
	if err == nil {
		t.Fatalf("WaitContainer succeeded with result %+v", result)
	}
	if !IsKind(err, FailureContainerWait) {
		t.Errorf("kind = %v, want %v", err, FailureContainerWait)
	}
	if !errors.Is(err, context.Canceled) {
		t.Errorf("error = %v, want context.Canceled", err)
	}
}
