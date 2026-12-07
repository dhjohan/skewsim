// Package app implements skewsim's command-line face and orchestrates Phase 1
// execution without hiding later runtime phases behind placeholder success
// states.
package app

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/dhjohan/skewsim/internal/config"
	"github.com/dhjohan/skewsim/internal/domain"
	"github.com/dhjohan/skewsim/internal/gate"
	"github.com/dhjohan/skewsim/internal/report"
	"github.com/dhjohan/skewsim/internal/run"
	"github.com/dhjohan/skewsim/internal/sanitize"
	"github.com/dhjohan/skewsim/internal/source"
)

// Version identifies the Phase 1 implementation. It intentionally discloses
// that runtime compatibility execution is not yet available.
const Version = "0.1.0-phase1"

// Exit codes are part of the CLI contract. RUN_REQUIRED is separated from a
// compatibility failure until the runtime matrix is implemented.
const (
	ExitOK           = 0
	ExitRunRequired  = 10
	ExitInconclusive = 20
	ExitError        = 30
	ExitCancelled    = 40
)

// Application contains all external-facing dependencies.
type Application struct {
	Stdout io.Writer
	Stderr io.Writer

	RepoDir  string
	StateDir string
	WorkDir  string
}

// Run dispatches one CLI invocation.
func (a *Application) Run(ctx context.Context, args []string) int {
	if ctx == nil {
		ctx = context.Background()
	}
	a.defaults()

	if len(args) == 0 {
		a.printUsage()
		return ExitError
	}

	switch args[0] {
	case "version":
		return a.printVersion()
	case "help", "-h", "--help":
		a.printUsage()
		return ExitOK
	case "config":
		return a.configValidate(args[1:])
	case "gate":
		return a.gate(ctx, args[1:])
	default:
		fmt.Fprintf(a.Stderr, "unknown command %q\n\n", args[0])
		a.printUsage()
		return ExitError
	}
}

func (a *Application) defaults() {
	if a.Stdout == nil {
		a.Stdout = io.Discard
	}
	if a.Stderr == nil {
		a.Stderr = io.Discard
	}
	if strings.TrimSpace(a.RepoDir) == "" {
		a.RepoDir = "."
	}
}

func (a *Application) printVersion() int {
	payload := map[string]any{
		"name":                     "skewsim",
		"version":                  Version,
		"phase":                    "phase-1",
		"reportSchemaVersion":      report.SchemaVersion,
		"runtimeMatrixImplemented": false,
	}
	if err := writeJSONLine(a.Stdout, payload); err != nil {
		fmt.Fprintf(a.Stderr, "write version: %v\n", err)
		return ExitError
	}
	return ExitOK
}

func (a *Application) configValidate(args []string) int {
	if len(args) == 0 || args[0] != "validate" {
		fmt.Fprintf(a.Stderr, "config requires the validate subcommand\n")
		return ExitError
	}
	// Go's flag package stops parsing at the first positional argument, so the
	// subcommand must be removed before parsing its flags.
	args = args[1:]

	fs := flag.NewFlagSet("config validate", flag.ContinueOnError)
	fs.SetOutput(a.Stderr)

	var configPath string
	var jsonOut bool
	fs.StringVar(&configPath, "config", ".skewsim.yaml", "path to .skewsim.yaml")
	fs.BoolVar(&jsonOut, "json", false, "emit machine-readable JSON")
	if err := fs.Parse(args); err != nil {
		return ExitError
	}
	if fs.NArg() != 0 {
		fmt.Fprintf(a.Stderr, "config validate takes no additional positional arguments\n")
		return ExitError
	}

	cfg, err := config.Load(configPath)
	if err != nil {
		fmt.Fprintf(a.Stderr, "configuration invalid: %v\n", sanitize.DefaultString(err.Error()))
		return ExitError
	}

	payload := map[string]any{
		"status":                   "VALID",
		"configPath":               sanitize.Path(configPath),
		"stack":                    cfg.Stack.Type,
		"base":                     sanitize.DefaultString(cfg.Base),
		"target":                   sanitize.DefaultString(cfg.Target),
		"runtimeMatrixImplemented": false,
	}
	if !jsonOut {
		fmt.Fprintf(a.Stdout, "configuration valid: %s\n", payload["configPath"])
		return ExitOK
	}
	if err := writeJSONLine(a.Stdout, payload); err != nil {
		fmt.Fprintf(a.Stderr, "write configuration result: %v\n", err)
		return ExitError
	}
	return ExitOK
}

func (a *Application) gate(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("gate", flag.ContinueOnError)
	fs.SetOutput(a.Stderr)

	var (
		configPath     string
		repoDir        string
		baseOverride   string
		targetOverride string
		force          bool
		jsonOut        bool
	)

	fs.StringVar(&configPath, "config", ".skewsim.yaml", "path to .skewsim.yaml")
	fs.StringVar(&repoDir, "repo", a.RepoDir, "Git repository to inspect")
	fs.StringVar(&baseOverride, "base", "", "override configured base revision")
	fs.StringVar(&targetOverride, "target", "", "override configured target; use 'worktree' or a Git revision")
	fs.BoolVar(&force, "force", false, "force later tiers even when no schema path changed")
	fs.BoolVar(&jsonOut, "json", false, "emit machine-readable JSON")
	if err := fs.Parse(args); err != nil {
		return ExitError
	}
	if fs.NArg() != 0 {
		fmt.Fprintf(a.Stderr, "gate takes no positional arguments\n")
		return ExitError
	}

	cfg, err := config.Load(configPath)
	if err != nil {
		fmt.Fprintf(a.Stderr, "configuration invalid: %v\n", sanitize.DefaultString(err.Error()))
		return ExitError
	}
	if strings.TrimSpace(baseOverride) != "" {
		cfg.Base = strings.TrimSpace(baseOverride)
	}
	if strings.TrimSpace(targetOverride) != "" {
		cfg.Target = strings.TrimSpace(targetOverride)
	}
	if err := cfg.Validate(); err != nil {
		fmt.Fprintf(a.Stderr, "configuration invalid: %v\n", sanitize.DefaultString(err.Error()))
		return ExitError
	}

	repo := strings.TrimSpace(repoDir)
	if repo == "" {
		repo = a.RepoDir
	}

	store, err := run.NewStore(run.StoreOptions{StateDir: a.StateDir, WorkDir: a.WorkDir})
	if err != nil {
		fmt.Fprintf(a.Stderr, "create run store: %v\n", sanitize.DefaultString(err.Error()))
		return ExitError
	}
	defer store.Shutdown()

	activeRun, err := store.Create(ctx)
	if err != nil {
		fmt.Fprintf(a.Stderr, "create run: %v\n", sanitize.DefaultString(err.Error()))
		return ExitError
	}
	defer func() {
		if recoverErr := recover(); recoverErr != nil {
			_ = activeRun.Close(context.WithoutCancel(ctx), run.LeaseFailed)
			panic(recoverErr)
		}
		_ = activeRun.Cleanup()
	}()

	nextReport := report.New(activeRun.ID, report.CoverageTier0Only)
	nextReport.AddMatrixContract(domain.RequiredCells(cfg.RolloutPolicy()))
	nextReport.Source.Repository = sanitize.Path(repo)
	nextReport.Source.DirtyTree = cfg.Target == source.TargetWorktree

	if err := activeRun.WriteJSON("spec.json", cfg); err != nil {
		return a.finishEarly(ctx, activeRun, nextReport, jsonOut, ExitError, report.StatusError, report.FindingInfrastructure, "Could not persist the effective run specification.", errorText(err))
	}
	if err := activeRun.Transition(ctx, run.StateConfigValidated); err != nil {
		return a.finishEarly(ctx, activeRun, nextReport, jsonOut, ExitCancelled, report.StatusCancelled, report.FindingCancelled, "Run was cancelled before source capture.", errorText(err))
	}

	started := time.Now()
	if err := activeRun.Transition(ctx, run.StateSnapshotting); err != nil {
		return a.finishEarly(ctx, activeRun, nextReport, jsonOut, ExitCancelled, report.StatusCancelled, report.FindingCancelled, "Run was cancelled before source capture.", errorText(err))
	}

	sourceWorkDir, err := activeRun.WorkPath("source")
	if err != nil {
		return a.finishEarly(ctx, activeRun, nextReport, jsonOut, ExitError, report.StatusError, report.FindingInfrastructure, "Could not resolve an isolated source work directory.", errorText(err))
	}

	snapshot, err := source.Capture(ctx, source.Options{
		RepoDir:        repo,
		BaseSelector:   cfg.Base,
		TargetSelector: cfg.Target,
		WorkDir:        sourceWorkDir,
	})
	if err != nil {
		var unsupported *source.UnsupportedError
		switch {
		case errors.As(err, &unsupported):
			nextReport.Unsupported = sanitizedFeatures(unsupported.Features)
			return a.finishEarly(
				ctx, activeRun, nextReport, jsonOut,
				ExitInconclusive, report.StatusInconclusive,
				report.FindingUnsupportedFeature,
				"Repository cannot be inspected safely with Phase 1 guarantees.",
				strings.Join(unsupported.Features, "\n"),
			)
		case isCancellation(err):
			return a.finishEarly(ctx, activeRun, nextReport, jsonOut, ExitCancelled, report.StatusCancelled, report.FindingCancelled, "Phase 1 run was cancelled during source capture.", errorText(err))
		default:
			return a.finishEarly(ctx, activeRun, nextReport, jsonOut, ExitError, report.StatusError, report.FindingInfrastructure, "Phase 1 could not capture source state safely.", errorText(err))
		}
	}
	defer snapshot.Close()

	nextReport.Source.Repository = sanitize.Path(snapshot.Repository)
	nextReport.Source.BaseCommit = sanitize.DefaultString(snapshot.BaseCommit)
	nextReport.Source.TargetCommit = sanitize.DefaultString(snapshot.TargetCommit)
	nextReport.Source.TargetTree = sanitize.DefaultString(snapshot.TargetTree)
	nextReport.Source.DirtyTree = snapshot.DirtyTree
	nextReport.AddTiming("source_snapshot", time.Since(started))

	manifest := map[string]any{
		"baseSelector":   cfg.Base,
		"baseCommit":     snapshot.BaseCommit,
		"targetSelector": cfg.Target,
		"targetCommit":   snapshot.TargetCommit,
		"targetTree":     snapshot.TargetTree,
		"dirtyTree":      snapshot.DirtyTree,
	}
	if err := activeRun.WriteJSON("manifest.json", manifest); err != nil {
		return a.finishEarly(ctx, activeRun, nextReport, jsonOut, ExitError, report.StatusError, report.FindingInfrastructure, "Could not persist the source manifest.", errorText(err))
	}

	if err := activeRun.Transition(ctx, run.StateGating); err != nil {
		return a.finishEarly(ctx, activeRun, nextReport, jsonOut, ExitCancelled, report.StatusCancelled, report.FindingCancelled, "Run was cancelled after source capture.", errorText(err))
	}

	gateStart := time.Now()
	result := gate.Decide(cfg.SchemaRules(), snapshot.ChangedFiles)
	if force && result.Skip() {
		result = gate.Result{
			Decision: gate.DecisionRunRequired,
			Matched:  result.Matched,
			Reason:   "forced by operator even though no schema path changed",
		}
	}
	nextReport.AddTiming("diff_gate", time.Since(gateStart))

	changed := make([]string, 0, len(snapshot.ChangedFiles))
	for _, file := range snapshot.ChangedFiles {
		changed = append(changed, file.Path)
	}
	nextReport.Finish(changed, snapshot.ExcludedFiles)

	exitCode := ExitOK
	switch {
	case result.Skip():
		nextReport.Status = report.StatusSkipped
		nextReport.Gate.Decision = result.Decision
		nextReport.Gate.Skipped = true
		nextReport.Gate.FullRunRequired = false
		nextReport.Gate.MatchedRules = sanitizedList(result.Matched)
		nextReport.AddFinding(
			report.FindingSkippedNoSchemaTouch,
			report.SeverityInfo,
			"No configured schema-relevant path changed.",
			result.Reason,
		)
	default:
		nextReport.Status = report.StatusInconclusive
		nextReport.Gate.Decision = result.Decision
		nextReport.Gate.Skipped = false
		nextReport.Gate.FullRunRequired = true
		nextReport.Gate.MatchedRules = sanitizedList(result.Matched)
		nextReport.AddFinding(
			report.FindingSchemaTouched,
			report.SeverityBlocker,
			"Schema-relevant files changed; runtime compatibility verification is required.",
			result.Reason,
		)
		nextReport.AddFinding(
			report.FindingFullRunRequired,
			report.SeverityBlocker,
			"Phase 1 performs Tier 0 only. This result must not be interpreted as PASS.",
			"",
		)
		exitCode = ExitRunRequired
	}

	if err := snapshot.Close(); err != nil {
		nextReport.AddFinding(report.FindingInfrastructure, report.SeverityWarning, "Snapshot cleanup failed after classification.", err.Error())
		nextReport.Status = report.StatusError
		exitCode = ExitError
	}
	if err := a.writeReport(ctx, activeRun, nextReport, jsonOut); err != nil {
		fmt.Fprintf(a.Stderr, "write report: %v\n", err)
		return ExitError
	}
	return exitCode
}

func (a *Application) finishEarly(
	ctx context.Context,
	activeRun *run.Run,
	rep *report.Report,
	jsonOut bool,
	exitCode int,
	status string,
	findingCode string,
	message string,
	untrusted string,
) int {
	rep.Status = status
	rep.AddFinding(
		findingCode,
		report.SeverityBlocker,
		message,
		untrusted,
	)
	rep.Finish(nil, nil)
	if writeErr := a.writeReport(ctx, activeRun, rep, jsonOut); writeErr != nil {
		fmt.Fprintf(a.Stderr, "write report: %v\n", writeErr)
		return ExitError
	}
	return exitCode
}

func (a *Application) writeReport(ctx context.Context, activeRun *run.Run, rep *report.Report, jsonOut bool) error {
	// A cancelled Phase 1 command must still be able to record CANCELLED.
	reportCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()

	runState := run.StateReported
	switch rep.Status {
	case report.StatusCancelled:
		runState = run.StateCancelled
	case report.StatusError:
		runState = run.StateFailed
	}

	if err := activeRun.WriteJSON("report.json", rep); err != nil {
		_ = activeRun.Transition(reportCtx, run.StateFailed)
		_ = activeRun.Close(reportCtx, run.LeaseFailed)
		return fmt.Errorf("write report.json: %w", err)
	}

	if err := activeRun.Transition(reportCtx, runState); err != nil {
		_ = activeRun.Close(reportCtx, run.LeaseFailed)
		return fmt.Errorf("mark run state %s: %w", runState, err)
	}

	leaseState := run.LeaseCompleted
	switch rep.Status {
	case report.StatusCancelled:
		leaseState = run.LeaseCancelled
	case report.StatusError:
		leaseState = run.LeaseFailed
	}
	if err := activeRun.Close(reportCtx, leaseState); err != nil {
		return fmt.Errorf("close run lifecycle: %w", err)
	}

	if jsonOut {
		if err := writeJSONLine(a.Stdout, rep); err != nil {
			return err
		}
		return nil
	}
	printReportSummary(a.Stdout, rep)
	return nil
}

func printReportSummary(out io.Writer, rep *report.Report) {
	status := rep.Status
	if rep.Gate.Decision == gate.DecisionRunRequired {
		status = string(report.StatusInconclusive) + " (" + rep.Gate.Decision + ")"
	}
	fmt.Fprintf(
		out,
		"skewsim phase 1: %s\nbase=%s target=%s\n%s\n",
		status,
		shortCommit(rep.Source.BaseCommit),
		shortCommit(rep.Source.TargetCommit),
		strings.Join(rep.Gate.MatchedRules, ", "),
	)
}

func (a *Application) printUsage() {
	fmt.Fprint(a.Stderr, `skewsim Phase 1 commands:

  skewsim version
  skewsim config validate [--config PATH] [--json]
  skewsim gate [--config PATH] [--repo PATH] [--base REV] [--target worktree|REV] [--force] [--json]

Phase 1 does not execute the version-skew runtime matrix. A schema change
reports RUN_REQUIRED, not PASSED compatibility.
`)
}

func shortCommit(commit string) string {
	if len(commit) <= 12 {
		return commit
	}
	return commit[:12]
}

func errorText(err error) string {
	if err == nil {
		return ""
	}
	return sanitize.DefaultString(err.Error())
}

func isCancellation(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

func sanitizedFeatures(in []string) []string {
	value, _ := sanitize.List(in, sanitize.DefaultListLimit, sanitize.DefaultStringLimit)
	if value == nil {
		return []string{}
	}
	return value
}

func sanitizedList(in []string) []string {
	value, _ := sanitize.List(in, sanitize.DefaultListLimit, sanitize.DefaultStringLimit)
	return value
}

func writeJSONLine(out io.Writer, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return fmt.Errorf("encode JSON: %w", err)
	}
	data = append(data, '\n')
	if _, err := out.Write(data); err != nil {
		return fmt.Errorf("write JSON: %w", err)
	}
	return nil
}
