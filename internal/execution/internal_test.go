package execution

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/dhjohan/skewsim/internal/oci"
	"github.com/dhjohan/skewsim/internal/run"
)

// executionForTest builds the minimal supervised state decide() reads.
func executionForTest(parent, exec context.Context) *execution {
	return &execution{parent: parent, exec: exec, watch: newHeartbeatWatch()}
}

// newInternalTestRun creates one durable run for record-building tests.
func newInternalTestRun(t *testing.T) *run.Run {
	t.Helper()
	store, err := run.NewStore(run.StoreOptions{StateDir: t.TempDir(), WorkDir: t.TempDir()})
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	activeRun, err := store.Create(context.Background())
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

func TestDecideOutcomePrecedence(t *testing.T) {
	liveParent, cancelLive := context.WithCancel(context.Background())
	defer cancelLive()
	deadParent, cancelDead := context.WithCancel(context.Background())
	cancelDead()

	liveExec, cancelLiveExec := context.WithTimeout(context.Background(), time.Minute)
	defer cancelLiveExec()
	deadExec, cancelDeadExec := context.WithTimeout(context.Background(), time.Millisecond)
	time.Sleep(5 * time.Millisecond) // let the deadline fire before it is observed
	cancelDeadExec()

	waitErr := oci.NewError(oci.FailureContainerWait, "wait for container", errors.New("daemon refused"))
	heartbeatLoss := fmt.Errorf("%s: %w", run.ErrHeartbeatLost.Error(), errors.New("read run lease: file is gone"))

	cases := []struct {
		name string
		x    *execution
		want Outcome
	}{
		{
			name: "heartbeat loss outranks a valid zero exit",
			x: func() *execution {
				x := executionForTest(liveParent, liveExec)
				x.watch.observe(heartbeatLoss)
				x.hasResult = true
				return x
			}(),
			want: OutcomeHeartbeatLost,
		},
		{
			name: "heartbeat loss outranks a cancelled parent",
			x: func() *execution {
				x := executionForTest(deadParent, liveExec)
				x.watch.observe(heartbeatLoss)
				x.recordFailure(failure{operation: "wait for container", err: waitErr})
				return x
			}(),
			want: OutcomeHeartbeatLost,
		},
		{
			name: "cancelled parent outranks an expired budget",
			x: func() *execution {
				x := executionForTest(deadParent, deadExec)
				x.recordFailure(failure{kind: oci.FailureContainerWait, operation: "wait for container", err: waitErr})
				return x
			}(),
			want: OutcomeCancelled,
		},
		{
			name: "expired budget is a timeout",
			x: func() *execution {
				x := executionForTest(liveParent, deadExec)
				x.recordFailure(failure{kind: oci.FailureContainerWait, operation: "wait for container", err: waitErr})
				return x
			}(),
			want: OutcomeTimedOut,
		},
		{
			name: "an expired cause is a timeout even without context state",
			x: func() *execution {
				x := executionForTest(liveParent, liveExec)
				x.recordFailure(failure{
					kind:      oci.FailureContainerWait,
					operation: "wait for container",
					err:       oci.NewError(oci.FailureContainerWait, "wait for container", context.DeadlineExceeded),
				})
				return x
			}(),
			want: OutcomeTimedOut,
		},
		{
			name: "a known nonzero exit outranks an evidence failure",
			x: func() *execution {
				x := executionForTest(liveParent, liveExec)
				x.hasResult = true
				x.wait = oci.ContainerResult{ExitCode: 42, OOMKnown: true}
				x.recordFailure(failure{
					kind:      oci.FailureContainerLogs,
					operation: "read container logs",
					err:       oci.NewError(oci.FailureContainerLogs, "read container logs", errors.New("stream closed")),
				})
				return x
			}(),
			want: OutcomeNonZeroExit,
		},
		{
			name: "a classified failure is an infrastructure error",
			x: func() *execution {
				x := executionForTest(liveParent, liveExec)
				x.recordFailure(failure{kind: oci.FailureContainerStart, operation: "start container", err: waitErr})
				return x
			}(),
			want: OutcomeInfrastructureError,
		},
		{
			name: "an evidence failure after a zero exit is an infrastructure error",
			x: func() *execution {
				x := executionForTest(liveParent, liveExec)
				x.hasResult = true
				x.recordFailure(failure{
					kind:      oci.FailureContainerLogs,
					operation: "read container logs",
					err:       oci.NewError(oci.FailureContainerLogs, "read container logs", errors.New("stream closed")),
				})
				return x
			}(),
			want: OutcomeInfrastructureError,
		},
		{
			name: "a valid zero exit is completed",
			x: func() *execution {
				x := executionForTest(liveParent, liveExec)
				x.hasResult = true
				x.wait = oci.ContainerResult{OOMKnown: true}
				return x
			}(),
			want: OutcomeCompleted,
		},
		{
			name: "a gap fails closed",
			x:    executionForTest(liveParent, liveExec),
			want: OutcomeInfrastructureError,
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			if got := testCase.x.decide(); got != testCase.want {
				t.Errorf("decide() = %q, want %q", got, testCase.want)
			}
		})
	}
}

func TestHeartbeatFailureKind(t *testing.T) {
	cases := []struct {
		name string
		loss error
		want oci.FailureKind
	}{
		{
			name: "nil loss",
			loss: nil,
			want: "",
		},
		{
			name: "lease write failure has no OCI analogue",
			loss: fmt.Errorf("%s: %w", run.ErrHeartbeatLost.Error(), errors.New("read run lease: file is gone")),
			want: "",
		},
		{
			name: "already classified loss keeps its kind",
			loss: fmt.Errorf("%s: %w", run.ErrHeartbeatLost.Error(),
				oci.NewError(oci.FailureRuntimeUnsupported, "probe runtime", errors.New("runtime is not linux"))),
			want: oci.FailureRuntimeUnsupported,
		},
		{
			name: "a daemon connectivity cause is runtime unavailable",
			loss: fmt.Errorf("%s: %w", run.ErrHeartbeatLost.Error(),
				errors.New("cannot connect to the docker daemon")),
			want: oci.FailureRuntimeUnavailable,
		},
		{
			name: "a connection reset cause is runtime unavailable",
			loss: fmt.Errorf("%s: %w", run.ErrHeartbeatLost.Error(), errors.New("dial tcp: connection reset by peer")),
			want: oci.FailureRuntimeUnavailable,
		},
		{
			name: "an unclassified cause introduces no kind",
			loss: fmt.Errorf("%s: %w", run.ErrHeartbeatLost.Error(), errors.New("write: no space left on device")),
			want: "",
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			if got := heartbeatFailureKind(testCase.loss); got != testCase.want {
				t.Errorf("heartbeatFailureKind(%v) = %q, want %q", testCase.loss, got, testCase.want)
			}
		})
	}
}

func TestFailureTextIsOneBoundedLine(t *testing.T) {
	x := &execution{}
	x.primaryErr = fmt.Errorf("daemon refused:\n\tsecond line\x1b[31m red\x1b[0m\nthird line")
	x.note("stop container container-1", errors.New("boom\nmore"))

	text := x.failureText()
	if strings.ContainsAny(text, "\n\r\t\x1b") {
		t.Errorf("failure text = %q, want one sanitized line", text)
	}
	if !strings.HasPrefix(text, "daemon refused:") {
		t.Errorf("failure text = %q, want the primary cause first", text)
	}
	if !strings.Contains(text, "stop container container-1: boom more") {
		t.Errorf("failure text = %q, want the supplemental cleanup failure recorded", text)
	}
	if got := len([]rune(text)); got > failureTextLimit {
		t.Errorf("failure text is %d runes, want at most %d", got, failureTextLimit)
	}
}

func TestFailureTextIsEmptyWithoutFailures(t *testing.T) {
	x := &execution{}
	if got := x.failureText(); got != "" {
		t.Errorf("failureText() = %q, want an empty string", got)
	}
}

func TestRecordFailureKeepsTheFirstCause(t *testing.T) {
	x := &execution{}
	first := failure{kind: oci.FailureContainerWait, operation: "wait for container", err: errors.New("daemon refused")}
	x.recordFailure(first)
	x.recordFailure(failure{kind: oci.FailureContainerStop, operation: "stop container", err: errors.New("cleanup failed")})

	if x.primaryKind != oci.FailureContainerWait || x.primaryOp != "wait for container" {
		t.Errorf("primary failure = %q/%q, want the first cause preserved", x.primaryKind, x.primaryOp)
	}
}

func TestDegradeEvidence(t *testing.T) {
	cases := []struct {
		in   Outcome
		want Outcome
	}{
		{OutcomeCompleted, OutcomeInfrastructureError},
		{OutcomeNonZeroExit, OutcomeNonZeroExit},
		{OutcomeTimedOut, OutcomeTimedOut},
		{OutcomeCancelled, OutcomeCancelled},
		{OutcomeHeartbeatLost, OutcomeHeartbeatLost},
		{OutcomeInfrastructureError, OutcomeInfrastructureError},
	}
	for _, testCase := range cases {
		if got := degradeEvidence(testCase.in); got != testCase.want {
			t.Errorf("degradeEvidence(%q) = %q, want %q", testCase.in, got, testCase.want)
		}
	}
}

func TestValidateReadinessPolicyMirrorsTheSandboxRule(t *testing.T) {
	complete := oci.ReadinessPolicy{
		RequireLinux:       true,
		RequireSeccomp:     true,
		RequirePidsLimit:   true,
		RequireMemoryLimit: true,
	}
	if err := validateReadinessPolicy(complete); err != nil {
		t.Errorf("validateReadinessPolicy(complete) = %v, want nil", err)
	}

	// Every capability the sandbox mandates is required, and the caller's
	// host/rootless choices are left to the readiness check itself.
	incomplete := map[string]oci.ReadinessPolicy{
		"zero policy":     {},
		"without linux":   {RequireSeccomp: true, RequirePidsLimit: true, RequireMemoryLimit: true},
		"without seccomp": {RequireLinux: true, RequirePidsLimit: true, RequireMemoryLimit: true},
		"without pids":    {RequireLinux: true, RequireSeccomp: true, RequireMemoryLimit: true},
		"without memory":  {RequireLinux: true, RequireSeccomp: true, RequirePidsLimit: true},
		"advisory only":   {RequireRootless: true, MinAPIVersion: oci.MinimumAPIVersion},
	}
	for name, policy := range incomplete {
		if err := validateReadinessPolicy(policy); err == nil {
			t.Errorf("validateReadinessPolicy(%s) = nil, want a rejection", name)
		}
	}

	// RequireHostLinux and RequireRootless are policy choices, not pre-checks.
	choices := oci.ReadinessPolicy{
		RequireLinux:       true,
		RequireSeccomp:     true,
		RequirePidsLimit:   true,
		RequireMemoryLimit: true,
		RequireHostLinux:   false,
		RequireRootless:    false,
	}
	if err := validateReadinessPolicy(choices); err != nil {
		t.Errorf("validateReadinessPolicy(host/rootless choices) = %v, want nil", err)
	}
}

func TestDetachedContextSurvivesParentCancellation(t *testing.T) {
	parent, cancelParent := context.WithCancel(context.Background())
	ctx, cancelCtx := detached(parent, time.Minute)
	defer cancelCtx()

	cancelParent()
	select {
	case <-ctx.Done():
		t.Fatal("a detached context died with its parent")
	default:
	}
}

func TestDetachedContextIsBounded(t *testing.T) {
	parent := context.Background()
	ctx, cancelCtx := detached(parent, 20*time.Millisecond)
	defer cancelCtx()

	select {
	case <-ctx.Done():
		if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
			t.Errorf("detached context error = %v, want a deadline", ctx.Err())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a detached context was not bounded")
	}
}

func TestPolicyErrorIsNotADaemonFailure(t *testing.T) {
	err := policyError("validate execution request", errors.New("runtime is required"))
	if !oci.IsKind(err, oci.FailureSandboxPolicy) {
		t.Errorf("error = %v, want a sandbox policy violation", err)
	}
	if oci.IsKind(err, oci.FailureRuntimeUnavailable) {
		t.Errorf("error = %v, want no daemon failure classification", err)
	}
}

func TestRecordRendersTimestampsAndLogFileArray(t *testing.T) {
	activeRun := newInternalTestRun(t)
	x := &execution{
		req:       Request{ActiveRun: activeRun},
		startedAt: time.Date(2026, time.January, 2, 3, 4, 5, 0, time.UTC),
		finished:  time.Date(2026, time.January, 2, 3, 4, 6, 0, time.UTC),
		wait:      oci.ContainerResult{ExitCode: 3, OOMKnown: true},
		container: "container-1",
	}

	record := x.record(OutcomeNonZeroExit)
	if record.RunID != activeRun.ID {
		t.Errorf("record run ID = %q, want %q", record.RunID, activeRun.ID)
	}
	if record.ContainerID != "container-1" {
		t.Errorf("record container ID = %q, want container-1", record.ContainerID)
	}
	if record.StartedAt != "2026-01-02T03:04:05Z" || record.FinishedAt != "2026-01-02T03:04:06Z" {
		t.Errorf("timestamps = %q/%q, want RFC3339", record.StartedAt, record.FinishedAt)
	}
	if record.LogFiles == nil || len(record.LogFiles) != 0 {
		t.Errorf("log files = %v, want an empty array rather than null", record.LogFiles)
	}
	if record.ExitCode != 3 || !record.OOMKnown || record.OOMKilled {
		t.Errorf("exit and OOM state = %+v", record)
	}
	if record.Outcome != OutcomeNonZeroExit {
		t.Errorf("outcome = %q, want %q", record.Outcome, OutcomeNonZeroExit)
	}
}
