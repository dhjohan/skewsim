package source

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func containsFile(files []ChangedFile, path string) bool {
	for _, file := range files {
		if file.Path == path {
			return true
		}
	}
	return false
}

func pathExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func TestCaptureDirtyTreeDoesNotMutateCallerRepository(t *testing.T) {
	repo := newTestRepo(t)
	writeFile(t, repo, "tracked.txt", "old\n")
	writeFile(t, repo, "db/migrations/001.sql", "CREATE TABLE base (id INT);\n")
	writeFile(t, repo, ".gitattributes", "export-ignore-content export-ignore\n")
	writeFile(t, repo, "export-ignore-content", "must survive archive\n")
	writeFile(t, repo, ".gitignore", "ignored.log\n")
	commitAll(t, repo, "base")
	baseCommit := runGit(t, repo, "rev-parse", "HEAD")

	// Represent staged, unstaged, untracked, deleted, and ignored changes.
	writeFile(t, repo, "tracked.txt", "staged\n")
	runGit(t, repo, "add", "tracked.txt")
	writeFile(t, repo, "tracked.txt", "unstaged\n")
	writeFile(t, repo, "untracked.txt", "untracked\n")
	writeFile(t, repo, "db/migrations/002.sql", "CREATE TABLE target (id INT);\n")
	writeFile(t, repo, "ignored.log", "ignored\n")
	if err := os.Remove(filepath.Join(repo, "export-ignore-content")); err != nil {
		t.Fatalf("remove tracked file: %v", err)
	}
	before := statusFingerprint(t, repo)

	snapshot, err := Capture(t.Context(), Options{
		RepoDir:        repo,
		BaseSelector:   baseCommit,
		TargetSelector: TargetWorktree,
		WorkDir:        t.TempDir(),
	})
	if err != nil {
		t.Fatalf("Capture: %v", err)
	}
	defer snapshot.Close()

	if snapshot.BaseCommit != baseCommit {
		t.Fatalf("BaseCommit = %q, want %q", snapshot.BaseCommit, baseCommit)
	}
	if snapshot.TargetTree == "" || !snapshot.DirtyTree {
		t.Fatalf("expected synthetic dirty tree, got %q dirty=%v", snapshot.TargetTree, snapshot.DirtyTree)
	}
	if snapshot.BaseDir == "" || snapshot.TargetDir == "" {
		t.Fatal("snapshot did not materialize source directories")
	}

	if !containsFile(snapshot.ChangedFiles, "tracked.txt") {
		t.Error("changed files omitted tracked.txt")
	}
	if !containsFile(snapshot.ChangedFiles, "untracked.txt") {
		t.Error("changed files omitted untracked.txt")
	}
	if !containsFile(snapshot.ChangedFiles, "db/migrations/002.sql") {
		t.Error("changed files omitted untracked migration")
	}
	if !containsFile(snapshot.ChangedFiles, "export-ignore-content") {
		t.Error("changed files omitted deletion")
	}
	for _, file := range snapshot.ChangedFiles {
		if file.Path == "ignored.log" {
			t.Error("ignored file appeared in diff; .gitignore was not honored")
		}
	}

	targetTracked := filepath.Join(snapshot.TargetDir, "tracked.txt")
	data, err := os.ReadFile(targetTracked)
	if err != nil {
		t.Fatalf("read materialized tracked file: %v", err)
	}
	if string(data) != "unstaged\n" {
		t.Errorf("materialized tracked.txt = %q, want latest working-tree bytes", string(data))
	}
	if !pathExists(filepath.Join(snapshot.TargetDir, "untracked.txt")) {
		t.Error("materialized target omitted untracked file")
	}
	if !pathExists(filepath.Join(snapshot.BaseDir, "export-ignore-content")) {
		t.Error("git archive semantics would have omitted export-ignored base file")
	}
	if pathExists(filepath.Join(snapshot.TargetDir, "ignored.log")) {
		t.Error("ignored file was materialized into target snapshot")
	}

	after := statusFingerprint(t, repo)
	if before != after {
		t.Errorf("caller Git status changed:\nbefore=%q\nafter=%q", before, after)
	}
}

func TestCaptureExcludesTrackedCredentialFiles(t *testing.T) {
	repo := newTestRepo(t)
	writeFile(t, repo, ".env", "DATABASE_URL=postgres://secret\n")
	writeFile(t, repo, "db/migrations/001.sql", "SELECT 1;\n")
	commitAll(t, repo, "base")
	baseCommit := runGit(t, repo, "rev-parse", "HEAD")

	snapshot, err := Capture(t.Context(), Options{
		RepoDir:        repo,
		BaseSelector:   baseCommit,
		TargetSelector: TargetWorktree,
		WorkDir:        t.TempDir(),
	})
	if err != nil {
		t.Fatalf("Capture: %v", err)
	}
	defer snapshot.Close()

	if pathExists(filepath.Join(snapshot.TargetDir, ".env")) {
		t.Error("tracked .env was not excluded from materialized target")
	}
	found := false
	for _, excluded := range snapshot.ExcludedFiles {
		if excluded == ".env" {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("ExcludedFiles = %v, want .env", snapshot.ExcludedFiles)
	}
}

func TestCaptureRejectsSubmodules(t *testing.T) {
	repo := newTestRepo(t)
	writeFile(t, repo, "db/migrations/001.sql", "SELECT 1;\n")
	commitAll(t, repo, "base")
	writeFile(t, repo, ".gitmodules", "[submodule \"nested\"]\n\tpath = nested\n\turl = https://example.invalid/nested.git\n")
	baseCommit := runGit(t, repo, "rev-parse", "HEAD")

	_, err := Capture(t.Context(), Options{
		RepoDir:        repo,
		BaseSelector:   baseCommit,
		TargetSelector: TargetWorktree,
		WorkDir:        t.TempDir(),
	})
	var unsupported *UnsupportedError
	if !errors.As(err, &unsupported) {
		t.Fatalf("Capture error = %v, want UnsupportedError", err)
	}
	if len(unsupported.Features) == 0 {
		t.Error("UnsupportedError has no features")
	}
}

func TestCaptureTargetCommitWithoutDirtyTree(t *testing.T) {
	repo := newTestRepo(t)
	writeFile(t, repo, "db/migrations/001.sql", "SELECT 1;\n")
	commitAll(t, repo, "base")
	baseCommit := runGit(t, repo, "rev-parse", "HEAD")
	writeFile(t, repo, "tracked.txt", "changed\n")
	commitAll(t, repo, "target")

	snapshot, err := Capture(t.Context(), Options{
		RepoDir:        repo,
		BaseSelector:   baseCommit,
		TargetSelector: "HEAD",
		WorkDir:        t.TempDir(),
	})
	if err != nil {
		t.Fatalf("Capture: %v", err)
	}
	defer snapshot.Close()

	if snapshot.DirtyTree {
		t.Error("DirtyTree = true for a committed target selector")
	}
	if !containsFile(snapshot.ChangedFiles, "tracked.txt") {
		t.Errorf("changed files = %+v, want tracked.txt", snapshot.ChangedFiles)
	}
}
