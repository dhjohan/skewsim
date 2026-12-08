# AGENTS.md

Instructions for AI coding agents (and humans) working in this repository.
Human-facing contribution rules live in [CONTRIBUTING.md](CONTRIBUTING.md); this
file adds the operational detail agents need and the hard invariants that must
never be violated. Decision rationale lives in [docs/adr/](docs/adr/).

## Project snapshot

- **skewsim**: cross-commit rolling-deploy version-skew simulator for
  database-backed applications. Go, module `github.com/dhjohan/skewsim`.
- Phase 1 (contracts, snapshots, Tier 0 gate) and Phase 2 runtime foundations
  (durable run state, OCI abstraction, hardened sandbox, controlled execution)
  are implemented. The version-skew matrix, compatibility verdicts, and CLI
  execution wiring are **not** implemented yet.
- Development happens on Windows; Linux is the execution target. CI (GitHub
  Actions, `ubuntu-latest`) is the authority for anything the Windows host
  cannot run: `-race` (no C compiler) and real Docker (`SKEWSIM_TEST_DOCKER=1`).

## Golden rules (never violate)

1. **Never convert an inconclusive result into a compatibility verdict.**
   Exit code zero is execution evidence, not `PASS`. Infrastructure failure,
   heartbeat loss, timeout, cancellation, and unreadable logs are distinct
   outcomes and must never read as a workload result or a successful
   compatibility check. Unexecuted cells are reported as unevaluated.
2. **Never execute repository code on the trusted host.** Only inside a
   hardened sandbox container (non-root, read-only rootfs, caps dropped,
   bounded resources, per-run internal network, no Docker socket, no host
   bind mounts, no inherited host environment).
3. **Durable records are authoritative and append-consistent.** `run.json` and
   its `phases` array, the resource ledger, and the lease are the audit
   record; write atomically with private permissions (`0600`), never overwrite
   them through generic artifact APIs.
4. **`Run.Close` owns shutdown.** Reconciled cleanup, heartbeat shutdown, and
   terminal lease persistence belong to the caller of any execution layer; an
   executor must leave the ledger intact for reconciliation.
5. **Bound everything untrusted or unbounded.** Logs, artifacts, failure text,
   and repository-derived text all have explicit byte limits and truncation
   flags. No unbounded `io.ReadAll` over container output.

## Commands

```bash
# Full local gate (what CI also runs)
gofmt -l .                        # must print nothing
go vet ./...
go test ./...
go test -count=5 ./internal/run ./internal/oci ./internal/sandbox ./internal/execution ./internal/database

# Real Docker integration — Linux host only (CI or a Linux dev box)
SKEWSIM_TEST_DOCKER=1 go test -v ./internal/oci ./internal/sandbox ./internal/execution ./internal/database -run 'TestDocker'

# Static cross builds
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath ./cmd/skewsim
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath ./cmd/skewsim
```

On Windows, `go test -race ./...` fails (no C compiler) and Docker tests skip;
report that honestly instead of claiming coverage. Windows also rejects
`VAR=value cmd` shell prefixes — use PowerShell `$env:VAR='...'` syntax.

## Repository layout

| Package | Responsibility |
|---|---|
| `internal/config` | typed configuration and validation |
| `internal/domain` | language-agnostic contracts |
| `internal/source` | zero-destructive Git snapshots, dirty-tree capture |
| `internal/sanitize` | bounded/control-character-free text handling |
| `internal/gate` | Tier 0 diff gate (never returns `PASS`) |
| `internal/report` | versioned multi-finding report schema |
| `internal/run` | durable run records, resource ledger, lease/heartbeat, `Run.Close` |
| `internal/oci` | `Runtime` abstraction (Docker first), readiness, stable failure kinds |
| `internal/sandbox` | trusted untrusted-code sandbox policy + `Prepare` |
| `internal/execution` | one supervised command per sandbox; evidence, no verdicts |
| `internal/database` | trusted per-run PostgreSQL service infrastructure |
| `internal/app` | CLI application wiring and exit codes |
| `cmd/skewsim` | binary entry point |

## Architecture invariants

- **Runtime boundary.** Docker stays behind `oci.Runtime`. New adapters (e.g.
  Podman) satisfy the same contract; never leak Docker types into callers.
- **Failure taxonomy is a compatibility surface.** `oci.FailureKind` values are
  stable; adding one is a compatibility decision. Package-specific failures
  (e.g. `internal/database`) get their own taxonomy rather than extending the
  frozen set.
- **Ledger identity.** Resources are keyed by a stable orchestrator-selected
  `Key` with an optional runtime-provided `RuntimeID`; record planned state
  *before* creating and mark `removed` only after verified removal. Cleanup
  order is containers → networks → volumes → images, newest entry first.
- **Sandbox policy is layered.** `sandbox.SandboxSpec` deliberately omits
  privileged mode, capability additions, security options, network selection,
  raw mounts, devices, and host bind paths; the Docker adapter re-validates
  these as defense-in-depth.
- **Execution outcomes are classifications, not conclusions.** The precedence
  table in `internal/execution/execution.go` is fixed and auditable; evidence
  records never contain verdict-shaped fields.
- **Databases are trusted services, not sandboxes.** `internal/database` uses
  its own generated-credential and named-volume policy; never add writable
  mount or environment escape hatches to `sandbox.SandboxSpec` for it.

## Code conventions

- Package doc comment at the top of each package's primary file; document every
  exported symbol (purpose, invariants, failure behavior).
- Sentinel errors + `%w` wrapping; `errors.Is`/`errors.As` must keep working.
  If several causes must survive, use a wrapper with a single `Unwrap` chain.
- Atomic writes: temp file + rename, private permissions, parent dir
  confinement. Reject path traversal, separators, NUL, and control characters
  in every filename derived from anything but a fixed constant.
- Table-driven tests with fake adapters at package boundaries; real Docker
  integration tests are gated (`SKEWSIM_TEST_DOCKER=1` + `runtime.GOOS ==
  "linux"`) and register cleanup immediately after each successful creation.
- Prefer the smallest coherent change; keep unrelated work untouched.

## Git discipline

- **Never commit directly to `main`.** Work on a focused branch:
  `feat/phaseN-<topic>`, `fix/phaseN-<topic>`, `docs/<topic>`, `chore/<topic>`.
- **Conventional commits with scope**, imperative, ≤72-char subject:
  `feat(phase2): add controlled execution`, `fix(phase2): classify kill
  failures distinctly`, `docs: document execution lifecycle`. One logical
  change per commit; put rationale in the body, not the subject.
- **Branch hygiene.** Branches are deleted after merge (remote and local);
  run `git remote prune origin` instead of pushing deletions for branches
  GitHub already auto-deleted. Squash merges are used, so a merged branch tip
  may not be an ancestor of `main` — `git branch -D` is then correct after the
  PR is merged.
- **PR workflow.** Open a focused PR with the problem, behavior change, tests
  (including failure and cancellation paths), and doc updates. Required CI
  (job name `Phase 1 quality gate`) must be green, including the real Linux
  Docker integration step, before merge.
- **Merging.** `main` is protected: 1 code-owner review, strict required
  check, admins enforced, linear history, no force pushes, no deletions. When
  CI is green but a review is unavailable, an administrator may merge after
  temporarily relaxing only the review requirement, then **restore it
  immediately and verify the full protection settings match the prior state**.
- **No secrets, generated artifacts, caches, or IDE state in commits.**
  `.gitignore` covers build output (`/dist/`, `/skewsim`) — never commit a
  built binary.
- Never rewrite, rebase, or force-push shared history.

## Agent workflow rules

1. **Scope isolation.** When delegating, state the exact files/directories a
   subagent may touch. Cross-package edits only when forced by an interface
   change, and always reported. Never modify another package to make a test
   pass without saying so in the report.
2. **Verification matrix before reporting.** Run, and report verbatim results
   of: `gofmt -l`, `go vet ./...`, `go test ./...`, targeted `-count=3`,
   `go build ./...`, and `GOOS=linux go test -c` for new gated integration
   tests. State explicitly what could not be run on this host.
3. **Reports include** changed files, new tests by name, deviations and why,
   risks (especially anything unverifiable without Docker), and full command
   output. No "trust me" summaries.
4. **Do not commit, push, switch branches, or run Docker** unless the task
   explicitly says so. Preserve all pre-existing uncommitted work.
5. **One agent per scope.** Never run two agents that can write the same
   files. If a delegated agent is interrupted or never reports, inspect the
   working tree before relaunching: if another agent's partial work exists,
   either resume that same agent's scope or discard the partial work
   explicitly — never let two agents edit the same tree concurrently. Two
   concurrent writers destroyed a milestone once; the cost was hours.
6. **Falsify before claiming.** For every new safety invariant, test the
   failure mode it prevents. Mutation-check critical tests (re-introduce the
   bug, watch the test fail, revert).

## Roadmap state

- Phase 1: done (v0.1.0-phase1).
- Phase 2: run/OCI/sandbox/execution foundations and per-run PostgreSQL
  service infrastructure (`internal/database`) are done and green on Linux CI.
  The 2×2 cross-commit matrix with truthful compatibility verdicts is the next
  major milestone.