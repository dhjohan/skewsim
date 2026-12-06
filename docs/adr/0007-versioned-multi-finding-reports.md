# ADR 0007: Versioned multi-finding reports

- Status: Accepted
- Date: 2026-12-06

## Context

A single verdict enum cannot represent migration-apply failures, forward skew, backward skew, target failures, lock hazards, infrastructure failures, unsupported stacks, and reduced verifier coverage at the same time.

## Decision

Every run emits a versioned JSON report with:

- A top-level status.
- Verification coverage.
- Exact source revisions.
- Independent gate and matrix results.
- A list of stable findings.
- Phase timings.
- A sanitized bounded representation of repository-derived text.

Report consumers must reject unknown schema major versions.

## Consequences

- Infrastructure errors cannot masquerade as compatibility failures.
- Multiple findings can be reported without losing information.
- Agent output remains bounded and structured.
- CI can distinguish actionable code findings from tool limitations.