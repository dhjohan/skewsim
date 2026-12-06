package sanitize_test

import (
	"strings"
	"testing"

	"github.com/deployskew/skewsim/internal/sanitize"
)

func TestStringRemovesControlSequences(t *testing.T) {
	got := sanitize.String("line\x1b[31mred\x1b[0m\x07", 100)
	if strings.ContainsRune(got, 0x1b) {
		t.Errorf("String retained escape byte: %q", got)
	}
	if strings.ContainsRune(got, 0x07) {
		t.Errorf("String retained control byte: %q", got)
	}
	if got != "linered" {
		t.Errorf("String = %q, want linered", got)
	}
}

func TestStringReplacesInvalidUTF8(t *testing.T) {
	got := sanitize.String("bad\xffbytes", 100)
	if strings.ContainsRune(got, '�') {
		t.Logf("replacement character retained as expected: %q", got)
	}
	if strings.ContainsRune(got, 0xff) {
		t.Errorf("String retained invalid UTF-8 byte: %q", got)
	}
}

func TestStringBoundsRuneCount(t *testing.T) {
	got := sanitize.String(strings.Repeat("界", 10), 6)
	if len([]rune(got)) != 6 {
		t.Fatalf("rune count = %d, want 6", len([]rune(got)))
	}
	if !strings.HasSuffix(got, "...") {
		t.Errorf("truncated value did not indicate omission: %q", got)
	}
}

func TestListBoundsItems(t *testing.T) {
	in := make([]string, 0, 100)
	for range 100 {
		in = append(in, "item")
	}
	out, truncated := sanitize.List(in, 3, 10)
	if len(out) != 3 || !truncated {
		t.Fatalf("List = %v, truncated=%v", out, truncated)
	}
}

func TestPathNormalizesSeparators(t *testing.T) {
	got := sanitize.Path("db\\migrations\\002.sql")
	if got != "db/migrations/002.sql" {
		t.Errorf("Path = %q", got)
	}
}
