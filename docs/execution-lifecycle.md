# Execution lifecycle

`internal/execution` runs one command inside one hardened sandbox under
supervision, and records what happened. This document describes the lifecycle,
the outcome taxonomy, and the evidence contract. The policy decision behind it
is [ADR 0013](adr/0013-controlled-execution-and-evidence.md).

## What this layer is not

This layer never emits, implies, or stores a compatibility verdict. `completed`
means the container ran and its exit status was observed. That is execution
evidence, not `PASS`, and a later compatibility layer must derive conclusions
from independently verified evidence. Empty or missing evidence is not success.

## Lifecycle

```
validate request (no side effects)
  └─ transition run → SANDBOX_PREPARING
       └─ start run heartbeat (derived run context)
            └─ supervise heartbeat (watcher goroutine)
                 └─ sandbox.Prepare (detached, bounded)
                      └─ transition run → SANDBOX_READY
                           └─ start container (execution budget)
                                └─ wait container (execution budget)
                                     └─ read bounded logs (detached, bounded)
                                          └─ terminate
```

- **Validate.** A rejected request (`nil` runtime/run/readiness, non-positive
  timeout, grace, log limit, or heartbeat interval, an uncompilable spec, a
  readiness policy missing mandatory controls) is a caller-side policy failure.
  No transition, heartbeat, ledger entry, or artifact is created.
- **Heartbeat.** Exactly one heartbeat per run, started on the derived run
  context. Internal/run rejects duplicates and terminal leases.
- **Prepare.** Runs on a detached-but-bounded context so a cancelled caller
  still leaves the ledger fully recorded; every created resource is reconciled
  by the caller's `Run.Close`. The container is not started by this layer.
- **Start/wait.** Only these two runtime calls carry the execution budget, so
  the workload's clock — not the orchestrator's — applies.
- **Read logs.** Bounded per stream on a detached context; the workload has
  already finished, so the caller's clock no longer applies.
- **Terminate.** Stops anything still running, persists evidence, returns the
  outcome.

The caller — not `Execute` — calls `Run.Close(ctx, terminal)`:

```go
result, err := execution.Execute(ctx, req)
// ... inspect result.Outcome and result.Evidence ...
if err := activeRun.Close(ctx, run.LeaseCompleted); err != nil { /* reconcile */ }
```

`Execute` never closes the run, so every failure path leaves the durable
ledger intact for reconciliation.

## Outcome precedence

Applied in one auditable function. When signals compete, the earliest row wins:

1. `heartbeat-lost` — the lease could not be kept fresh. Outranks everything:
   a run whose liveness record silently went stale cannot be trusted to have
   been observed at all.
2. `cancelled` — the parent context was cancelled.
3. `timed-out` — the execution budget expired.
4. `nonzero-exit` — a known nonzero exit. The exit code is the primary signal
   and survives an evidence failure.
5. `infrastructure-error` — any other recorded failure, with the stable OCI
   failure kind preserved (`oci.KindOf`).
6. `completed` — exit zero with no recorded failure.

An unreachable state fails closed to `infrastructure-error`.

## Heartbeat loss

The watcher goroutine selects on `Heartbeat.Failures()`. A delivered failure
(which wraps `run.ErrHeartbeatLost`) cancels the derived run context, which
starves dependency creation and the in-flight wait. The container is stopped on
a detached bounded context, so a lost lease never strands a running container.
A heartbeat failure delivered after the outcome was decided is surfaced by the
caller's `Run.Close`, which owns terminal lease state.

A lease-write failure has no OCI failure-kind analogue, so none is invented:
the sentinel-matching text in `Evidence.FailureErr` is the complete record. A
daemon-connectivity cause behind a lost lease normalizes to
`OCI_RUNTIME_UNAVAILABLE`.

## Timeout and cancellation

Timeout, cancellation, and heartbeat loss stop the container on a detached,
bounded context (`context.WithoutCancel` plus a bound), request
`StopContainer` with the configured grace, and fall back to `KillContainer`
only when the graceful stop fails. Cleanup errors are appended as supplemental
notes; they never replace the primary cause. The preserved wait result from a
successful wait survives into evidence on every path.

Docker reports stopping an already-stopped container as a not-modified
condition rather than an error, so cleanup is a safe no-op for a container that
was created but never started.

## Evidence

`execution.json` (schema version 1) is the durable per-execution record:

| Field | Content |
|---|---|
| `runId`, `schemaVersion` | identity and schema version |
| `outcome` | the classified outcome above |
| `startedAt`, `finishedAt` | RFC3339 supervision window |
| `exitCode`, `oomKilled`, `oomKnown` | preserved wait result |
| `containerId` | runtime identity, when one was created |
| `logFiles` | persisted log artifact names |
| `stdout`, `stderr` | per-stream byte count and truncation flag |
| `failure` | kind, operation, and bounded one-line error text |

Guarantees:

- stdout and stderr stay separated; each stream is bounded independently by
  `LogLimit`, with its own truncation flag;
- raw untrusted repository output never enters `execution.json` — only byte
  counts and truncation state;
- failure text is one bounded, control-character-free line, primary cause first;
- evidence-write failure degrades `completed` to `infrastructure-error` (a
  known nonzero exit survives), and the durable record agrees with the outcome
  the caller receives;
- `PersistLogs=true` writes bounded `stdout.log`/`stderr.log` artifacts
  (owner-only mode); `false` writes only `execution.json`.

## Testing

- A fake `oci.Runtime` drives timeout, cancellation, heartbeat loss, log
  truncation, log failure, evidence failure, and start/prepare/transition
  failure without a daemon.
- Real Linux Docker integration (gated by `SKEWSIM_TEST_DOCKER=1` on Linux)
  runs one hardened sandbox command, captures both streams, returns a known
  nonzero exit, exercises log bounding, and asserts container and network
  cleanup. It never asserts compatibility from an exit status.
- Taxonomy tests assert no path returns `completed` when infrastructure failed,
  and that no verdict-like field exists anywhere in the result or the record.