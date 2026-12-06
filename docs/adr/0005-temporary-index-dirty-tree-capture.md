# ADR 0005: Temporary-index dirty-tree capture

- Status: Accepted
- Date: 2026-12-06

## Context

Agentic tools usually run while edits are uncommitted. Capturing that state by checking out or stashing the caller's tree races with editors, file watchers, and parallel agents.

## Decision

For a working-tree target, capture a synthetic immutable tree with:

1. `GIT_INDEX_FILE` pointing to a private temporary index.
2. A copy of the caller's index.
3. `git add --all` against only the temporary index.
4. `git write-tree`.

The caller's index and working tree are read, never rewritten.

`GIT_OPTIONAL_LOCKS=0` and optional-lock-disabling Git options prevent background index refresh.

## Consequences

- Staged, unstaged, deleted, and untracked non-ignored changes are captured together.
- The exact captured tree is reportable.
- Concurrent skewsim runs do not share index state.
- The caller's repository remains byte-for-byte untouched.
- Active source edits during capture are still possible; Phase 1 reports the exact tree captured and leaves atomic-snapshot policy to a later phase if required.