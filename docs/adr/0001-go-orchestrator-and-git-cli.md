# ADR 0001: Go orchestrator and Git CLI execution

- Status: Accepted
- Date: 2026-12-06

## Context

skewsim orchestrates Docker, PostgreSQL, migrations, and potentially untrusted repository code. Its own language version must not collide with target repository toolchains, and its Git behavior must match the caller's expected Git semantics.

## Decision

Implement the orchestrator in Go as a static binary. Execute Git through the caller's `git` executable. Do not use a pure-Go Git reimplementation.

Git becomes an external prerequisite of skewsim, alongside Docker or Podman for later phases.

## Consequences

- skewsim has no Node or Python runtime dependency.
- Exact index, worktree, and attribute semantics stay consistent with Git CLI.
- Distributing a single static binary remains practical.
- Git availability must be validated and reported clearly.
- Windows and Linux path/process differences require explicit adapters in later phases.

## Rejected alternatives

- Python or TypeScript orchestrator: introduces runtime collision and packaging complexity.
- Pure-Go Git library: risks subtle index and filter behavior differences at exactly the layer where correctness is critical.