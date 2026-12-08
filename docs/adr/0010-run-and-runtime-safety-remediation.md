# ADR 0010: Run lifecycle and runtime safety remediation

- Status: Accepted
- Date: 2026-12-07

## Context

A review of Phase 2 Step 1 and Step 2 identified latent correctness and safety
defects: heartbeat failure could silently make live runs stale; ledger identity
did not survive the planned-to-runtime-ID transition; reports could be marked
reported before being persisted; Docker wait results could be lost or misread;
and the Docker adapter exposed execution modes that a later sandbox policy was
expected to constrain.

## Decision

### Run lifecycle

1. `Run.Close(ctx, terminal)` is the required shutdown path.
2. It reconciles durable resources before stopping heartbeat.
3. It removes transient work and persists a terminal lease even when the caller
   context is cancelled.
4. Heartbeat failures are delivered through `Heartbeat.Failures()`.
5. Only one heartbeat goroutine may be active per run.

### Resource identity

Resource ledger entries use:

- A stable orchestrator-selected `Key`.
- An optional runtime-provided `RuntimeID`.
- State transitions and cleanup by `Key`, never by mutable runtime ID.
- Duplicate kind+key and kind+name records are rejected.

### Persistence integrity

1. `report.json` is written before `run.json` reaches a reported state.
2. Report-write failure records `FAILED` and a failed lease.
3. `run.json`, `resources.json`, and `lease.json` use atomic writes with
   private modes.
4. Unknown run statuses and transitions are rejected.
5. Run state and work paths reject parent traversal and absolute paths.
6. `run.json` is the single authoritative run-state and audit record; its
   `phases` array replaces the previous separate event log.

### Docker safety

1. Privileged containers are rejected by the transport boundary.
2. Host network mode is rejected.
3. Bind mount propagation is limited to `private` and `rprivate`.
4. `no-new-privileges:true` is required. Phase 2 Step 3 removed the previous
   implicit injection: hardening is never added silently, and a caller that does
   not request it receives a sandbox policy violation.
5. Image references are resolved and verified by requested platform.
6. Image digests are resolved for the requested reference, not the first
   repository digest.
7. Container wait results preserve exit code when post-exit inspection is
   unavailable or context-cancelled.
8. Container kill failures are distinct from stop failures.
9. Daemon connectivity failures are normalized to
   `OCI_RUNTIME_UNAVAILABLE` to distinguish infrastructure failures from
   image, container, network, and volume operation failures.
10. Build containers must specify positive memory, PID, and CPU limits.
11. A zero-value runtime fails closed instead of panicking.

## Consequences

- Crash reconciliation has a concrete entry point through `Store.Open`.
- A failed heartbeat cannot make a still-live run look stale without surfacing
  the failure.
- Resource cleanup can be replayed from the stable ledger key.
- Later sandbox policy can add user, capability, seccomp, tmpfs, and resource
  constraints without reopening container lifecycle correctness.
- Docker integration tests must still cover container lifecycle; this ADR does
  not claim complete hostile-code isolation.

## Rejected alternatives

- Letting the reaper treat a stale heartbeat as authoritative without a delivery
  channel: risks deleting live resources.
- Keeping one mutable resource ID: cannot represent planned resources.
- Leaving Docker privileged and host-network modes available until later phases:
  security footguns at the transport boundary.