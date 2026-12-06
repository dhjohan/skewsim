package report_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	jsonschema "github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/deployskew/skewsim/internal/domain"
	"github.com/deployskew/skewsim/internal/report"
	"github.com/deployskew/skewsim/internal/sanitize"
)

func TestReportMatchesPublishedSchema(t *testing.T) {
	rep := report.New("run_schema_fixture", report.CoverageTier0Only)
	rep.Status = report.StatusInconclusive
	rep.AddMatrixContract(domain.RequiredCells(domain.RolloutPolicy{
		Order:    domain.DeploymentEither,
		Rollback: true,
	}))
	rep.Source.BaseCommit = "0123456789abcdef0123456789abcdef01234567"
	rep.Source.TargetCommit = "89abcdef0123456789abcdef0123456789abcdef"
	rep.Source.TargetTree = "abcdefabcdefabcdefabcdefabcdefabcdefabcd"
	rep.Source.DirtyTree = true
	rep.Gate.Decision = report.DecisionRunRequired
	rep.Gate.Skipped = false
	rep.Gate.FullRunRequired = true
	rep.Gate.MatchedRules = []string{"db/migrations"}
	rep.AddFinding(
		report.FindingSchemaTouched,
		report.SeverityBlocker,
		"Schema-relevant files changed.",
		"untrusted \x1b[31mvalue\x1b[0m",
		report.Evidence{Kind: "path", Value: "db/migrations/002.sql"},
	)
	rep.Finish([]string{"db/migrations/002.sql"}, []string{".env"})

	data, err := json.Marshal(rep)
	if err != nil {
		t.Fatalf("marshal report: %v", err)
	}

	if err := validateAgainstSchema(t, data); err != nil {
		t.Fatalf("report failed schema validation: %v", err)
	}
}

func TestReportDoesNotEmitUnboundedUntrustedOutput(t *testing.T) {
	rep := report.New("run_sanitization", report.CoverageTier0Only)
	huge := strings.Repeat("A", 4096)
	rep.AddFinding(report.FindingSchemaTouched, report.SeverityBlocker, "message", huge, report.Evidence{
		Kind:  "untrusted",
		Value: "\x1b[31m" + strings.Repeat("B", 4096),
	})
	rep.Finish(nil, nil)

	for _, finding := range rep.Findings {
		if len([]rune(finding.UntrustedMessage)) > sanitizeListLimit()+1 {
			t.Fatalf("untrusted message exceeded report bounds: %d runes", len([]rune(finding.UntrustedMessage)))
		}
	}
	for _, finding := range rep.Findings {
		for _, evidence := range finding.Evidence {
			if len([]rune(evidence.Value)) > sanitizeListLimit()+1 {
				t.Fatalf("evidence value exceeded report bounds: %d runes", len([]rune(evidence.Value)))
			}
		}
	}
}

func TestReportFinishNormalizesCollections(t *testing.T) {
	rep := report.New("run_collections", report.CoverageTier0Only)
	rep.Finish(nil, nil)

	if rep.Source.ChangedFiles == nil || len(rep.Source.ChangedFiles) != 0 {
		t.Errorf("ChangedFiles = %v, want empty non-nil slice", rep.Source.ChangedFiles)
	}
	if rep.Source.ExcludedFiles == nil || len(rep.Source.ExcludedFiles) != 0 {
		t.Errorf("ExcludedFiles = %v, want empty non-nil slice", rep.Source.ExcludedFiles)
	}
}

func validateAgainstSchema(t *testing.T, document []byte) error {
	t.Helper()

	schemaPath := filepath.Join("..", "..", "docs", "schemas", "report.schema.json")
	raw, err := os.ReadFile(schemaPath)
	if err != nil {
		return err
	}
	var schemaDoc any
	if err := json.Unmarshal(raw, &schemaDoc); err != nil {
		return err
	}

	compiler := jsonschema.NewCompiler()
	compiler.AddResource("file://docs/schemas/report.schema.json", schemaDoc)
	schema, err := compiler.Compile("file://docs/schemas/report.schema.json")
	if err != nil {
		return err
	}

	var parsed any
	if err := json.Unmarshal(document, &parsed); err != nil {
		return err
	}
	return schema.Validate(parsed)
}

func sanitizeListLimit() int {
	return sanitize.DefaultStringLimit
}
