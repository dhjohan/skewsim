package config_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/deployskew/skewsim/internal/config"
	"github.com/deployskew/skewsim/internal/domain"
)

func writeConfig(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "skewsim.yaml")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return path
}

func TestLoadValidRawSQLConfig(t *testing.T) {
	path := writeConfig(t, `
version: 1
base: origin/main
target: worktree
deployment:
  order: either
  rollback: true
stack:
  type: raw-sql
  migrationPaths:
    - db/migrations
runtime:
  postgresImage: postgres:16
`)

	cfg, err := config.Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Stack.Type != config.StackRawSQL {
		t.Errorf("Stack.Type = %q", cfg.Stack.Type)
	}
	if cfg.Deployment.Order != domain.DeploymentEither {
		t.Errorf("Deployment.Order = %q", cfg.Deployment.Order)
	}
	if len(cfg.SchemaRules()) != 1 || cfg.SchemaRules()[0] != "db/migrations" {
		t.Errorf("SchemaRules = %v", cfg.SchemaRules())
	}
}

func TestLoadRejectsUnknownField(t *testing.T) {
	path := writeConfig(t, `
version: 1
base: origin/main
unexpected: true
stack:
  type: raw-sql
  migrationPaths: [db/migrations]
runtime:
  postgresImage: postgres:16
`)

	_, err := config.Load(path)
	if err == nil {
		t.Fatal("expected unknown-field rejection")
	}
	if !strings.Contains(err.Error(), "unexpected") {
		t.Errorf("error = %v, want unknown field detail", err)
	}
}

func TestRejectsUnsafePaths(t *testing.T) {
	for _, path := range []string{"../outside", ".git/config", "*.sql", "./**"} {
		pathValue := filepath.ToSlash(path)
		cfgPath := writeConfig(t, `
version: 1
base: origin/main
stack:
  type: raw-sql
  migrationPaths: ["`+pathValue+`"]
runtime:
  postgresImage: postgres:16
`)
		if _, err := config.Load(cfgPath); err == nil {
			t.Errorf("path %q was accepted", path)
		}
	}
}

func TestRejectsUnsupportedStack(t *testing.T) {
	path := writeConfig(t, `
version: 1
base: origin/main
stack:
  type: prisma
  migrationPaths: [db/migrations]
runtime:
  postgresImage: postgres:16
`)
	if _, err := config.Load(path); err == nil {
		t.Fatal("expected unsupported stack rejection")
	}
}
