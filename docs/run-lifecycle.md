# Run lifecycle, resource ledger, and lease

This document describes the Phase 2 run-state and ownership foundation. It does
not describe OCI execution yet.

## Run states

| State | Meaning |
|---|---|
| `CREATED` | Run directories and durable metadata exist. |
| `CONFIG_VALIDATED` | Strict configuration has been accepted. |
| `SNAPSHOTTING` | Base/target Git capture is in progress. |
| `SNAPSHOT_READY` | Immutable source snapshots are available. |
| `GATING` | Tier 0 classification is in progress. |
| `SANDBOX_PREPARING` | Sandbox resources and runtime readiness are being prepared. |
| `SANDBOX_READY` | Sandbox infrastructure passed readiness checks. |
| `BUILDING_BASE` | The base revision is being prepared. |
| `BUILDING_TARGET` | The target revision is being prepared. |
| `SANDBOX_INFRA_READY` | Sandbox infrastructure is ready; compatibility is not verified. |
| `REPORTED` | Terminal report has been persisted. |
| `FAILED` | The run ended with an operational failure. |
| `CANCELLED` | The run was interrupted. |

Unknown states are rejected. Phase 1 uses only the earlier subset.

## Resource ledger

Each run owns a durable `resources.json` file:

```json
{
  "schemaVersion": 1,
  "runId": "run_...",
  "ownerId": "owner_...",
  "resources": [
    {
      "kind": "container",
      "key": "stable-orchestrator-key",
      "runtimeId": "runtime-generated-id",
      "name": "human-readable-name",
      "component": "build-base",
      "state": "planned",
      "createdAt": "2026-12-07T00:00:00Z",
      "updatedAt": "2026-12-07T00:00:00Z"
    }
  ]
}
```

Lifecycle:

```text
planned -> created -> removing -> removed
                         |
                         +-> cleanup-failed
```

Rules:

- `AddResource` records a stable `Key` before the next OCI creation.
- `MarkResourceCreated(kind, key, runtimeID)` links the deterministic key to the
  runtime identity. Runtime ID changes are rejected.
- `MarkResourceRemovalStarted` records cleanup begin by stable key.
- `MarkResourceRemoved` is idempotent and records verified cleanup.
- `MarkResourceCleanupFailed` preserves a bounded reason for later
  reconciliation.
- Resource keys and runtime IDs must be stable, bounded, valid UTF-8, and free
  of control characters.
- Duplicate kind+key and duplicate kind+name records are rejected.
- Ledger writes are atomic, mode `0600`, and serialized within the run.

The same run ID, owner ID, creation time, component, and skewsim version must be
attached as OCI labels when later phases create actual resources.

## Lease and heartbeat

Each run also owns `lease.json`:

```json
{
  "schemaVersion": 1,
  "runId": "run_...",
  "ownerId": "owner_...",
  "state": "active",
  "hostname": "builder-1",
  "pid": 4242,
  "startedAt": "2026-12-07T00:00:00Z",
  "heartbeatAt": "2026-12-07T00:00:05Z"
}
```

Lease states:

```text
active -> completing -> completed
   |          |
   +----------+-> failed
   +----------+-> cancelled
```

Rules:

- A heartbeat updates `heartbeatAt` atomically.
- `StartHeartbeat` is one atomic operation: duplicate starts, terminal leases,
  and invalid intervals are rejected before any goroutine exists (lock order:
  `heartbeatMu` before `leaseMu`).
- `StartHeartbeat` runs a separate ticker and is stopped explicitly.
- Heartbeats are ignored after a terminal lease state.
- Terminal states cannot be reopened.
- Terminal states record `endedAt`.
- A reaper must use heartbeat staleness plus ownership labels, never age alone.

## Cleanup and reaper implications

`Run.Close(ctx, terminal)` is the normal shutdown path:

1. Set lease state to `completing`.
2. Reconcile all outstanding resources through the injected
   `ResourceCleanupFunc`, in dependency order: containers, then networks,
   then volumes, then images. Within a dependency class, the newest ledger
   entry is reconciled first.
3. Stop the heartbeat goroutine.
4. Remove transient work.
5. Persist `completed`, `failed`, or `cancelled`.
6. Treat the `phases` array in `run.json` as the authoritative audit history;
   no separate durable event log is maintained.

Future phases must:

1. Register resource cleanup before starting OCI work.
2. Mark resources `removed` only after verified removal.
3. Preserve `cleanup-failed` records for reconciliation.
4. Remove resources in dependency order: containers, networks, volumes, images.
5. Use the run and owner labels for discovery.
6. Never remove a resource belonging to a live, recently heartbeating run.
7. Treat a missing ledger plus matching labels as reaper-eligible after the
   heartbeat grace period.

## Failure semantics

- Ledger persistence failure prevents further resource creation.
- Heartbeat write failure stops the heartbeat goroutine and is surfaced to the
  caller exactly once on `Heartbeat.Failures()`, wrapping `run.ErrHeartbeatLost`.
  An orchestrator must treat it as a lease failure and cancel its derived run
  context; `internal/execution` does this.
- `Run.WriteArtifact` stores bounded, owner-only evidence inside the run state
  directory and refuses the authoritative record names (`run.json`,
  `lease.json`, `resources.json`), so artifacts can never overwrite the audit
  record.
- Report write failure attempts to mark the lease failed.
- Cancellation must still attempt to persist a terminal lease using a detached,
  bounded context.
- A crashed process leaves an active/stale lease and labeled resources for the
  startup reaper.