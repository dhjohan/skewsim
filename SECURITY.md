# Security Policy

## Supported versions

Only the latest Phase 1 release branch is supported for security fixes.
Phase 1 is not yet a runtime compatibility verifier and should not be used as
the sole production gate.

## Reporting a vulnerability

Please use GitHub's **private vulnerability reporting** for this repository
instead of opening a public issue.

Do not include:

- Real credentials or tokens.
- Production data.
- Private customer information.
- Exploit details that could endanger deployed systems.

Include, where possible:

- Affected version or commit.
- Repository, command, and configuration used.
- Whether the issue concerns untrusted repository execution, credential
  leakage, output injection, cleanup failure, or a false compatibility verdict.
- A minimal reproduction fixture.

If private vulnerability reporting is unavailable, open a public issue without
sensitive details and request a private security contact.

## Threat model

Phase 1 deliberately treats repository contents as untrusted:

- No caller working-tree mutation.
- No `git archive` export-ignore surprises.
- No submodule or active filter execution.
- Credential-shaped files are removed from materialized snapshots.
- Agent-facing report text is bounded, control-character stripped, and placed
  in explicitly untrusted fields.