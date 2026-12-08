# skewsim — Phase 1

Cross-Commit Rolling-Deploy Version-Skew Simulator.

The CLI currently implements **Phase 1: contracts, zero-destructive Git
snapshots, and the Tier 0 diff gate**. Phase 2 also has internal hardened
sandbox policy, controlled execution, and per-run PostgreSQL service
foundations. They are **not** wired into the CLI to execute repository code,
Docker, PostgreSQL, migrations, or the version-skew runtime matrix yet.

A schema-relevant change produces `RUN_REQUIRED`, never `PASS`.

## Why Phase 1 exists

A runtime skew matrix is only trustworthy if two foundations are correct first:

1. The exact uncommitted target state is captured without mutating the caller's
   repository.
2. A schema-only gate distinguishes "nothing relevant changed" from "runtime
   verification is required" without guessing.

Most false compatibility verdicts come from violating one of those two
foundations.

## Commands

Build:

```bash
go build ./cmd/skewsim
```

Validate configuration:

```bash
./skewsim config validate --config .skewsim.yaml
./skewsim config validate --config .skewsim.yaml --json
```

Run the Tier 0 gate:

```bash
./skewsim gate \
  --config .skewsim.yaml \
  --base origin/main \
  --target worktree \
  --json
```

`--target` accepts either `worktree` or a Git revision.

## Exit codes

| Code | Meaning |
|---:|---|
| `0` | Success. No schema-relevant change was detected. |
| `10` | `RUN_REQUIRED`. Runtime tiers must run before any compatibility claim. |
| `20` | `INCONCLUSIVE`. The repository could not be classified safely. |
| `30` | `ERROR`. An operational or safety failure occurred. |
| `40` | `CANCELLED`. Execution was interrupted. |

Phase 1 deliberately does not return a code meaning "compatibility passed".

## Configuration

Phase 1 configuration is strict: unknown fields are rejected, and values with no
implemented behavior are not silently accepted.

```yaml
version: 1
base: origin/main
target: worktree

deployment:
  order: either      # database-first | application-first | either
  rollback: true

stack:
  type: raw-sql
  migrationPaths:
    - db/migrations

gate:
  additionalPaths:
    - db/schema
    - db/procedures

runtime:
  postgresImage: postgres:16
```

### Paths

`migrationPaths` and `gate.additionalPaths` must be:

- Repository-relative.
- Slash-separated.
- Exact paths, not globs.
- Not under `.git`.
- Not `.` or `..`.

Globs are rejected because they create false skips when maintainers add a new
migration layout.

### Deployment policy

The policy defines the later matrix contract:

- Base app + base DB: always required.
- Target app + target DB: always required.
- Base app + target DB: required for database-first deployment or post-migration rollback.
- Target app + base DB: required for application-first deployment.

Inapplicable cells are reported as `not-applicable`, never as passing cells.

## Zero-destructive source capture

For `--target worktree`, skewsim:

1. Resolves the base commit locally.
2. Creates a private temporary `GIT_INDEX_FILE`.
3. Copies the caller's index into that temporary index.
4. Runs `git add --all` against only the temporary index.
5. Runs `git write-tree` to produce an immutable synthetic tree ID.
6. Materializes base and target with `git read-tree` and `git checkout-index`.

It intentionally does **not**:

- Check out the caller's working tree.
- Stash changes.
- Create Git worktrees.
- Update refs.
- Run `git reset`, `gc`, or destructive repository maintenance.
- Use `git archive`, which would honor `export-ignore` and silently remove files.

The generated report records the exact base commit, target commit, and synthetic
target tree.

## Snapshot sanitization

Before any later phase can execute repository code, materialized snapshots are
scrubbed of credential-shaped files, including `.env`, private keys, package
manager credentials, and Git credential helpers.

Excluded files are reported by relative path. Files are not interpreted,
executed, or echoed.

## Unsupported repositories

Phase 1 returns `INCONCLUSIVE` rather than guessing for:

- Submodules, including `.gitmodules` and submodule gitlinks.
- Active Git filter attributes, including Git LFS clean/smudge filters.

Submodules and filtered files require a separate, deterministic materialization
strategy before they can be supported safely.

## Versioned report

Every gate run writes `report.json` under the skewsim state directory and can
emit it to stdout with `--json`.

The published schema is [`docs/schemas/report.schema.json`](docs/schemas/report.schema.json).

Important report fields:

- `status`: Phase 1 top-level outcome.
- `coverage`: Always `tier-0-diff-gate` in Phase 1.
- `source`: Exact revisions or trees inspected.
- `gate`: `RUN_REQUIRED` or `SKIPPED_NO_SCHEMA_TOUCH`.
- `matrixContract`: Cells that will be required once runtime tiers exist.
- `findings`: Stable codes, severity, and bounded untrusted text.

## State and work directories

The durable run-state, resource-ledger, and lease contract is documented in
[`docs/run-lifecycle.md`](docs/run-lifecycle.md).

## Phase 2 sandbox policy

The sandbox policy contract is documented in
[`docs/sandbox-security.md`](docs/sandbox-security.md).

The hardened sandbox layer currently:

- compiles a `SandboxSpec` into a fully hardened non-root container;
- keeps source and shared caches read-only;
- uses bounded writable `/tmp` and `/workspace/scratch`;
- never inherits the host environment;
- creates a per-run internal network;
- records all created resources in the durable ledger;
- reconciles cleanup in dependency order.

It does **not** execute repository commands, verify runtime compatibility, or
emit a compatibility `PASS`.

## Phase 2 controlled execution

The execution and evidence contract is documented in
[`docs/execution-lifecycle.md`](docs/execution-lifecycle.md).

`internal/execution` runs one command inside one hardened sandbox under
supervision and returns a classified outcome plus bounded evidence:

- `completed`, `nonzero-exit` — the container ran and its exit status was
  observed;
- `timed-out`, `cancelled`, `heartbeat-lost`, `infrastructure-error` — states
  in which no usable execution result exists.

Exit code zero is execution evidence, never a compatibility verdict. A lost
lease, an expired budget, a cancelled caller, a daemon outage, and unreadable
logs are all distinct from a nonzero workload exit, and no outcome path can
produce a verdict field. `Execute` never closes the run; the caller's
`Run.Close` reconciles every created resource.

By default:

- Durable run records use the platform state/config directory under
  `skewsim/state/runs/<run-id>`.
- Transient snapshots use a private temporary work directory.

Both locations can be overridden programmatically through the application API.
Run directories are created with `0700`, and report/event files are created with
`0600`.

Cleanup is idempotent and runs on success, failure, cancellation, and panic
recovery.

## Phase 2 PostgreSQL service policy

The per-run database service policy is documented in
[`docs/adr/0014-per-run-postgresql-service-policy.md`](docs/adr/0014-per-run-postgresql-service-policy.md).

`internal/database` starts one digest-pinned PostgreSQL service per run as
trusted infrastructure, separate from the untrusted build sandbox:

- non-root `999:999`, read-only root filesystem, all capabilities dropped,
  bounded CPU/memory/PIDs, and no published ports;
- per-run bridge network that is routable from the orchestrator but publishes
  nothing and never uses host networking;
- a bounded tmpfs data directory the uid-999 process owns, because the frozen
  OCI contract rejects every writable mount;
- credentials generated with `crypto/rand`, injected only through the official
  image's documented variables, and never written to any artifact, report,
  ledger entry, or error string;
- readiness proven by a real SQL connection, never a shell-out;
- failures classified in the package's own stable vocabulary, never as new OCI
  failure kinds, and never as compatibility results.

## Development

Run the full Phase 1 gate locally:

```bash
gofmt -l .
go vet ./...
go test ./...
go test -race ./...
go test -count=5 ./internal/source ./internal/gate
go build ./cmd/skewsim
```

Phase 1 tests use real Git repositories. On hosted Linux CI they run with real
`git`; no Docker daemon is required.

Docker sandbox integration tests are gated and require a Linux host with Docker:

```bash
SKEWSIM_TEST_DOCKER=1 go test -v ./internal/oci ./internal/sandbox ./internal/execution ./internal/database -run TestDocker
```

These tests prove container hardening invariants. They do not claim production
rootless readiness unless the strict readiness policy also passes.

## Platform support

The implementation target is Linux. The Go code compiles on Windows and macOS,
but Phase 1 does not yet claim platform-specific process, filesystem, or
container parity.

## Current limitations

Phase 1 does not implement:

- CLI wiring for runtime execution of the version-skew matrix.
- Migrations, roles, templates, or lock probes.
- ORM adapters.
- Dependency builds or caching.
- MCP tasks, hooks, or GitHub Actions.
- Go, Python, Node, or other application verification.

The Phase 2 sandbox, execution, and database layers prepare hardened
container infrastructure, run one supervised command per sandbox, and start
one per-run PostgreSQL service. They do not interpret application results,
verify compatibility, or emit a compatibility `PASS`.