// Package gate implements Tier 0: a conservative local decision about whether
// schema drift may matter. It never claims runtime compatibility.
package gate

import (
	"path/filepath"
	"strings"

	"github.com/deployskew/skewsim/internal/source"
)

// Decision values are Phase 1 outcomes only.
const (
	DecisionRunRequired = "RUN_REQUIRED"
	DecisionSkip        = "SKIPPED_NO_SCHEMA_TOUCH"
)

// Result records the decision and the exact rules that produced it.
type Result struct {
	Decision string
	Matched  []string
	Reason   string
}

// Skip reports whether all later tiers can be conservatively bypassed.
func (r Result) Skip() bool { return r.Decision == DecisionSkip }

// Decide classifies changed files against exact repository-relative path
// rules. The rules must be paths, not globs; globs silently create
// under-classification when a maintainer adds a different file layout.
func Decide(rules []string, files []source.ChangedFile) Result {
	var matched []string
	seen := make(map[string]struct{}, len(rules))

	for _, file := range files {
		path := normalizePath(file.Path)
		if path == "" {
			continue
		}
		for _, rule := range rules {
			normalized := normalizePath(rule)
			if normalized == "" {
				continue
			}
			if !matches(normalized, path) {
				continue
			}
			if _, exists := seen[normalized]; !exists {
				seen[normalized] = struct{}{}
				matched = append(matched, normalized)
			}
		}
	}

	if len(matched) == 0 {
		return Result{
			Decision: DecisionSkip,
			Matched:  []string{},
			Reason:   "no configured schema-relevant path changed",
		}
	}
	return Result{
		Decision: DecisionRunRequired,
		Matched:  matched,
		Reason:   "one or more configured schema-relevant paths changed",
	}
}

func matches(rule, path string) bool {
	if rule == path {
		return true
	}
	prefix := strings.TrimSuffix(rule, "/") + "/"
	return strings.HasPrefix(path, prefix)
}

func normalizePath(path string) string {
	if strings.TrimSpace(path) == "" {
		return ""
	}
	return strings.TrimPrefix(filepath.ToSlash(path), "./")
}
