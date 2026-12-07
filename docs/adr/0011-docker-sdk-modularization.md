# ADR 0011: Docker SDK modularization

- Status: Accepted
- Date: 2026-12-07

## Context

The original Docker adapter used `github.com/docker/docker v28.5.2+incompatible`.
Because that module has no Go module roots for most packages, Go pulled the
core repository's test and build dependencies into skewsim's module graph,
increasing dependency count, build surface, and supply-chain exposure.

## Decision

Migrate the Docker runtime adapter to the modular Docker/Moby clients:

- `github.com/moby/moby/client v0.6.3`
- `github.com/moby/moby/api v1.57.0`

Use the modular client's `client.New`, `client.PingOptions`, and
`client.ContainerCreateOptions` APIs. Keep the stable `oci.Runtime` interface
unchanged so this migration does not leak Docker/Moby SDK changes into later
orchestration code.

## Consequences

- Smaller module graph and less build bloat than the incompatible monorepo
  module.
- One Go API boundary for Docker operations, exposed only by `internal/oci`.
- Existing runtime tests and integration tests remain the same contract.
- Podman support still requires a separate adapter implementation against the
  same `oci.Runtime`.
- Upstream is a newer, modular SDK; API upgrades require a focused adapter
  migration and integration tests rather than an orchestration rewrite.

## Rejected alternatives

- Keeping `github.com/docker/docker v28.5.2+incompatible`: carries unnecessary
  test/build dependencies.
- Hiding the large dependency graph behind a vendoring step: does not reduce build
  or audit surface for consumers.