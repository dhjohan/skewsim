// Package sanitize bounds and normalizes potentially untrusted repository data
// before it is written to agent-facing reports.
package sanitize

import (
	"regexp"
	"strings"
	"unicode/utf8"
)

const (
	// DefaultStringLimit is deliberately conservative. It is enough to identify
	// a file, SQLSTATE, or migration without reproducing an entire stack trace.
	DefaultStringLimit = 512
	// DefaultPathLimit leaves room for deeply nested monorepo paths while still
	// bounding pathological inputs.
	DefaultPathLimit = 1024
	// DefaultListLimit prevents one failing suite from flooding a tool result.
	DefaultListLimit = 64
)

var (
	ansiPrefix = "\x1b"

	// CSI sequences cover SGR color and cursor movement, which are the most
	// common stack-trace and test-runner contamination.
	ansiCSI = regexp.MustCompile("\x1b\\[[0-9;?]*[ -/]*[@-~]")
)

// stripEscapeSequences removes complete CSI sequences before per-byte control
// filtering. Otherwise removing the ESC byte would leave the printable bracket
// parameters behind.
func stripEscapeSequences(in string) string {
	return ansiCSI.ReplaceAllString(in, "")
}

// String returns a bounded, control-character-free string. Invalid UTF-8 is
// replaced rather than emitted into JSON as escaped binary noise.
func String(in string, max int) string {
	if max <= 0 {
		return ""
	}
	if max > utf8.RuneCountInString(in) {
		return trimRunes(removeControlChars(in), max)
	}
	return trimRunes(removeControlChars(in), max)
}

// DefaultString applies the normal bound used for agent-facing text.
func DefaultString(in string) string {
	return String(in, DefaultStringLimit)
}

// Path returns a bounded path-like string suitable for reports.
func Path(in string) string {
	value := strings.ReplaceAll(in, "\\", "/")
	return String(value, DefaultPathLimit)
}

// List returns a bounded, normalized slice. The second return value reports
// whether items were omitted.
func List(in []string, maxItems, maxItemLen int) ([]string, bool) {
	if len(in) == 0 {
		return nil, false
	}
	limit := maxItems
	if limit <= 0 {
		limit = DefaultListLimit
	}
	itemLimit := maxItemLen
	if itemLimit <= 0 {
		itemLimit = DefaultStringLimit
	}

	out := make([]string, 0, min(limit, len(in)))
	for i, value := range in {
		if i >= limit {
			return out, true
		}
		out = append(out, String(value, itemLimit))
	}
	return out, false
}

func removeControlChars(in string) string {
	in = stripEscapeSequences(in)

	var b strings.Builder
	b.Grow(len(in))

	for _, r := range in {
		switch {
		case r == '\n' || r == '\t':
			b.WriteRune(r)
		case r == utf8.RuneError:
			b.WriteRune('�')
		case r < 0x20 || r == 0x7f:
			// Drop C0 controls and DEL. Agent-facing reports encode meaningful
			// text, not terminal formatting sequences.
		default:
			b.WriteRune(r)
		}
	}

	// Strip the ESC byte even if the following rune is not valid; this prevents
	// partial escape sequences from surviving normalization.
	return strings.ReplaceAll(b.String(), ansiPrefix, "")
}

func trimRunes(in string, max int) string {
	if utf8.RuneCountInString(in) <= max {
		return in
	}
	runes := []rune(in)
	if max <= 3 {
		return string(runes[:max])
	}
	return string(runes[:max-3]) + "..."
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}
