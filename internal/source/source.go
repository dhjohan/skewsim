// Package source captures immutable Git revisions and uncommitted working
// trees without mutating the caller's repository.
//
// The central invariant is strong: an invocation may read the repository and
// write only to its run work directory. It must never run user-facing state
// transitions such as checkout, stash, reset, worktree, gc, or update-ref.
package source

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// TargetWorktree means "capture my current dirty tree, including uncommitted
// edits." Any other non-empty selector is treated as a Git revision.
const TargetWorktree = "worktree"

// ChangedFile is one diff record. Status values are deliberately stable and
// coarse: added, modified, deleted, or unknown/unmerged.
type ChangedFile struct {
	Status string
	Path   string
}

// UnsupportedError means the repository cannot be inspected safely with the
// current Phase 1 guarantees. It never means a compatibility failure.
type UnsupportedError struct {
	Features []string
}

func (e *UnsupportedError) Error() string {
	if len(e.Features) == 0 {
		return "unsupported repository feature"
	}
	return fmt.Sprintf("unsupported repository features: %s", strings.Join(e.Features, ", "))
}

// Snapshot identifies exact source revisions and materialized read-only trees.
type Snapshot struct {
	Repository     string
	BaseSelector   string
	BaseCommit     string
	TargetSelector string
	TargetCommit   string
	TargetTree     string
	BaseTree       string
	DirtyTree      bool

	BaseDir   string
	TargetDir string

	ChangedFiles  []ChangedFile
	ExcludedFiles []string
	Unsupported   []string

	cleanup func() error
}

// Close removes snapshot directories. It is idempotent.
func (s *Snapshot) Close() error {
	if s.cleanup == nil {
		return nil
	}
	err := s.cleanup()
	s.cleanup = nil
	return err
}

// Options configures one source capture.
type Options struct {
	RepoDir        string
	BaseSelector   string
	TargetSelector string
	WorkDir        string
}

// Capture validates repository capabilities, captures the requested base and
// target state, materializes both, and records the exact diff between them.
func Capture(ctx context.Context, opts Options) (*Snapshot, error) {
	if ctx == nil {
		return nil, errors.New("nil context")
	}
	if strings.TrimSpace(opts.BaseSelector) == "" {
		return nil, errors.New("base selector is required")
	}
	targetSelector := strings.TrimSpace(opts.TargetSelector)
	if targetSelector == "" {
		targetSelector = TargetWorktree
	}
	if err := validateSelector(opts.BaseSelector); err != nil {
		return nil, fmt.Errorf("base selector: %w", err)
	}
	if targetSelector != TargetWorktree {
		if err := validateSelector(targetSelector); err != nil {
			return nil, fmt.Errorf("target selector: %w", err)
		}
	}

	repoDir := strings.TrimSpace(opts.RepoDir)
	if repoDir == "" {
		repoDir = "."
	}
	absRepo, err := filepath.Abs(repoDir)
	if err != nil {
		return nil, fmt.Errorf("resolve repository path: %w", err)
	}
	absRepo = filepath.Clean(absRepo)

	git, repoRoot, err := newGit(ctx, absRepo)
	if err != nil {
		return nil, err
	}

	if err := git.detectUnsupported(ctx); err != nil {
		return nil, err
	}

	workDir := strings.TrimSpace(opts.WorkDir)
	if workDir == "" {
		temp, err := os.MkdirTemp("", "skewsim-source-")
		if err != nil {
			return nil, fmt.Errorf("create source work directory: %w", err)
		}
		workDir = temp
	}
	if err := os.MkdirAll(workDir, 0o700); err != nil {
		return nil, fmt.Errorf("create source work directory: %w", err)
	}

	snapshot := &Snapshot{
		Repository:     repoRoot,
		BaseSelector:   opts.BaseSelector,
		TargetSelector: targetSelector,
		cleanup:        func() error { return os.RemoveAll(workDir) },
	}

	baseCommit, err := git.resolveRevision(ctx, opts.BaseSelector)
	if err != nil {
		snapshot.Close()
		return nil, fmt.Errorf("resolve base revision: %w", err)
	}
	snapshot.BaseCommit = baseCommit

	targetCommit := ""
	targetTree := ""
	dirty := false

	if targetSelector == TargetWorktree {
		targetCommit, err = git.resolveRevision(ctx, "HEAD")
		if err != nil {
			snapshot.Close()
			return nil, fmt.Errorf("resolve target HEAD: %w", err)
		}
		capturedTree, err := git.captureDirtyTree(ctx, filepath.Join(workDir, "capture.index"))
		if err != nil {
			snapshot.Close()
			return nil, fmt.Errorf("capture dirty tree: %w", err)
		}
		targetTree = capturedTree
		dirty = true
	} else {
		targetCommit, err = git.resolveRevision(ctx, targetSelector)
		if err != nil {
			snapshot.Close()
			return nil, fmt.Errorf("resolve target revision: %w", err)
		}
		targetTree, err = git.resolveTree(ctx, targetCommit)
		if err != nil {
			snapshot.Close()
			return nil, fmt.Errorf("resolve target tree: %w", err)
		}
	}
	snapshot.TargetCommit = targetCommit
	snapshot.TargetTree = targetTree
	snapshot.DirtyTree = dirty

	baseTree, err := git.resolveTree(ctx, baseCommit)
	if err != nil {
		snapshot.Close()
		return nil, fmt.Errorf("resolve base tree: %w", err)
	}
	snapshot.BaseTree = baseTree

	// Materialize base before checking gitlinks so an unsupported submodule is
	// detected before any checkout operation.
	if err := git.checkTree(ctx, baseTree); err != nil {
		snapshot.Close()
		return nil, err
	}
	baseDir := filepath.Join(workDir, "base")
	if err := git.materializeTree(ctx, baseTree, baseDir, filepath.Join(workDir, "base.index")); err != nil {
		snapshot.Close()
		return nil, fmt.Errorf("materialize base: %w", err)
	}
	snapshot.BaseDir = baseDir

	if err := git.checkTree(ctx, targetTree); err != nil {
		snapshot.Close()
		return nil, err
	}
	targetDir := filepath.Join(workDir, "target")
	if err := git.materializeTree(ctx, targetTree, targetDir, filepath.Join(workDir, "target.index")); err != nil {
		snapshot.Close()
		return nil, fmt.Errorf("materialize target: %w", err)
	}
	snapshot.TargetDir = targetDir

	if err := sanitizeSnapshots([]string{snapshot.BaseDir, snapshot.TargetDir}, &snapshot.ExcludedFiles); err != nil {
		snapshot.Close()
		return nil, fmt.Errorf("sanitize snapshots: %w", err)
	}

	changed, err := git.changedFiles(ctx, baseCommit, targetTree)
	if err != nil {
		snapshot.Close()
		return nil, fmt.Errorf("diff source revisions: %w", err)
	}
	snapshot.ChangedFiles = changed

	return snapshot, nil
}

func validateSelector(selector string) error {
	if selector == "" {
		return errors.New("must not be empty")
	}
	if strings.HasPrefix(selector, "-") {
		return fmt.Errorf("must not start with '-': %q", selector)
	}
	if strings.ContainsRune(selector, 0) {
		return errors.New("must not contain NUL bytes")
	}
	return nil
}

type gitRunner struct {
	repoDir string
	index   string
}

func newGit(ctx context.Context, repoDir string) (*gitRunner, string, error) {
	if ctx == nil {
		return nil, "", errors.New("nil context")
	}
	probe := &gitRunner{repoDir: repoDir}
	rootOut, err := probe.run(ctx, "rev-parse", "--show-toplevel")
	if err != nil {
		return nil, "", fmt.Errorf("not a Git repository: %w", err)
	}
	root := strings.TrimSpace(string(rootOut))
	if root == "" {
		return nil, "", errors.New("repository root is empty")
	}
	return probe, filepath.Clean(root), nil
}

func (g *gitRunner) env() []string {
	// These values prevent hangs and background index writes during capture.
	env := append(os.Environ(),
		"GIT_TERMINAL_PROMPT=0",
		"GIT_PAGER=cat",
		"PAGER=cat",
		"GIT_OPTIONAL_LOCKS=0",
	)
	if g.index != "" {
		env = append(env, "GIT_INDEX_FILE="+g.index)
	}
	return env
}

func (g *gitRunner) run(ctx context.Context, args ...string) ([]byte, error) {
	if ctx == nil {
		return nil, errors.New("nil context")
	}
	fullArgs := append([]string{"--no-pager"}, args...)
	//nolint:gosec // Arguments are validated by caller and never interpolated
	// into a shell.
	cmd := exec.CommandContext(ctx, "git", fullArgs...)
	cmd.Dir = g.repoDir
	cmd.Env = g.env()
	out, err := cmd.Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return nil, fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, limitedStderr(exitErr.Stderr))
		}
		return nil, fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return out, nil
}

func limitedStderr(stderr []byte) string {
	trimmed := strings.TrimSpace(string(stderr))
	if len(trimmed) > 500 {
		return trimmed[:500] + "..."
	}
	return trimmed
}

func (g *gitRunner) runWithIndex(ctx context.Context, index string, args ...string) ([]byte, error) {
	previous := g.index
	g.index = index
	out, err := g.run(ctx, args...)
	g.index = previous
	return out, err
}

func (g *gitRunner) resolveRevision(ctx context.Context, selector string) (string, error) {
	out, err := g.run(ctx, "rev-parse", "--verify", "--end-of-options", selector+"^{commit}")
	if err != nil {
		return "", err
	}
	commit := strings.TrimSpace(string(out))
	if commit == "" {
		return "", errors.New("empty revision")
	}
	return commit, nil
}

func (g *gitRunner) resolveTree(ctx context.Context, revision string) (string, error) {
	out, err := g.run(ctx, "rev-parse", "--verify", "--end-of-options", revision+"^{tree}")
	if err != nil {
		return "", err
	}
	tree := strings.TrimSpace(string(out))
	if tree == "" {
		return "", errors.New("empty tree")
	}
	return tree, nil
}

func (g *gitRunner) absoluteGitDir(ctx context.Context) (string, error) {
	out, err := g.run(ctx, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return "", err
	}
	dir := strings.TrimSpace(string(out))
	if dir == "" {
		return "", errors.New("empty Git directory")
	}
	return filepath.Clean(dir), nil
}

func (g *gitRunner) captureDirtyTree(ctx context.Context, indexPath string) (string, error) {
	gitDir, err := g.absoluteGitDir(ctx)
	if err != nil {
		return "", err
	}

	indexBytes, err := os.ReadFile(filepath.Join(gitDir, "index"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("read caller index: %w", err)
	}
	if err := os.WriteFile(indexPath, indexBytes, 0o600); err != nil {
		return "", fmt.Errorf("create temporary index: %w", err)
	}

	// --no-optional-locks plus GIT_OPTIONAL_LOCKS=0 prevents this invocation
	// from refreshing persistent index state as a side effect.
	if _, err := g.runWithIndex(ctx, indexPath,
		"-c", "core.fsmonitor=false",
		"-c", "core.untrackedCache=false",
		"add", "--all", "--",
	); err != nil {
		return "", err
	}

	treeOut, err := g.runWithIndex(ctx, indexPath, "write-tree")
	if err != nil {
		return "", err
	}
	tree := strings.TrimSpace(string(treeOut))
	if tree == "" {
		return "", errors.New("git returned an empty dirty tree")
	}
	return tree, nil
}

func (g *gitRunner) materializeTree(ctx context.Context, tree, destination, indexPath string) error {
	if err := os.MkdirAll(destination, 0o700); err != nil {
		return fmt.Errorf("create snapshot directory: %w", err)
	}
	if err := os.WriteFile(indexPath, nil, 0o600); err != nil {
		return fmt.Errorf("create snapshot index: %w", err)
	}

	// checkout-index is used intentionally instead of git archive so that
	// .gitattributes export-ignore cannot silently remove a file the tests
	// need. Disabling autocrlf keeps the snapshot byte-stable across hosts.
	if _, err := g.runWithIndex(ctx, indexPath,
		"-c", "core.autocrlf=false",
		"read-tree", tree,
	); err != nil {
		return err
	}

	prefix := filepath.ToSlash(destination)
	if !strings.HasSuffix(prefix, "/") {
		prefix += "/"
	}
	if _, err := g.runWithIndex(ctx, indexPath,
		"-c", "core.autocrlf=false",
		"checkout-index", "--all", "--force", "--prefix="+prefix,
	); err != nil {
		return err
	}
	return nil
}

func (g *gitRunner) checkTree(ctx context.Context, tree string) error {
	out, err := g.run(ctx, "ls-tree", "-r", "-z", tree)
	if err != nil {
		return err
	}
	for _, entry := range strings.Split(string(out), "\x00") {
		if entry == "" {
			continue
		}
		meta := strings.SplitN(entry, "\t", 2)
		if len(meta) != 2 {
			continue
		}
		fields := strings.Fields(meta[0])
		if len(fields) == 0 {
			continue
		}
		mode := fields[0]
		if mode == "160000" {
			return &UnsupportedError{Features: []string{"submodule gitlink " + meta[1]}}
		}
	}
	return nil
}

func (g *gitRunner) changedFiles(ctx context.Context, baseCommit, targetTree string) ([]ChangedFile, error) {
	out, err := g.run(ctx,
		"diff",
		"--no-ext-diff",
		"--no-renames",
		"--name-status",
		"-z",
		baseCommit,
		targetTree,
	)
	if err != nil {
		return nil, err
	}

	tokens := strings.Split(string(out), "\x00")
	files := make([]ChangedFile, 0, len(tokens)/2)
	for i := 0; i+1 < len(tokens); i += 2 {
		status := tokens[i]
		path := tokens[i+1]
		if path == "" {
			continue
		}
		files = append(files, ChangedFile{
			Status: normalizeStatus(status),
			Path:   path,
		})
	}
	return files, nil
}

func normalizeStatus(status string) string {
	if status == "" {
		return "unknown"
	}
	switch status[0] {
	case 'A':
		return "added"
	case 'M':
		return "modified"
	case 'D':
		return "deleted"
	case 'T':
		return "type-changed"
	case 'U':
		return "unmerged"
	default:
		return "unknown"
	}
}

func (g *gitRunner) detectUnsupported(ctx context.Context) error {
	unsupported := []string{}

	// Submodules can contain another repository and cannot be materialized
	// faithfully with checkout-index in Phase 1.
	if _, err := os.Stat(filepath.Join(g.repoDir, ".gitmodules")); err == nil {
		unsupported = append(unsupported, "submodule configuration (.gitmodules)")
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("check submodule configuration: %w", err)
	}

	lfsFiles, err := findAttributeFiles(g.repoDir)
	if err != nil {
		return fmt.Errorf("find attribute files: %w", err)
	}
	for _, path := range lfsFiles {
		driver, ok, err := activeFilter(path)
		if err != nil {
			return fmt.Errorf("read %s: %w", path, err)
		}
		if ok {
			unsupported = append(unsupported, fmt.Sprintf("Git filter attribute %q in %s", driver, filepath.ToSlash(path)))
		}
	}
	if len(unsupported) > 0 {
		return &UnsupportedError{Features: unsupported}
	}
	return nil
}

func findAttributeFiles(repo string) ([]string, error) {
	var files []string
	err := filepath.WalkDir(repo, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			if path == repo && errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
		if path == repo {
			return nil
		}
		if entry.IsDir() {
			if entry.Name() == ".git" || entry.Name() == "node_modules" {
				return filepath.SkipDir
			}
			return nil
		}
		if entry.Name() == ".gitattributes" {
			files = append(files, path)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return files, nil
}

func activeFilter(path string) (string, bool, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", false, err
	}
	for _, raw := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		for i := 0; i+1 < len(fields); i++ {
			if fields[i] == "filter" && fields[i+1] != "" && fields[i+1] != "unspecified" {
				return fields[i+1], true, nil
			}
		}
	}
	return "", false, nil
}

func sanitizeSnapshots(dirs []string, excluded *[]string) error {
	for _, dir := range dirs {
		if dir == "" {
			continue
		}
		found, err := scrubCredentialFiles(dir)
		if err != nil {
			return err
		}
		*excluded = append(*excluded, found...)
	}
	return nil
}

var credentialPatterns = []string{
	".env",
	".env.*",
	"*.pem",
	"*.key",
	"*.pfx",
	"*.p12",
	"id_rsa",
	"id_ed25519",
	".netrc",
	".npmrc",
	".pypirc",
	".git-credentials",
}

func scrubCredentialFiles(root string) ([]string, error) {
	var removed []string
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry == nil {
			return nil
		}
		base := entry.Name()
		for _, pattern := range credentialPatterns {
			matched, matchErr := filepath.Match(pattern, base)
			if matchErr != nil {
				return fmt.Errorf("invalid credential pattern %q: %w", pattern, matchErr)
			}
			if !matched {
				continue
			}
			rel, relErr := filepath.Rel(root, path)
			if relErr != nil {
				return relErr
			}
			if err := os.RemoveAll(path); err != nil {
				return fmt.Errorf("remove credential file %s: %w", filepath.ToSlash(rel), err)
			}
			removed = append(removed, filepath.ToSlash(rel))
			if entry.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return removed, nil
}
