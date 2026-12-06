# ADR 0008: Phase 1 does not emit runtime PASS

- Status: Accepted
- Date: 2026-12-06

## Context

A useful-looking placeholder result is dangerous. If `PASS` is emitted before the runtime matrix exists, teams may bypass the main safety mechanism this project is being built to provide.

## Decision

Phase 1 emits only:

- `SKIPPED_NO_SCHEMA_TOUCH`
- `RUN_REQUIRED`
- `INCONCLUSIVE`
- `ERROR`
- `CANCELLED`

The report also always records `tier-0-diff-gate` coverage.

## Consequences

- A schema change cannot be interpreted as verified compatibility.
- Future runtime phases can replace this decision only when their own coverage is proven.
- The CLI exposes a distinct `RUN_REQUIRED` exit code.