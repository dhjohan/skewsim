# ADR 0002: Explicit base and target revisions

- Status: Accepted
- Date: 2026-12-06

## Context

The term `N-1` conflates several different real-world meanings: the previous commit, the deployed application, the deployed schema, and a release branch.

## Decision

Configuration always names:

- A `base` revision.
- A `target` selector, either `worktree` or a Git revision.
- A deployment policy.

skewsim never derives `base` implicitly.

## Consequences

- Base and target states are recorded exactly.
- PR CI can intentionally choose a different base from local development.
- Reports never assert false parent-commit relationships.
- Callers must explicitly configure their rollout comparison.