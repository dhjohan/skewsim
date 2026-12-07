package app_test

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dhjohan/skewsim/internal/app"
	"github.com/dhjohan/skewsim/internal/run"
)

func newRepo(t *testing.T) string {
	t.Helper()

	repo := t.TempDir()
	runGit(t, repo, "init", "-q", "-b", "main")
	for _, config := range [][2]string{
		{"user.name", "skewsim test"},
		{"user.email", "skewsim@example.invalid"},
		{"core.autocrlf", "false"},
	} {
		runGit(t, repo, "config", config[0], config[1])
	}
	if err := os.MkdirAll(filepath.Join(repo, "db", "migrations"), 0o700); err != nil {
		t.Fatalf("create migration directory: %v", err)
	}
	if err := os.WriteFile(filepath.Join(repo, "db", "migrations", ".keep"), []byte(""), 0o600); err != nil {
		t.Fatalf("write migration placeholder: %v", err)
	}
	runGit(t, repo, "add", "-A")
	runGit(t, repo, "commit", "-q", "-m", "base")

	if err := os.WriteFile(filepath.Join(repo, ".skewsim.yaml"), []byte(`version: 1
base: HEAD
target: worktree
deployment:
  order: either
  rollback: true
stack:
  type: raw-sql
  migrationPaths:
    - db/migrations
runtime:
  postgresImage: postgres:16
`), 0o600); err != nil {
		t.Fatalf("write configuration: %v", err)
	}
	return repo
}

func runGit(t *testing.T, dir string, args ...string) {
	t.Helper()

	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
}

type gateOutput struct {
	code      int
	stdout    []byte
	stateRoot string
}

func runGate(t *testing.T, args ...string) gateOutput {
	t.Helper()

	var stdout, stderr bytes.Buffer
	stateRoot := t.TempDir()
	workRoot := t.TempDir()
	t.Cleanup(func() {
		removeAllWithRetry(t, stateRoot)
		removeAllWithRetry(t, workRoot)
	})
	application := &app.Application{
		Stdout:   &stdout,
		Stderr:   &stderr,
		RepoDir:  ".",
		StateDir: stateRoot,
		WorkDir:  workRoot,
	}
	code := application.Run(context.Background(), append([]string{"gate"}, args...))
	if stderr.Len() != 0 {
		t.Logf("stderr: %s", stderr.String())
	}
	return gateOutput{code: code, stdout: stdout.Bytes(), stateRoot: stateRoot}
}

func removeAllWithRetry(t *testing.T, path string) {
	t.Helper()
	var err error
	for range 10 {
		err = os.RemoveAll(path)
		if err == nil {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Errorf("remove %s: %v", path, err)
}

func decodeReport(t *testing.T, data []byte) map[string]any {
	t.Helper()

	var decoded map[string]any
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("decode report: %v\n%s", err, data)
	}
	return decoded
}

func TestGateSkipsWhenNoSchemaPathChanges(t *testing.T) {
	repo := newRepo(t)
	if err := os.WriteFile(filepath.Join(repo, "style.css"), []byte("body {}\n"), 0o600); err != nil {
		t.Fatalf("write css: %v", err)
	}

	result := runGate(t,
		"--config", filepath.Join(repo, ".skewsim.yaml"),
		"--repo", repo,
		"--base", "HEAD",
		"--json",
	)
	if result.code != app.ExitOK {
		t.Fatalf("exit code = %d, want %d\n%s", result.code, app.ExitOK, result.stdout)
	}

	report := decodeReport(t, result.stdout)
	if report["status"] != "SKIPPED" {
		t.Errorf("status = %v, want SKIPPED", report["status"])
	}
	if report["coverage"] != "tier-0-diff-gate" {
		t.Errorf("coverage = %v", report["coverage"])
	}

	runID, ok := report["runId"].(string)
	if !ok || runID == "" {
		t.Fatalf("report runId = %v", report["runId"])
	}
	leaseData, err := os.ReadFile(filepath.Join(result.stateRoot, runID, run.LeaseFileName))
	if err != nil {
		t.Fatalf("read terminal lease: %v", err)
	}
	var lease run.Lease
	if err := json.Unmarshal(leaseData, &lease); err != nil {
		t.Fatalf("decode terminal lease: %v", err)
	}
	if lease.State != run.LeaseCompleted {
		t.Errorf("lease state = %q, want completed", lease.State)
	}
	if lease.EndedAt == nil {
		t.Error("completed lease has no endedAt")
	}
}

func TestGateRequiresRuntimeForSchemaChange(t *testing.T) {
	repo := newRepo(t)
	if err := os.WriteFile(filepath.Join(repo, "db", "migrations", "002_add_table.sql"), []byte("CREATE TABLE example (id INT);\n"), 0o600); err != nil {
		t.Fatalf("write migration: %v", err)
	}

	result := runGate(t,
		"--config", filepath.Join(repo, ".skewsim.yaml"),
		"--repo", repo,
		"--base", "HEAD",
		"--json",
	)
	if result.code != app.ExitRunRequired {
		t.Fatalf("exit code = %d, want %d\n%s", result.code, app.ExitRunRequired, result.stdout)
	}

	report := decodeReport(t, result.stdout)
	if report["status"] != "INCONCLUSIVE" {
		t.Errorf("status = %v, want INCONCLUSIVE", report["status"])
	}
	if report["coverage"] != "tier-0-diff-gate" {
		t.Errorf("coverage = %v", report["coverage"])
	}
	if report["status"] == "PASS" {
		t.Error("Phase 1 schema-change report must not report PASS")
	}
}

func TestGateForceOverridesSkip(t *testing.T) {
	repo := newRepo(t)
	if err := os.WriteFile(filepath.Join(repo, "style.css"), []byte("body {}\n"), 0o600); err != nil {
		t.Fatalf("write css: %v", err)
	}

	result := runGate(t,
		"--config", filepath.Join(repo, ".skewsim.yaml"),
		"--repo", repo,
		"--base", "HEAD",
		"--force",
		"--json",
	)
	if result.code != app.ExitRunRequired {
		t.Fatalf("exit code = %d, want %d\n%s", result.code, app.ExitRunRequired, result.stdout)
	}
}

func TestVersionDisclosesPhase(t *testing.T) {
	var stdout, stderr bytes.Buffer
	application := &app.Application{Stdout: &stdout, Stderr: &stderr}
	if code := application.Run(context.Background(), []string{"version"}); code != app.ExitOK {
		t.Fatalf("version exit = %d, want 0\n%s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "phase-1") {
		t.Errorf("version output = %q", stdout.String())
	}
}

func TestConfigValidateParsesFlagsAfterSubcommand(t *testing.T) {
	repo := newRepo(t)
	configPath := filepath.Join(repo, ".skewsim.yaml")

	var stdout, stderr bytes.Buffer
	application := &app.Application{Stdout: &stdout, Stderr: &stderr}
	code := application.Run(context.Background(), []string{
		"config", "validate", "--config", configPath, "--json",
	})
	if code != app.ExitOK {
		t.Fatalf("config validate exit = %d, want %d\n%s", code, app.ExitOK, stderr.String())
	}
	if !strings.Contains(stdout.String(), `"status":"VALID"`) {
		t.Errorf("config validate output = %q", stdout.String())
	}

	stdout.Reset()
	stderr.Reset()
	badCode := application.Run(context.Background(), []string{"config", "--json"})
	if badCode != app.ExitError {
		t.Fatalf("config without subcommand exit = %d, want %d", badCode, app.ExitError)
	}
}
