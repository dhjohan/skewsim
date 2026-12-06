# ADR 0003: Deployment-policy-driven matrix applicability

- Status: Accepted
- Date: 2026-12-06

## Context

A 2×2 compatibility matrix is only meaningful for deployments the repository actually supports. If a rollout always applies migrations first, requiring target application code against the base database may create false failures.

## Decision

Configuration selects `database-first`, `application-first`, or `either`, plus whether post-migration rollback must be supported.

The report always includes the matrix contract even before runtime cells exist.

## Consequences

- Required cells are derived from the deployment model.
- Inapplicable cells are reported as `not-applicable`.
- The deployment model is visible to reviewers and CI rather than implicit.
- Later matrix execution cannot silently convert skipped cells into passes.