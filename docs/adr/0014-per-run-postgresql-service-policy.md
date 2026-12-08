# ADR 0014: Per-run PostgreSQL service policy

- Status: Accepted
- Date: 2026-12-08

## Context

The 2×2 version-skew matrix needs a PostgreSQL service per database revision.
Two options existed: reuse the untrusted build sandbox for the database, or
define a separate trusted service policy. They are not interchangeable: the
build sandbox forbids writable storage and inherited environments by design,
while PostgreSQL needs a writable data directory it owns and a small set of
official-image environment variables.

Reusing the sandbox would either weaken its invariants or force PostgreSQL into
a configuration it refuses (an unowned or world-writable data directory).

## Decision

`internal/database` is a separate trusted service layer with its own policy.

### Storage: bounded tmpfs, no named volume

The original design attached a per-run named volume to PGDATA. The frozen
`oci` adapter rejects every mount that is not read-only
(`dockerMounts`: "volume mounts must be read-only"), so a read-write named
volume cannot be attached without weakening a contract the sandbox depends on.
Rather than reopen that contract for one trusted service, the data directory is
a bounded, size-limited tmpfs (`/var/lib/postgresql/data`, 256 MiB,
`noexec,nosuid,nodev`), with `PGDATA` a subdirectory the uid-999 process
creates and owns. PostgreSQL accepts a data directory it owns; it refuses one
it does not.

No named volume is created at all. Consequences, recorded truthfully:

- the storage bound is the tmpfs size plus the per-run lifetime — Docker's
  local volume driver enforces no size cap, so no byte bound on a named volume
  could have been claimed either;
- a run's database is disposable by design: each run starts a fresh service and
  its data dies with the container, which is what the matrix needs;
- the ledger holds exactly two durable daemon objects per run, the container
  and the network, both reconcilable by the reaper.

### Network: per-run bridge, routable from the host, no published ports

Readiness is a real SQL connection from the orchestrator, so the run network
must be routable from the host; Docker bridge networks are. It is internal to
the run in the sense that matters: no published ports, never host networking,
and application sandboxes attach to the same run network later. The
`Internal` flag is deliberately false so the orchestrator's probe can dial it.

### Identity and hardening

Digest-pinned `postgres:17-alpine` (platform `linux/amd64`), non-root numeric
`999:999`, read-only root filesystem, all capabilities dropped,
`no-new-privileges:true`, bounded CPU, memory, and PIDs, and three bounded
tmpfs mounts (`/tmp`, `/var/run/postgresql`, the data directory). AutoRemove is
disabled so the ledger keeps lifecycle authority.

### Credentials

Generated with `crypto/rand` (32 URL-safe characters, no modulo bias),
injected only through the official image's documented environment variables,
returned in memory through `Service.DSN` as a copy, and redacted from every
rendered error via a wrapper that preserves `Unwrap`. Credentials are never
written to an artifact, report, ledger entry, or log.

### Address resolution

The frozen `oci.Runtime` contract does not report container addresses, so the
probe dials the run-network container name by default — which is what an
application sandbox on the same network resolves — and callers probing from
the host supply a `Spec.ReadyAddress` resolver. A host probe without a resolver
fails loudly rather than guessing an address.

### Failure vocabulary

`DatabaseFailure` is this package's own stable taxonomy
(`DATABASE_SPEC_INVALID`, `DATABASE_IMAGE_FAILED`, `DATABASE_START_FAILED`,
`DATABASE_READINESS_FAILED`, `DATABASE_AUTH_FAILED`,
`DATABASE_STOP_FAILED`, `DATABASE_NETWORK_FAILED`), carrying the underlying
`oci.FailureKind` as an attribute where one exists. No new OCI kinds are added:
the OCI contract is frozen, and a database failure must survive a change of
container runtime. Readiness distinguishes never-became-ready from
authentication rejection (SQLSTATE `28000`/`28P01`, never retried) from
connection failure.

## Consequences

- The sandbox's untrusted-code invariants stay closed; the database service
  gets its own narrow, auditable policy instead.
- Storage is bounded by construction (tmpfs size) rather than unbounded by the
  daemon's local volume driver.
- Future runtimes (Podman) satisfy the same `oci.Runtime` contract; the
  database layer's policy, not Docker's, defines the service.
- Real Linux Docker integration is the authority for image digest currency,
  the uid/gid the image actually uses, and the entrypoint's permission
  behavior against a tmpfs PGDATA.