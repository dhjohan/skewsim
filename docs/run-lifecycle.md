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
      "id": "planned-or-runtime-id",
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

- `AddResource` records intent before the next OCI creation.
- `MarkResourceCreated` confirms the runtime accepted the object.
- `MarkResourceRemovalStarted` records cleanup begin.
- `MarkResourceRemoved` is idempotent and records verified cleanup.
- `MarkResourceCleanupFailed` preserves a bounded reason for later
  reconciliation.
- Resource IDs must be stable, bounded, and free of control characters.
- Duplicate kind+ID records are rejected.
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
- `StartHeartbeat` runs a separate ticker and is stopped explicitly.
- Heartbeats are ignored after a terminal lease state.
- Terminal states cannot be reopened.
- Terminal states record `endedAt`.
- A reaper must use heartbeat staleness plus ownership labels, never age alone.

## Cleanup and reaper implications

Future phases must:

1. Stop heartbeat only after resource cleanup or after recording partial
   cleanup.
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
  caller.
- Report write failure attempts to mark the lease failed.
- Cancellation must still attempt to persist a terminal lease using a detached,
  bounded context.
- A crashed process leaves an active/stale lease and labeled resources for the
  startup reaper.