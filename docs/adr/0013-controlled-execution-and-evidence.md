# ADR 0013: Controlled execution and evidence semantics

- Status: Accepted
- Date: 2026-12-08

## Context

Phases 1 through 2 Step 3 produced a durable run record, a resource ledger, a
lease/heartbeat lifecycle, and a hardened sandbox policy. What was missing was
one trustworthy way to run a command inside that sandbox and record what
happened. The version-skew matrix depends on that layer, and its failure modes
are exactly the ones that could fake a compatibility verdict: an expired wait,
a cancelled orchestrator, a dead daemon, a lost lease, and an unreadable log
all superficially resemble "the container did not exit zero".

The executor had to answer one question truthfully: did the command run, and
what did the runtime observe? Nothing in this layer may answer whether a
deployment is compatible.

## Decision

### Execution is evidence collection, never a verdict

`internal/execution.Execute` runs exactly one command in exactly one hardened
sandbox and returns an `Outcome` plus bounded `Evidence`. The taxonomy is:

| Outcome | Meaning |
|---|---|
| `completed` | container exited with status zero |
| `nonzero-exit` | container exited with a nonzero status; the exit code is preserved |
| `timed-out` | the execution budget expired |
| `cancelled` | the parent context was cancelled |
| `heartbeat-lost` | the run lease could no longer be kept fresh |
| `infrastructure-error` | runtime, ledger, or evidence failure that is not a workload result |

`Outcome` is a classification, not a compatibility verdict. `completed` reports
an observed exit status and nothing more. `Evidence` and the durable
`execution.json` record deliberately contain no verdict field, and no code path
in this package can produce one. A later compatibility layer must derive its
conclusion from independently verified evidence; exit code zero from this layer
is necessary but never sufficient for `PASS`.

### Outcome precedence is mandatory

When several signals compete, precedence is fixed in one auditable function:

1. heartbeat lost — outranks everything, because a run whose lease silently
   went stale cannot be trusted to have been observed at all;
2. parent context cancelled;
3. execution deadline exceeded;
4. a known nonzero exit — the exit code is the primary signal and survives an
   evidence failure;
5. any other recorded failure — `infrastructure-error` with the stable failure
   kind preserved;
6. exit zero with no recorded failure — `completed`.

An unreachable gap fails closed to `infrastructure-error` rather than reading
as success.

### Infrastructure failure is never a workload result

Daemon unavailability, connection loss, log-retrieval failure, evidence-write
failure, and lease loss are distinct from a nonzero exit. A log failure after a
valid zero exit degrades `completed` to `infrastructure-error`: the exit code
is preserved in `Evidence.Wait`, but evidence loss cannot masquerade as a
successful observation. A log failure after a nonzero exit keeps
`nonzero-exit`, because the exit code was already observed.

### Heartbeat loss cancels the run

The executor starts one heartbeat on a derived run context and supervises it.
A persistent lease-write failure cancels the derived context, which starves
dependency creation and the in-flight wait. The container is still stopped on
a detached bounded context, so a lost lease never strands a running container.
A heartbeat failure delivered after the outcome was decided is surfaced by the
caller's `Run.Close`, which owns the terminal lease state.

### Cleanup is delegated, evidence is bounded

The executor never calls `Run.Close`; the caller owns reconciliation, which is
what makes every failure path safe: the executor leaves the durable ledger
intact. Timeout, cancellation, and heartbeat loss stop the container on a
detached bounded context, attempt a kill when the graceful stop fails, and
never let a cleanup failure replace the original cause. Captured logs are
bounded per stream with independent truncation flags, and only byte counts and
truncation state enter the durable record — raw untrusted repository output
never enters a verdict-bearing field.

## Consequences

- The version-skew matrix can execute cells without any cell being able to
  fake success: every "not executed", "infrastructure broken", and "exit
  zero" case has a distinct, stable representation.
- `execution.json` is the authoritative per-execution audit record; it is
  versioned (`EvidenceRecordSchemaVersion`) and rejects unknown versions by
  convention.
- Real Docker execution inside the hardened sandbox is covered by gated Linux
  integration tests that assert observability (exit codes, stream separation,
  truncation) and never assert compatibility from an exit status.
- Future work (PostgreSQL service infrastructure, the 2×2 matrix) builds on
  this layer without changing its outcome taxonomy.