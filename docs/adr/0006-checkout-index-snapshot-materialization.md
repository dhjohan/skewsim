# ADR 0006: Checkout-index snapshot materialization

- Status: Accepted
- Date: 2026-12-06

## Context

`git archive` is a convenient way to export a tree, but it honors `export-ignore` attributes. A test fixture can therefore disappear even though it is in the tree being tested.

## Decision

Materialize revisions with `git read-tree` into a private temporary index, then `git checkout-index --all --force --prefix=<snapshot>/`.

Disable automatic CRLF conversion during materialization.

Detect submodules and active Git filter attributes before executing untrusted repository code.

## Consequences

- `export-ignore` does not silently remove required files.
- Snapshots include ordinary files, executable bits, and symlinks where Git supports them.
- Filter commands cannot be invoked for unsupported filter attributes.
- Submodules and LFS require explicit future work rather than partial support.