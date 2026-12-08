package execution_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/dhjohan/skewsim/internal/execution"
	"github.com/dhjohan/skewsim/internal/oci"
	"github.com/dhjohan/skewsim/internal/run"
)

// recordForTest mirrors the durable execution.json document. It is declared
// here rather than imported so the test asserts the persisted contract, not the
// implementation's types.
type recordForTest struct {
	SchemaVersion int      `json:"schemaVersion"`
	RunID         string   `json:"runId"`
	Outcome       string   `json:"outcome"`
	StartedAt     string   `json:"startedAt"`
	FinishedAt    string   `json:"finishedAt"`
	ExitCode      int      `json:"exitCode"`
	OOMKilled     bool     `json:"oomKilled"`
	OOMKnown      bool     `json:"oomKnown"`
	ContainerID   string   `json:"containerId"`
	LogFiles      []string `json:"logFiles"`
	Stdout        struct {
		Bytes     int  `json:"bytes"`
		Truncated bool `json:"truncated"`
	} `json:"stdout"`
	Stderr struct {
		Bytes     int  `json:"bytes"`
		Truncated bool `json:"truncated"`
	} `json:"stderr"`
	Failure struct {
		Kind      string `json:"kind"`
		Operation string `json:"operation"`
		Error     string `json:"error"`
	} `json:"failure"`
}

// readRecord decodes the persisted execution record.
func readRecord(t *testing.T, activeRun *run.Run) recordForTest {
	t.Helper()
	var record recordForTest
	if err := json.Unmarshal(artifact(t, activeRun, executionRecordFile), &record); err != nil {
		t.Fatalf("decode execution record: %v", err)
	}
	return record
}

func TestExecuteRecordIsPersistedForEveryOutcome(t *testing.T) {
	f := newFixture(t)

	result, err := execution.Execute(t.Context(), f.Request)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	record := readRecord(t, f.Run)

	if record.SchemaVersion == 0 {
		t.Error("record has no schema version")
	}
	if record.RunID != f.Run.ID {
		t.Errorf("record run ID = %q, want %q", record.RunID, f.Run.ID)
	}
	if record.Outcome != string(result.Outcome) {
		t.Errorf("record outcome = %q, want %q", record.Outcome, result.Outcome)
	}
	if record.ContainerID != fakeContainerID {
		t.Errorf("record container ID = %q, want %q", record.ContainerID, fakeContainerID)
	}
	for _, stamp := range []string{record.StartedAt, record.FinishedAt} {
		parsed, parseErr := time.Parse(time.RFC3339, stamp)
		if parseErr != nil {
			t.Errorf("timestamp %q is not RFC3339: %v", stamp, parseErr)
			continue
		}
		if parsed.IsZero() {
			t.Errorf("timestamp %q is zero", stamp)
		}
	}
	if record.ExitCode != result.Evidence.Wait.ExitCode || record.ExitCode != 0 {
		t.Errorf("record exit code = %d, want 0", record.ExitCode)
	}
	if !record.OOMKnown || record.OOMKilled {
		t.Errorf("record OOM state = killed:%v known:%v, want known and not killed", record.OOMKilled, record.OOMKnown)
	}
	if record.Failure.Kind != "" || record.Failure.Error != "" {
		t.Errorf("record failure = %+v, want none", record.Failure)
	}
	// The record carries counts, never raw untrusted output.
	raw := string(artifact(t, f.Run, executionRecordFile))
	for _, forbidden := range []string{"stdout-evidence", "stderr-evidence"} {
		if strings.Contains(raw, forbidden) {
			t.Errorf("record contains raw repository output %q:\n%s", forbidden, raw)
		}
	}
	if record.Stdout.Bytes != len(f.Runtime.logs.Stdout) || record.Stderr.Bytes != len(f.Runtime.logs.Stderr) {
		t.Errorf("record stream bytes = %d/%d, want %d/%d",
			record.Stdout.Bytes, record.Stderr.Bytes, len(f.Runtime.logs.Stdout), len(f.Runtime.logs.Stderr))
	}
}

func TestExecuteRecordHasNoPassLikeField(t *testing.T) {
	raw := string(artifact(t, newFixtureExecution(t), executionRecordFile))
	for _, verdict := range []string{"PASS", "pass", "verdict", "compatible", "compatibility", "success"} {
		if strings.Contains(raw, verdict) {
			t.Errorf("execution record contains verdict-shaped text %q:\n%s", verdict, raw)
		}
	}
}

// newFixtureExecution runs one default execution and returns its run.
func newFixtureExecution(t *testing.T) *run.Run {
	t.Helper()
	f := newFixture(t)
	if _, err := execution.Execute(t.Context(), f.Request); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	return f.Run
}

func TestExecuteSeparatesStreamsAndReportsTruncation(t *testing.T) {
	f := newFixture(t)
	f.Runtime.logs = oci.ContainerLogs{
		Stdout:          []byte(strings.Repeat("o", 64)),
		Stderr:          []byte("short"),
		StdoutTruncated: true,
	}
	f.Request.LogLimit = 64

	result, err := execution.Execute(t.Context(), f.Request)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if !result.Evidence.Logs.StdoutTruncated || result.Evidence.Logs.StderrTruncated {
		t.Errorf("truncation flags = %v/%v, want stdout only",
			result.Evidence.Logs.StdoutTruncated, result.Evidence.Logs.StderrTruncated)
	}
	if len(result.Evidence.Logs.Stdout) != 64 || string(result.Evidence.Logs.Stderr) != "short" {
		t.Errorf("logs = %q/%q, want the two streams kept separate", result.Evidence.Logs.Stdout, result.Evidence.Logs.Stderr)
	}
	if len(f.Runtime.logOptions) != 1 || f.Runtime.logOptions[0].MaxBytesPerStream != 64 {
		t.Errorf("log options = %+v, want the requested per-stream bound", f.Runtime.logOptions)
	}

	record := readRecord(t, f.Run)
	if record.Stdout.Bytes != 64 || !record.Stdout.Truncated {
		t.Errorf("record stdout = %+v, want 64 bytes truncated", record.Stdout)
	}
	if record.Stderr.Bytes != len("short") || record.Stderr.Truncated {
		t.Errorf("record stderr = %+v, want the full stream", record.Stderr)
	}
	// The persisted artifacts are bounded exactly like the captured streams.
	if got := len(artifact(t, f.Run, stdoutLogFile)); got != 64 {
		t.Errorf("persisted stdout bytes = %d, want 64", got)
	}
	if got := string(artifact(t, f.Run, stderrLogFile)); got != "short" {
		t.Errorf("persisted stderr = %q, want %q", got, "short")
	}
}

func TestExecuteLogRetrievalFailureAfterZeroExitIsInfrastructureError(t *testing.T) {
	f := newFixture(t)
	waitResult := oci.ContainerResult{ExitCode: 0, OOMKnown: true}
	f.Runtime.waitFn = func(context.Context, string) (oci.ContainerResult, error) { return waitResult, nil }
	f.Runtime.logs = oci.ContainerLogs{Stdout: []byte("partial")}
	logErr := oci.NewError(oci.FailureContainerLogs, "read logs for container "+fakeContainerID, errors.New("log stream closed"))
	f.Runtime.logsErr = logErr

	result, err := execution.Execute(t.Context(), f.Request)
	if !errors.Is(err, logErr) {
		t.Fatalf("error = %v, want the classified log failure", err)
	}
	if result.Outcome != execution.OutcomeInfrastructureError {
		t.Fatalf("outcome = %q, want %q", result.Outcome, execution.OutcomeInfrastructureError)
	}
	if result.Evidence.FailureKind != oci.FailureContainerLogs {
		t.Errorf("failure kind = %q, want %q", result.Evidence.FailureKind, oci.FailureContainerLogs)
	}
	// Evidence loss is not a workload exit: the observed exit code survives.
	if result.Evidence.Wait.ExitCode != waitResult.ExitCode || !result.Evidence.Wait.OOMKnown {
		t.Errorf("wait evidence = %+v, want the preserved %+v", result.Evidence.Wait, waitResult)
	}
	// The container still exited on its own, so it was never stopped or killed.
	if len(f.Runtime.stopped) != 0 || len(f.Runtime.killed) != 0 {
		t.Errorf("an exited container was cleaned up: stopped=%v killed=%v", f.Runtime.stopped, f.Runtime.killed)
	}
	record := readRecord(t, f.Run)
	if record.Outcome != string(execution.OutcomeInfrastructureError) {
		t.Errorf("record outcome = %q, want the failure", record.Outcome)
	}
	if !strings.Contains(record.Failure.Error, "log stream closed") {
		t.Errorf("record failure error = %q, want the log cause", record.Failure.Error)
	}
}

func TestExecuteLogRetrievalFailureAfterNonZeroExitStaysNonZeroExit(t *testing.T) {
	f := newFixture(t)
	waitResult := oci.ContainerResult{ExitCode: 42, OOMKnown: true}
	f.Runtime.waitFn = func(context.Context, string) (oci.ContainerResult, error) { return waitResult, nil }
	logErr := oci.NewError(oci.FailureContainerLogs, "read logs for container "+fakeContainerID, errors.New("log stream closed"))
	f.Runtime.logsErr = logErr

	result, err := execution.Execute(t.Context(), f.Request)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	// The exit code is the primary signal and is known, so a lost log capture
	// cannot rewrite it.
	if result.Outcome != execution.OutcomeNonZeroExit {
		t.Fatalf("outcome = %q, want %q", result.Outcome, execution.OutcomeNonZeroExit)
	}
	if result.Evidence.Wait.ExitCode != 42 {
		t.Errorf("exit code = %d, want 42", result.Evidence.Wait.ExitCode)
	}
	if result.Evidence.FailureKind != oci.FailureContainerLogs {
		t.Errorf("failure kind = %q, want the log failure recorded", result.Evidence.FailureKind)
	}
	if !strings.Contains(result.Evidence.FailureErr, "log stream closed") {
		t.Errorf("failure text = %q, want the log failure recorded", result.Evidence.FailureErr)
	}
}

func TestExecutePersistLogsWritesBoundedArtifacts(t *testing.T) {
	f := newFixture(t)
	f.Request.PersistLogs = true

	result, err := execution.Execute(t.Context(), f.Request)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if !equalStrings(result.Evidence.LogFiles, []string{stdoutLogFile, stderrLogFile}) {
		t.Errorf("log files = %v, want both bounded streams", result.Evidence.LogFiles)
	}
	for _, name := range []string{stdoutLogFile, stderrLogFile, executionRecordFile} {
		if !hasArtifact(t, f.Run, name) {
			t.Errorf("artifact %s was not persisted", name)
		}
	}
	// Artifacts are owner-only, matching the run package's narrowing rule.
	for _, name := range []string{stdoutLogFile, stderrLogFile, executionRecordFile} {
		info, statErr := os.Stat(filepath.Join(f.Run.StateDir(), name))
		if statErr != nil {
			t.Fatalf("stat %s: %v", name, statErr)
		}
		if runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0 {
			t.Errorf("artifact %s mode = %o, want owner-only", name, info.Mode().Perm())
		}
	}
	if !equalStrings(readRecord(t, f.Run).LogFiles, []string{stdoutLogFile, stderrLogFile}) {
		t.Errorf("record log files = %v, want both bounded streams", readRecord(t, f.Run).LogFiles)
	}
}

func TestExecuteWithoutPersistLogsWritesOnlyTheRecord(t *testing.T) {
	f := newFixture(t)
	f.Request.PersistLogs = false

	result, err := execution.Execute(t.Context(), f.Request)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if len(result.Evidence.LogFiles) != 0 {
		t.Errorf("log files = %v, want none", result.Evidence.LogFiles)
	}
	if hasArtifact(t, f.Run, stdoutLogFile) || hasArtifact(t, f.Run, stderrLogFile) {
		t.Error("raw streams were persisted although they were not requested")
	}
	if !hasArtifact(t, f.Run, executionRecordFile) {
		t.Error("execution record was not persisted")
	}
	if got := readRecord(t, f.Run).LogFiles; len(got) != 0 {
		t.Errorf("record log files = %v, want an empty array", got)
	}
}

func TestExecuteValidationRejectsRequestsWithoutSideEffects(t *testing.T) {
	incompletePolicy := oci.ReadinessPolicy{RequireRootless: true, MinAPIVersion: oci.MinimumAPIVersion}

	cases := []struct {
		name   string
		mutate func(*fixture)
	}{
		{"nil runtime", func(f *fixture) { f.Request.Runtime = nil }},
		{"nil run", func(f *fixture) { f.Request.ActiveRun = nil }},
		{"nil readiness", func(f *fixture) { f.Request.Readiness = nil }},
		{"empty tool version", func(f *fixture) { f.Request.ToolVersion = "   " }},
		{"zero heartbeat interval", func(f *fixture) { f.Request.HeartbeatInterval = 0 }},
		{"negative heartbeat interval", func(f *fixture) { f.Request.HeartbeatInterval = -time.Second }},
		{"zero execution timeout", func(f *fixture) { f.Request.ExecutionTimeout = 0 }},
		{"negative execution timeout", func(f *fixture) { f.Request.ExecutionTimeout = -time.Second }},
		{"zero stop grace", func(f *fixture) { f.Request.StopGrace = 0 }},
		{"negative stop grace", func(f *fixture) { f.Request.StopGrace = -time.Second }},
		{"zero log limit", func(f *fixture) { f.Request.LogLimit = 0 }},
		{"negative log limit", func(f *fixture) { f.Request.LogLimit = -1 }},
		{"spec without user", func(f *fixture) { f.Request.Spec.User = "root:root" }},
		{"spec without command", func(f *fixture) { f.Request.Spec.Command = nil; f.Request.Spec.Entrypoint = nil }},
		{"policy without linux", func(f *fixture) {
			policy := executionReadinessPolicy()
			policy.RequireLinux = false
			f.Request.Readiness = &policy
		}},
		{"policy without seccomp", func(f *fixture) {
			policy := executionReadinessPolicy()
			policy.RequireSeccomp = false
			f.Request.Readiness = &policy
		}},
		{"policy without pids", func(f *fixture) {
			policy := executionReadinessPolicy()
			policy.RequirePidsLimit = false
			f.Request.Readiness = &policy
		}},
		{"policy without memory", func(f *fixture) {
			policy := executionReadinessPolicy()
			policy.RequireMemoryLimit = false
			f.Request.Readiness = &policy
		}},
		{"incomplete policy", func(f *fixture) { f.Request.Readiness = &incompletePolicy }},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			f := newFixture(t)
			testCase.mutate(&f)

			result, err := execution.Execute(t.Context(), f.Request)
			if err == nil {
				t.Fatal("Execute accepted an invalid request")
			}
			if !oci.IsKind(err, oci.FailureSandboxPolicy) {
				t.Errorf("error = %v, want a policy failure rather than a daemon failure", err)
			}
			if result.Outcome != "" {
				t.Errorf("outcome = %q, want none", result.Outcome)
			}
			if !reflect.DeepEqual(result.Evidence, execution.Evidence{}) {
				t.Errorf("evidence = %+v, want none", result.Evidence)
			}
			// No side effects of any kind.
			if f.Runtime.probeCalls != 0 || len(f.Runtime.containers) != 0 || len(f.Runtime.started) != 0 {
				t.Errorf("the runtime was used: %v", f.Runtime.order)
			}
			if f.Run.HasActiveHeartbeat() {
				t.Error("an invalid request started a heartbeat")
			}
			if got := outstandingKeys(t, f.Run); len(got) != 0 {
				t.Errorf("outstanding resources = %v, want none", got)
			}
			if hasArtifact(t, f.Run, executionRecordFile) {
				t.Error("an invalid request persisted evidence")
			}
			if status := runStatus(t, f.Run); status != run.StateSnapshotReady {
				t.Errorf("run status = %q, want %q untouched", status, run.StateSnapshotReady)
			}
		})
	}
}

func TestExecuteNeverReportsCompletedWhenInfrastructureFailed(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*fixture)
		want   execution.Outcome
	}{
		{
			name: "wait fails",
			mutate: func(f *fixture) {
				waitErr := oci.NewError(oci.FailureContainerWait, "wait for container "+fakeContainerID, errors.New("daemon refused"))
				f.Runtime.waitFn = func(context.Context, string) (oci.ContainerResult, error) {
					return oci.ContainerResult{}, waitErr
				}
			},
			want: execution.OutcomeInfrastructureError,
		},
		{
			name: "start fails",
			mutate: func(f *fixture) {
				f.Runtime.startErr = oci.NewError(oci.FailureContainerStart, "start container", errors.New("daemon refused"))
			},
			want: execution.OutcomeInfrastructureError,
		},
		{
			name: "preparation fails",
			mutate: func(f *fixture) {
				f.Runtime.containerErr = oci.NewError(oci.FailureContainerCreate, "create container", errors.New("daemon refused"))
			},
			want: execution.OutcomeInfrastructureError,
		},
		{
			name: "log capture fails",
			mutate: func(f *fixture) {
				f.Runtime.logsErr = oci.NewError(oci.FailureContainerLogs, "read container logs", errors.New("stream closed"))
			},
			want: execution.OutcomeInfrastructureError,
		},
		{
			name: "execution times out",
			mutate: func(f *fixture) {
				f.Request.ExecutionTimeout = 150 * time.Millisecond
				f.Runtime.waitFn = blockingWait(oci.FailureContainerWait)
			},
			want: execution.OutcomeTimedOut,
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			f := newFixture(t)
			f.Request.PersistLogs = false
			testCase.mutate(&f)

			result, err := execution.Execute(t.Context(), f.Request)
			if err == nil {
				t.Fatalf("Execute reported success for %s", testCase.name)
			}
			if result.Outcome != testCase.want {
				t.Errorf("outcome = %q, want %q", result.Outcome, testCase.want)
			}
			if result.Outcome == execution.OutcomeCompleted {
				t.Errorf("outcome = %q, want an infrastructure failure never to read as success", result.Outcome)
			}
			// The failure is always recorded in the durable audit trail.
			record := readRecord(t, f.Run)
			if record.Outcome != string(result.Outcome) || record.Failure.Error == "" {
				t.Errorf("record = %+v, want the failure recorded", record.Failure)
			}
		})
	}
}

func TestExecuteParentCancellationIsNotCompleted(t *testing.T) {
	f := newFixture(t)
	f.Runtime.waitFn = blockingWait(oci.FailureContainerWait)

	parent, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		time.Sleep(60 * time.Millisecond)
		cancel()
	}()

	result, err := execution.Execute(parent, f.Request)
	if err == nil {
		t.Fatal("Execute reported success for a cancelled parent")
	}
	if result.Outcome != execution.OutcomeCancelled {
		t.Fatalf("outcome = %q, want %q", result.Outcome, execution.OutcomeCancelled)
	}
	if result.Outcome == execution.OutcomeCompleted {
		t.Error("a cancelled run must never read as an execution result")
	}
}

func TestResultAndEvidenceCarryNoVerdictField(t *testing.T) {
	// "Failure*" fields report why a run failed; they are not verdicts. What
	// must not exist is any field that could be read as a compatibility
	// conclusion.
	verdictShaped := []string{"pass", "verdict", "success", "compatible", "compatibility"}
	for _, typ := range []reflect.Type{
		reflect.TypeOf(execution.Result{}),
		reflect.TypeOf(execution.Evidence{}),
	} {
		for i := range typ.NumField() {
			name := strings.ToLower(typ.Field(i).Name)
			for _, forbidden := range verdictShaped {
				if strings.Contains(name, forbidden) {
					t.Errorf("%s.%s carries verdict-shaped field name %q", typ.Name(), typ.Field(i).Name, forbidden)
				}
			}
		}
	}
}

func TestExecuteLeavesNoGoroutinesBehind(t *testing.T) {
	baseline := runtime.NumGoroutine()

	for i := range 3 {
		t.Run(fmt.Sprintf("iteration-%d", i), func(t *testing.T) {
			f := newFixture(t)
			f.Request.PersistLogs = false

			result, err := execution.Execute(t.Context(), f.Request)
			if err != nil {
				t.Fatalf("Execute: %v", err)
			}
			if result.Outcome != execution.OutcomeCompleted {
				t.Fatalf("outcome = %q, want %q", result.Outcome, execution.OutcomeCompleted)
			}
			if len(f.Runtime.waited) != 1 {
				t.Errorf("wait calls = %d, want 1", len(f.Runtime.waited))
			}
		})
	}

	waitForGoroutineCount(t, baseline)
}

func TestExecuteFailurePathsReconcileTheLedgerOnClose(t *testing.T) {
	cases := []struct {
		name string
		want bool // whether the container was created before the failure
	}{
		{name: "completed", want: true},
		{name: "nonzero exit", want: true},
		{name: "timeout", want: true},
		{name: "parent cancelled", want: true},
		{name: "wait failure", want: true},
		{name: "log failure", want: true},
		{name: "start failure", want: true},
		{name: "prepare failure", want: false},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			f := newFixture(t)
			f.Request.PersistLogs = false

			ctx := t.Context()
			switch testCase.name {
			case "completed":
				runAndClose(t, &f, ctx, run.LeaseCompleted)
			case "nonzero exit":
				f.Runtime.waitFn = func(context.Context, string) (oci.ContainerResult, error) {
					return oci.ContainerResult{ExitCode: 3, OOMKnown: true}, nil
				}
				runAndClose(t, &f, ctx, run.LeaseCompleted)
			case "timeout":
				f.Request.ExecutionTimeout = 150 * time.Millisecond
				f.Runtime.waitFn = blockingWait(oci.FailureContainerWait)
				runAndClose(t, &f, ctx, run.LeaseFailed)
			case "parent cancelled":
				f.Runtime.waitFn = blockingWait(oci.FailureContainerWait)
				parent, cancel := context.WithCancel(context.Background())
				go func() {
					time.Sleep(60 * time.Millisecond)
					cancel()
				}()
				defer cancel()
				runAndClose(t, &f, parent, run.LeaseFailed)
			case "wait failure":
				f.Runtime.waitFn = func(context.Context, string) (oci.ContainerResult, error) {
					return oci.ContainerResult{}, oci.NewError(oci.FailureContainerWait, "wait for container", errors.New("daemon refused"))
				}
				runAndClose(t, &f, ctx, run.LeaseFailed)
			case "log failure":
				f.Runtime.logsErr = oci.NewError(oci.FailureContainerLogs, "read container logs", errors.New("stream closed"))
				runAndClose(t, &f, ctx, run.LeaseFailed)
			case "start failure":
				f.Runtime.startErr = oci.NewError(oci.FailureContainerStart, "start container", errors.New("daemon refused"))
				runAndClose(t, &f, ctx, run.LeaseFailed)
			case "prepare failure":
				f.Runtime.containerErr = oci.NewError(oci.FailureContainerCreate, "create container", errors.New("daemon refused"))
				runAndClose(t, &f, ctx, run.LeaseFailed)
			}

			if got := outstandingKeys(t, f.Run); len(got) != 0 {
				t.Errorf("outstanding resources = %v, want every ledger entry reconciled", got)
			}
			if testCase.want {
				if len(f.Runtime.removedContainers) != 1 {
					t.Errorf("removed containers = %v, want 1", f.Runtime.removedContainers)
				}
			}
			if len(f.Runtime.removedNetworks) != 1 {
				t.Errorf("removed networks = %v, want 1", f.Runtime.removedNetworks)
			}
			// Reconciliation order is dependency order: container before network.
			if got := cleanupOrder(f.Runtime); !equalStrings(got, []string{"cleanup-container", "cleanup-network"}) {
				t.Errorf("cleanup order = %v, want the container removed first", got)
			}
		})
	}
}

// runAndClose executes one scenario and then closes the run exactly as the
// orchestrator's caller does. Reconciliation failures are test failures: the
// caller must be able to close every path Execute can produce.
func runAndClose(t *testing.T, f *fixture, ctx context.Context, terminal run.LeaseState) execution.Result {
	t.Helper()
	if ctx == nil {
		ctx = t.Context()
	}
	result, execErr := execution.Execute(ctx, f.Request)
	if execErr != nil && result.Outcome == execution.OutcomeCompleted {
		t.Errorf("Execute reported completed with an error: %v", execErr)
	}
	if closeErr := closeRun(t, f.Run); closeErr != nil {
		t.Fatalf("Close: %v", closeErr)
	}
	return result
}

// cleanupOrder returns the recorded cleanup operations in order.
func cleanupOrder(fake *fakeRuntime) []string {
	order := make([]string, 0, len(fake.order))
	for _, operation := range fake.order {
		if strings.HasPrefix(operation, "cleanup-") {
			order = append(order, operation)
		}
	}
	return order
}

// waitForGoroutineCount fails when the goroutine count does not return to the
// baseline within a bounded time, which is the observable proof that the
// supervision goroutine and the heartbeat exited instead of leaking.
func waitForGoroutineCount(t *testing.T, baseline int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for runtime.NumGoroutine() > baseline {
		if time.Now().After(deadline) {
			t.Fatalf("goroutine count stayed at %d, above baseline %d", runtime.NumGoroutine(), baseline)
		}
		time.Sleep(5 * time.Millisecond)
	}
}
