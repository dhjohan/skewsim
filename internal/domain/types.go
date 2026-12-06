// Package domain contains skewsim's stable implementation language.
//
// Types in this package are intentionally independent of Git, YAML, JSON, Git
// operations, and container execution. Later phases describe matrix cells,
// probes, and reports using these words rather than stage-specific words.
package domain

import "fmt"

// DeploymentOrder describes the rollout ordering a repository claims to
// support. It determines which matrix cells are required later.
type DeploymentOrder string

const (
	// DeploymentDatabaseFirst means migrations may be deployed before all old
	// application instances are removed.
	DeploymentDatabaseFirst DeploymentOrder = "database-first"
	// DeploymentApplicationFirst means application code may be deployed before
	// migrations are applied.
	DeploymentApplicationFirst DeploymentOrder = "application-first"
	// DeploymentEither means the repository claims support for both orders and
	// for rollback after migration.
	DeploymentEither DeploymentOrder = "either"
)

func (o DeploymentOrder) Valid() bool {
	switch o {
	case DeploymentDatabaseFirst, DeploymentApplicationFirst, DeploymentEither:
		return true
	default:
		return false
	}
}

// MatrixCell identifies one cell of the later version-skew runtime matrix.
type MatrixCell string

const (
	// CellBaseBase runs the base application against the base database.
	CellBaseBase MatrixCell = "base-application/base-database"
	// CellBaseTarget runs the base application against the target database.
	CellBaseTarget MatrixCell = "base-application/target-database"
	// CellTargetBase runs the target application against the base database.
	CellTargetBase MatrixCell = "target-application/base-database"
	// CellTargetTarget runs the target application against the target database.
	CellTargetTarget MatrixCell = "target-application/target-database"
)

func (c MatrixCell) Valid() bool {
	switch c {
	case CellBaseBase, CellBaseTarget, CellTargetBase, CellTargetTarget:
		return true
	default:
		return false
	}
}

// CellApplicability states whether a cell must be executed.
type CellApplicability string

const (
	// CellApplicable must be executed for a meaningful result.
	CellApplicable CellApplicability = "applicable"
	// CellNotApplicable is intentionally outside the supported rollout model.
	CellNotApplicable CellApplicability = "not-applicable"
)

// RolloutPolicy is the deployment contract supplied by configuration.
type RolloutPolicy struct {
	Order    DeploymentOrder
	Rollback bool
}

func (p RolloutPolicy) Validate() error {
	if !p.Order.Valid() {
		return fmt.Errorf("deployment order must be one of database-first, application-first, or either")
	}
	return nil
}

// CellRequirement describes why a matrix cell is or is not required.
type CellRequirement struct {
	Cell          MatrixCell
	Applicability CellApplicability
	Reason        string
}

// RequiredCells returns the matrix cells that must be executed for a policy.
//
// A cell marked not-applicable is deliberately not a successful cell. It is a
// cell the repository has declared it does not need to support.
func RequiredCells(policy RolloutPolicy) []CellRequirement {
	if err := policy.Validate(); err != nil {
		return nil
	}

	baseTarget := RollbackSupported(policy)
	targetBase := policy.Order == DeploymentApplicationFirst || policy.Order == DeploymentEither

	return []CellRequirement{
		{
			Cell:          CellBaseBase,
			Applicability: CellApplicable,
			Reason:        "control cell; required for every rollout policy",
		},
		{
			Cell:          CellTargetTarget,
			Applicability: CellApplicable,
			Reason:        "target cell; required for every rollout policy",
		},
		{
			Cell:          CellBaseTarget,
			Applicability: applicability(baseTarget),
			Reason:        "required when migrations may deploy before all base instances drain or when post-migration rollback is supported",
		},
		{
			Cell:          CellTargetBase,
			Applicability: applicability(targetBase),
			Reason:        "required when target application instances may observe the base database schema",
		},
	}
}

// RollbackSupported reports whether rollback from the target database schema to
// the base application must be verified.
func RollbackSupported(policy RolloutPolicy) bool {
	return policy.Order == DeploymentDatabaseFirst ||
		policy.Order == DeploymentEither ||
		policy.Rollback
}

func applicability(required bool) CellApplicability {
	if required {
		return CellApplicable
	}
	return CellNotApplicable
}
