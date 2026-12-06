// Package config loads skewsim's strict YAML configuration.
//
// Unknown fields are rejected. A configuration value that has no behavior in
// the current release must not be silently accepted, because later silent
// changes are the easiest way to create a false compatibility verdict.
package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/deployskew/skewsim/internal/domain"
)

// SupportedVersion is the only accepted configuration schema version.
const SupportedVersion = 1

// Only StackRawSQL exists in Phase 1. Other adapters are out of scope until
// their behavior, drift detection, and tests exist.
const StackRawSQL = "raw-sql"

// TargetWorktree means the exact uncommitted working tree must be captured
// through a synthetic Git index.
const TargetWorktree = "worktree"

// Config is the parsed and validated representation of .skewsim.yaml.
type Config struct {
	Version    int              `yaml:"version"`
	Base       string           `yaml:"base"`
	Target     string           `yaml:"target"`
	Deployment DeploymentConfig `yaml:"deployment"`
	Stack      StackConfig      `yaml:"stack"`
	Gate       GateConfig       `yaml:"gate"`
	Runtime    RuntimeConfig    `yaml:"runtime"`
}

// DeploymentConfig defines the rollout contract.
type DeploymentConfig struct {
	Order    domain.DeploymentOrder `yaml:"order"`
	Rollback bool                   `yaml:"rollback"`
}

// StackConfig identifies the migration stack and its schema-relevant paths.
type StackConfig struct {
	Type           string   `yaml:"type"`
	MigrationPaths []string `yaml:"migrationPaths"`
}

// GateConfig holds explicitly configured conservative path rules.
type GateConfig struct {
	AdditionalPaths []string `yaml:"additionalPaths"`
}

// RuntimeConfig holds Phase 1 database image metadata. It is not used to start
// a database in Phase 1, but validating it now prevents silent misuse later.
type RuntimeConfig struct {
	PostgresImage string `yaml:"postgresImage"`
}

// Defaults returns a config with explicit conservative defaults.
func Defaults() Config {
	return Config{
		Version: SupportedVersion,
		Target:  TargetWorktree,
		Deployment: DeploymentConfig{
			Order:    domain.DeploymentEither,
			Rollback: true,
		},
		Runtime: RuntimeConfig{
			PostgresImage: "postgres:16",
		},
	}
}

// Load reads, decodes, validates, and returns a configuration file.
func Load(path string) (*Config, error) {
	if strings.TrimSpace(path) == "" {
		return nil, fmt.Errorf("configuration path is required")
	}
	if err := validateRevisionSelector(path); err != nil {
		return nil, fmt.Errorf("configuration path: %w", err)
	}

	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open configuration: %w", err)
	}
	defer file.Close()

	cfg := Defaults()
	decoder := yaml.NewDecoder(file)
	decoder.KnownFields(true)
	if err := decoder.Decode(&cfg); err != nil {
		return nil, fmt.Errorf("decode configuration: %w", err)
	}
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("invalid configuration: %w", err)
	}
	return &cfg, nil
}

// Validate enforces all currently meaningful configuration semantics.
func (c *Config) Validate() error {
	if c == nil {
		return fmt.Errorf("configuration is nil")
	}
	if c.Version != SupportedVersion {
		return fmt.Errorf("unsupported configuration version %d; expected %d", c.Version, SupportedVersion)
	}

	if strings.TrimSpace(c.Base) == "" {
		return fmt.Errorf("base revision is required")
	}
	if err := validateRevisionSelector(c.Base); err != nil {
		return fmt.Errorf("base revision: %w", err)
	}

	if strings.TrimSpace(c.Target) == "" {
		c.Target = TargetWorktree
	}
	if c.Target != TargetWorktree {
		if err := validateRevisionSelector(c.Target); err != nil {
			return fmt.Errorf("target revision: %w", err)
		}
	}

	if c.Deployment.Order == "" {
		c.Deployment.Order = domain.DeploymentEither
	}
	if err := (domain.RolloutPolicy{Order: c.Deployment.Order, Rollback: c.Deployment.Rollback}).Validate(); err != nil {
		return fmt.Errorf("deployment: %w", err)
	}

	if strings.TrimSpace(c.Stack.Type) == "" {
		c.Stack.Type = StackRawSQL
	}
	if c.Stack.Type != StackRawSQL {
		return fmt.Errorf("unsupported stack type %q; Phase 1 supports %q", c.Stack.Type, StackRawSQL)
	}
	if len(c.Stack.MigrationPaths) == 0 {
		return fmt.Errorf("stack.migrationPaths must contain at least one repository-relative path")
	}
	for i, path := range c.Stack.MigrationPaths {
		if err := validateSchemaPath(path); err != nil {
			return fmt.Errorf("stack.migrationPaths[%d]: %w", i, err)
		}
	}

	for i, path := range c.Gate.AdditionalPaths {
		if err := validateSchemaPath(path); err != nil {
			return fmt.Errorf("gate.additionalPaths[%d]: %w", i, err)
		}
	}

	if strings.TrimSpace(c.Runtime.PostgresImage) == "" {
		return fmt.Errorf("runtime.postgresImage is required")
	}
	if strings.ContainsAny(c.Runtime.PostgresImage, " \t\r\n") {
		return fmt.Errorf("runtime.postgresImage must not contain whitespace")
	}
	return nil
}

// SchemaRules returns every explicitly configured path rule. Migration paths
// and additional schema paths have identical matching semantics.
func (c *Config) SchemaRules() []string {
	if c == nil {
		return nil
	}
	rules := make([]string, 0, len(c.Stack.MigrationPaths)+len(c.Gate.AdditionalPaths))
	rules = append(rules, c.Stack.MigrationPaths...)
	rules = append(rules, c.Gate.AdditionalPaths...)
	return rules
}

// RolloutPolicy converts configuration into the domain rollout contract.
func (c *Config) RolloutPolicy() domain.RolloutPolicy {
	if c == nil {
		return domain.RolloutPolicy{Order: domain.DeploymentEither, Rollback: true}
	}
	return domain.RolloutPolicy{Order: c.Deployment.Order, Rollback: c.Deployment.Rollback}
}

func validateRevisionSelector(selector string) error {
	if selector == "" {
		return fmt.Errorf("must not be empty")
	}
	if strings.HasPrefix(selector, "-") {
		return fmt.Errorf("must not start with '-': %q", selector)
	}
	if strings.ContainsRune(selector, 0) {
		return fmt.Errorf("must not contain NUL bytes")
	}
	return nil
}

func validateSchemaPath(path string) error {
	if strings.TrimSpace(path) == "" {
		return fmt.Errorf("must not be empty")
	}
	if strings.ContainsRune(path, 0) {
		return fmt.Errorf("must not contain NUL bytes")
	}
	cleaned := strings.TrimSpace(path)
	normalized := filepath.ToSlash(cleaned)
	if filepath.IsAbs(normalized) || strings.HasPrefix(normalized, "/") {
		return fmt.Errorf("must be repository-relative: %q", path)
	}
	if strings.HasPrefix(normalized, "../") || normalized == ".." {
		return fmt.Errorf("must not escape the repository: %q", path)
	}
	if normalized == ".git" || strings.HasPrefix(normalized, ".git/") {
		return fmt.Errorf("must not reference .git: %q", path)
	}
	if normalized == "." {
		return fmt.Errorf("repository root is too broad: %q", path)
	}
	if strings.HasPrefix(normalized, "/") || strings.Contains(normalized, "\\") {
		return fmt.Errorf("must use repository-relative slash-separated paths: %q", path)
	}
	if strings.ContainsAny(normalized, "*?[") {
		return fmt.Errorf("must be an exact path; globs are not supported in Phase 1: %q", path)
	}
	return nil
}
