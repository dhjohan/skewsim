# ADR 0004: Conservative Tier 0 gate

- Status: Accepted
- Date: 2026-12-06

## Context

Running full container orchestration on every edit wastes large amounts of interactive time. Conversely, trying to prove schema irrelevance from file names alone creates false skips.

## Decision

Tier 0 compares the exact base and target trees locally. It runs later tiers only when configured schema-relevant paths change. Configuration must use exact paths, not globs.

If capability detection is ambiguous, skewsim runs rather than skips.

## Consequences

- CSS-only and documentation-only changes skip quickly.
- Migration and configured schema changes require runtime verification.
- The gate result is a decision, not a compatibility verdict.
- Adding a new migration layout requires updating configuration, which is explicit and auditable.

## Rejected alternatives

- Glob-based gate rules: silently under-classify new directory layouts.
- Static SQL diffing as a substitute for runtime verification: misses dynamic queries, hydration, defaults, enums, and lock behavior.