# Roadmap

## Phase 1 — Contracts, snapshots, Tier 0 gate

Status: implemented in this repository.

Delivered:

- Go CLI and repository foundation.
- Strict configuration and deployment-policy contract.
- Versioned multi-finding report schema.
- Zero-destructive dirty-tree capture using a temporary Git index.
- `checkout-index` materialization that does not honor `export-ignore`.
- Conservative exact-path Tier 0 gate.
- Credential-shaped file exclusion and bounded report sanitization.
- Explicit unsupported submodule and Git-filter behavior.
- Unit and real-Git integration tests.

Phase 1 deliberately does not emit a runtime compatibility `PASS`.

## Phase 2 — Sandbox foundation

- OCI container orchestration from the trusted Go process.
- Per-run internal networks and labeled resources.
- Rootless/unprivileged execution policy.
- Lease-based cleanup and safe orphan reaping.
- Isolated dependency preparation and content-addressed caches.
- Base and target artifact builds.

## Phase 3 — PostgreSQL and Raw SQL runtime matrix

- Digest-pinned PostgreSQL container.
- `db_migrator` and `app_runtime` least-privilege roles.
- Deterministic seed and template database cloning.
- Raw SQL transaction-aware migration execution.
- Cells 0–3 with deployment-policy applicability.
- Runtime lock and table-rewrite probes using both reader and writer traffic.

## Phase 4 — Diagnostics and remediation

- SQLSTATE, query, stack trace, migration-diff, and cell correlation.
- Confidence-ranked culprit attribution.
- Deployment-policy-aware expand/contract remediation templates.
- Reduced-coverage verification explicitly marked as reduced.

## Phase 5 — ORM adapters

One vertical slice at a time:

1. Prisma.
2. Drizzle.
3. Alembic.
4. Goose/Atlas.

Each adapter needs detection, pinned non-interactive execution, drift checks,
self-migration handling, and golden failure fixtures.

## Phase 6 — Integrations

- Claude Code/Codex/dsh hooks.
- Reusable GitHub Action with safe untrusted-PR handling.
- Durable MCP Tasks server with capability negotiation.

## Later

- Multiple deployed base revisions and long drain windows.
- Mixed old/new workloads against a shared database.
- Additional PostgreSQL versions and extensions.
- MySQL through a separate lifecycle and probe design.
- Stronger microVM isolation for hostile public CI.