package gate_test

import (
	"testing"

	"github.com/deployskew/skewsim/internal/gate"
	"github.com/deployskew/skewsim/internal/source"
)

func changed(paths ...string) []source.ChangedFile {
	files := make([]source.ChangedFile, 0, len(paths))
	for _, path := range paths {
		files = append(files, source.ChangedFile{Status: "modified", Path: path})
	}
	return files
}

func TestDecideReturnsRunRequiredForMigrationChange(t *testing.T) {
	result := gate.Decide([]string{"db/migrations"}, changed("db/migrations/002.sql"))
	if result.Decision != gate.DecisionRunRequired {
		t.Fatalf("Decision = %q", result.Decision)
	}
	if len(result.Matched) != 1 || result.Matched[0] != "db/migrations" {
		t.Errorf("Matched = %v", result.Matched)
	}
	if result.Skip() {
		t.Error("Skip = true")
	}
}

func TestDecideSkipsCSSOnlyChange(t *testing.T) {
	result := gate.Decide([]string{"db/migrations"}, changed("src/app.css", "README.md"))
	if result.Decision != gate.DecisionSkip {
		t.Fatalf("Decision = %q", result.Decision)
	}
	if !result.Skip() {
		t.Error("Skip = false")
	}
}

func TestDecideMatchesNestedPaths(t *testing.T) {
	result := gate.Decide([]string{"db/migrations"}, changed("db/migrations/2026/003.sql"))
	if result.Decision != gate.DecisionRunRequired {
		t.Fatalf("Decision = %q", result.Decision)
	}
}

func TestDecideDoesNotMatchPartialPathPrefix(t *testing.T) {
	result := gate.Decide([]string{"db/migrations"}, changed("db/migrations-backup/003.sql"))
	if result.Decision != gate.DecisionSkip {
		t.Fatalf("Decision = %q, want skip", result.Decision)
	}
}
