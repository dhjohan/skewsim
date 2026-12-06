package domain_test

import (
	"slices"
	"testing"

	"github.com/deployskew/skewsim/internal/domain"
)

func cellRequirements(cells []domain.CellRequirement) map[domain.MatrixCell]domain.CellApplicability {
	out := make(map[domain.MatrixCell]domain.CellApplicability, len(cells))
	for _, cell := range cells {
		out[cell.Cell] = cell.Applicability
	}
	return out
}

func TestRequiredCellsForEitherOrder(t *testing.T) {
	cells := cellRequirements(domain.RequiredCells(domain.RolloutPolicy{
		Order:    domain.DeploymentEither,
		Rollback: true,
	}))

	if cells[domain.CellBaseBase] != domain.CellApplicable {
		t.Error("control cell must always be applicable")
	}
	if cells[domain.CellTargetTarget] != domain.CellApplicable {
		t.Error("target cell must always be applicable")
	}
	if cells[domain.CellBaseTarget] != domain.CellApplicable {
		t.Error("base/target cell must be applicable for either order")
	}
	if cells[domain.CellTargetBase] != domain.CellApplicable {
		t.Error("target/base cell must be applicable for either order")
	}
}

func TestRequiredCellsForApplicationFirst(t *testing.T) {
	cells := cellRequirements(domain.RequiredCells(domain.RolloutPolicy{
		Order:    domain.DeploymentApplicationFirst,
		Rollback: false,
	}))

	if cells[domain.CellBaseTarget] != domain.CellNotApplicable {
		t.Error("base/target cell must not be applicable without rollback")
	}
	if cells[domain.CellTargetBase] != domain.CellApplicable {
		t.Error("target/base cell must be applicable for application-first deployment")
	}
}

func TestRequiredCellsForRollbackOnly(t *testing.T) {
	cells := cellRequirements(domain.RequiredCells(domain.RolloutPolicy{
		Order:    domain.DeploymentApplicationFirst,
		Rollback: true,
	}))
	if cells[domain.CellBaseTarget] != domain.CellApplicable {
		t.Error("base/target cell must be applicable when post-migration rollback is supported")
	}
}

func TestCellValuesAreStable(t *testing.T) {
	want := []domain.MatrixCell{
		domain.CellBaseBase,
		domain.CellBaseTarget,
		domain.CellTargetBase,
		domain.CellTargetTarget,
	}
	got := []domain.MatrixCell{
		"base-application/base-database",
		"base-application/target-database",
		"target-application/base-database",
		"target-application/target-database",
	}
	if !slices.Equal(want, got) {
		t.Errorf("cell identifiers changed: got %v", got)
	}
}
