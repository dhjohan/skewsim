package execution

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/dhjohan/skewsim/internal/sanitize"
)

// Durable artifact names and mode. The names are private because callers address
// execution evidence through the run ledger and the artifacts it owns rather
// than through this package's constants; the schema version is exported because
// consumers of the durable record must be able to reject an unknown version.
const (
	executionRecordName = "execution.json"
	stdoutLogName       = "stdout.log"
	stderrLogName       = "stderr.log"

	// artifactMode is narrowed to owner-only by Run.WriteArtifact regardless of
	// what is requested here.
	artifactMode = 0o600

	// EvidenceRecordSchemaVersion changes only with a documented compatibility
	// decision, matching the durable-record convention used across this repo.
	EvidenceRecordSchemaVersion = 1
)

// Bounds for evidence collection and failure text. They mirror the conventions
// used by the report and run layers: bounded, control-character-free, and never
// unbounded.
const (
	// evidenceGrace bounds post-exit log collection on a detached context.
	evidenceGrace = 30 * time.Second
	// stopCleanupMargin and killCleanupMargin extend the requested grace period
	// with the time the daemon needs to answer, so a bounded cleanup cannot
	// expire before the requested stop has been attempted.
	stopCleanupMargin = 10 * time.Second
	killCleanupMargin = 10 * time.Second
	// prepareGrace bounds sandbox preparation independently of the execution
	// budget: preparation includes an image pull and resource creation, which
	// are not part of the workload's own clock.
	prepareGrace = 5 * time.Minute
	// failureTextLimit bounds one failure message, matching the default bound
	// used for agent-facing text elsewhere in this repo.
	failureTextLimit = 512
	// operationTextLimit bounds the recorded operation label.
	operationTextLimit = 128
)

// evidenceRecord is the durable execution.json document. It records what was
// observed, never what was concluded: raw untrusted repository output never
// enters this record, only per-stream byte counts and truncation flags.
type evidenceRecord struct {
	SchemaVersion int           `json:"schemaVersion"`
	RunID         string        `json:"runId"`
	Outcome       Outcome       `json:"outcome"`
	StartedAt     string        `json:"startedAt"`
	FinishedAt    string        `json:"finishedAt"`
	ExitCode      int           `json:"exitCode"`
	OOMKilled     bool          `json:"oomKilled"`
	OOMKnown      bool          `json:"oomKnown"`
	ContainerID   string        `json:"containerId,omitempty"`
	LogFiles      []string      `json:"logFiles"`
	Stdout        streamRecord  `json:"stdout"`
	Stderr        streamRecord  `json:"stderr"`
	Failure       failureRecord `json:"failure"`
}

// streamRecord is the bounded summary of one captured stream.
type streamRecord struct {
	Bytes     int  `json:"bytes"`
	Truncated bool `json:"truncated"`
}

// failureRecord is the classified primary failure plus any supplemental cleanup
// or evidence failure, as bounded one-line text.
type failureRecord struct {
	Kind      string `json:"kind,omitempty"`
	Operation string `json:"operation,omitempty"`
	Error     string `json:"error,omitempty"`
}

// record renders the durable evidence document for one outcome.
func (x *execution) record(outcome Outcome) evidenceRecord {
	logFiles := x.logFiles
	if logFiles == nil {
		// JSON consumers receive arrays, not null collections.
		logFiles = []string{}
	}
	return evidenceRecord{
		SchemaVersion: EvidenceRecordSchemaVersion,
		RunID:         x.req.ActiveRun.ID,
		Outcome:       outcome,
		StartedAt:     x.startedAt.UTC().Format(time.RFC3339),
		FinishedAt:    x.finished.UTC().Format(time.RFC3339),
		ExitCode:      x.wait.ExitCode,
		OOMKilled:     x.wait.OOMKilled,
		OOMKnown:      x.wait.OOMKnown,
		ContainerID:   x.container,
		LogFiles:      logFiles,
		Stdout:        streamRecord{Bytes: len(x.logs.Stdout), Truncated: x.logs.StdoutTruncated},
		Stderr:        streamRecord{Bytes: len(x.logs.Stderr), Truncated: x.logs.StderrTruncated},
		Failure: failureRecord{
			Kind:      string(x.primaryKind),
			Operation: sanitize.String(x.primaryOp, operationTextLimit),
			Error:     x.failureText(),
		},
	}
}

// persistLogs writes the bounded streams as owner-only run artifacts and records
// the names that were actually written.
func (x *execution) persistLogs() error {
	streams := []struct {
		name string
		data []byte
	}{
		{stdoutLogName, x.logs.Stdout},
		{stderrLogName, x.logs.Stderr},
	}

	names := make([]string, 0, len(streams))
	var errs []error
	for _, stream := range streams {
		if err := x.req.ActiveRun.WriteArtifact(stream.name, stream.data, artifactMode); err != nil {
			errs = append(errs, fmt.Errorf("write %s: %w", stream.name, err))
			continue
		}
		names = append(names, stream.name)
	}
	x.logFiles = names
	return errors.Join(errs...)
}

// writeRecord persists the bounded evidence record.
func (x *execution) writeRecord(outcome Outcome) error {
	data, err := json.MarshalIndent(x.record(outcome), "", "  ")
	if err != nil {
		return fmt.Errorf("encode execution record: %w", err)
	}
	data = append(data, '\n')
	return x.req.ActiveRun.WriteArtifact(executionRecordName, data, artifactMode)
}

// evidence renders the in-memory evidence for this execution. It carries the
// same observations as the durable record, plus the captured streams themselves
// for the orchestrator's own bounded reporting.
func (x *execution) evidence() Evidence {
	return Evidence{
		StartedAt:   x.startedAt,
		FinishedAt:  x.finished,
		Wait:        x.wait,
		Logs:        x.logs,
		LogFiles:    x.logFiles,
		FailureKind: x.primaryKind,
		FailureErr:  x.failureText(),
	}
}

// failureText joins the primary cause and every supplemental note into one
// bounded, control-character-free line. The primary cause always comes first so
// a reader cannot mistake a cleanup failure for the reason the run failed.
func (x *execution) failureText() string {
	parts := make([]string, 0, len(x.notes)+1)
	if x.primaryErr != nil {
		parts = append(parts, oneLine(x.primaryErr.Error()))
	}
	parts = append(parts, x.notes...)
	if len(parts) == 0 {
		return ""
	}
	return sanitize.String(strings.Join(parts, "; "), failureTextLimit)
}

// oneLine collapses whitespace so a multi-line stack trace cannot impersonate
// several independent failures in one record.
func oneLine(in string) string {
	collapsed := strings.NewReplacer("\r\n", " ", "\r", " ", "\n", " ", "\t", " ").Replace(in)
	return strings.Join(strings.Fields(collapsed), " ")
}
