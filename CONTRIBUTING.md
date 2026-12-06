# Contributing

## Development workflow

1. Create a focused branch from `main`, for example `phase1-fix-gate-flags`.
2. Make the smallest coherent change.
3. Update documentation and ADRs when behavior or contracts change.
4. Run the Phase 1 quality gate:

   ```bash
   gofmt -l .
   go vet ./...
   go test ./...
   go test -count=5 ./internal/source ./internal/gate ./internal/run
   go build ./cmd/skewsim
   ```

5. Open a pull request linked to an issue when possible.

## Code expectations

- Keep domain contracts independent of CLI, Git, YAML, JSON, and container
  implementation details.
- Do not add a new adapter, database, or runtime phase without tests proving its
  failure modes.
- Never let a later phase convert an inconclusive result into a confident
  compatibility verdict.
- Bound all untrusted repository-derived text before it reaches an agent.
- Do not execute repository code on the trusted host.

## Pull requests

A good PR includes:

- The problem and the behavior change.
- Tests for false positives, false negatives, cancellation, and cleanup.
- Updated README, configuration reference, ADR, or report schema when relevant.
- No generated artifacts, local caches, secrets, or IDE state.

## Commit style

Use short imperative commit subjects. Conventional prefixes such as `feat:`,
`fix:`, `docs:`, `test:`, and `refactor:` are welcome but not required in Phase 1.

## Security reports

Do not open public issues for vulnerabilities. See
[SECURITY.md](SECURITY.md).