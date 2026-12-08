package run_test

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/dhjohan/skewsim/internal/run"
)

func TestWriteArtifactStoresArtifactPrivately(t *testing.T) {
	activeRun := newTestRun(t)
	data := []byte("diff --git a/plan.json b/plan.json\n")

	if err := activeRun.WriteArtifact("base-target.diff", data, 0o666); err != nil {
		t.Fatalf("WriteArtifact: %v", err)
	}

	path := filepath.Join(activeRun.StateDir(), "base-target.diff")
	stored, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read artifact: %v", err)
	}
	if string(stored) != string(data) {
		t.Errorf("artifact = %q, want %q", stored, data)
	}
	if filepath.Dir(path) != filepath.Clean(activeRun.StateDir()) {
		t.Errorf("artifact path %s is not a child of the state directory %s", path, activeRun.StateDir())
	}

	entries, err := os.ReadDir(activeRun.StateDir())
	if err != nil {
		t.Fatalf("read state directory: %v", err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".skewsim-") {
			t.Errorf("temporary artifact file left behind: %s", entry.Name())
		}
	}

	// Refreshing an artifact is a normal overwrite and stays private.
	if err := activeRun.WriteArtifact("base-target.diff", []byte("replacement"), 0o600); err != nil {
		t.Fatalf("WriteArtifact rewrite: %v", err)
	}
	stored, err = os.ReadFile(path)
	if err != nil {
		t.Fatalf("read rewritten artifact: %v", err)
	}
	if string(stored) != "replacement" {
		t.Errorf("rewritten artifact = %q, want replacement", stored)
	}
}

func TestWriteArtifactNarrowsPermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows does not expose POSIX file modes")
	}
	activeRun := newTestRun(t)
	for _, mode := range []fs.FileMode{0o777, 0o666, 0o640, 0o604, 0o400, 0o000} {
		name := fmt.Sprintf("artifact-%04o", mode.Perm())
		if err := activeRun.WriteArtifact(name, []byte("evidence"), mode); err != nil {
			t.Fatalf("WriteArtifact %s: %v", name, err)
		}
		info, err := os.Stat(filepath.Join(activeRun.StateDir(), name))
		if err != nil {
			t.Fatalf("stat %s: %v", name, err)
		}
		want := mode.Perm() & 0o700
		if want == 0 {
			want = 0o600
		}
		if got := info.Mode().Perm(); got != want {
			t.Errorf("artifact %s mode = %o, want at most %o", name, got, want)
		}
	}
}

func TestWriteArtifactRejectsUnsafeNames(t *testing.T) {
	activeRun := newTestRun(t)
	names := map[string]string{
		"empty":            "",
		"current dir":      ".",
		"parent dir":       "..",
		"forward slash":    "nested/artifact.bin",
		"backslash":        `nested\artifact.bin`,
		"posix absolute":   "/etc/passwd",
		"windows absolute": `C:\Windows\system32`,
		"nul byte":         "artifact\x00.bin",
		"escape":           "artifact\x1b[0m.bin",
		"delete":           "artifact\x7f.bin",
		"too long":         strings.Repeat("a", run.ArtifactNameRunes+1),
		"run record":       "run.json",
		"lease record":     run.LeaseFileName,
		"resource ledger":  run.ResourceLedgerFileName,
	}
	for name, value := range names {
		if err := activeRun.WriteArtifact(value, []byte("evidence"), 0o600); err == nil {
			t.Errorf("WriteArtifact accepted the %s name %q", name, value)
		}
	}
	if err := activeRun.WriteArtifact("artifact\xff.bin", []byte("evidence"), 0o600); err == nil {
		t.Error("WriteArtifact accepted an invalid UTF-8 name")
	}
}

func TestWriteArtifactRejectsOversizedData(t *testing.T) {
	activeRun := newTestRun(t)
	oversized := make([]byte, run.MaxArtifactBytes+1)

	if err := activeRun.WriteArtifact("huge.bin", oversized, 0o600); err == nil {
		t.Error("WriteArtifact accepted an oversized artifact")
	}
	if _, err := os.Stat(filepath.Join(activeRun.StateDir(), "huge.bin")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("oversized artifact left a file behind: %v", err)
	}
	if err := activeRun.WriteArtifact("small.bin", []byte("ok"), 0o600); err != nil {
		t.Fatalf("WriteArtifact within the bound: %v", err)
	}
}
