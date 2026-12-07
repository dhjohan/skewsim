# ADR 0009: Trusted orchestrator and Docker-first runtime abstraction

- Status: Accepted
- Date: 2026-12-07

## Context

Phase 2 needs a container-runtime boundary before sandbox policy, networks, and
builds can be implemented. The runtime executes untrusted repository code later,
so the boundary must keep daemon access inside the trusted orchestrator and
prevent Docker-specific APIs from leaking through orchestration code.

Docker is the first target because it is available in local Linux development
and GitHub-hosted CI. Podman compatibility remains desirable but cannot be
claimed before the same lifecycle and security tests pass.

## Decision

1. Define `oci.Runtime` as the lifecycle contract for images, networks, volumes,
   and containers.
2. Define `oci.Prober` separately so readiness-policy tests do not require a
   daemon or a complete fake runtime.
3. Implement Docker using the official Docker Go SDK, pinned to
   `v28.5.2+incompatible` and API-version negotiation.
4. Keep every Docker socket or daemon operation inside the trusted Go process.
   No sandbox receives a runtime socket.
5. Classify runtime failures using stable `FailureKind` values rather than
   exposing raw Docker errors as verdicts.
6. Keep readiness policy separate from transport mapping. A daemon can be
   reachable yet fail the security policy.
7. Treat removal operations as idempotent for already-absent resources.
8. Default an unspecified container network to `none`; later phases must
   explicitly attach the correct run-scoped network.
9. Disable `AutoRemove` so the orchestrator can inspect exit state and update
   the durable resource ledger.

## Consequences

- Phase 3 and Phase 4 can implement sandbox policy without rewriting Docker
  calls.
- Runtime-policy tests are deterministic and do not need a Docker daemon.
- Docker daemon integration tests can be skip-gated locally and required on
  Linux CI.
- Podman support requires the same contract and integration suite.
- Docker SDK dependency and binary size increase.
- Containers are not yet a complete hostile-code boundary; rootless mode,
  seccomp, resource limits, and network policy are evaluated by readiness checks
  and enforced by later sandbox phases.

## Rejected alternatives

- Mounting the Docker socket into an application or test container: equivalent
  to host privilege escalation.
- Running Docker-in-Docker as the sandbox: adds privileged daemon complexity and
  does not reduce trust.
- Docker CLI parsing: fragile output parsing and no typed lifecycle state.
- Starting with Podman and Docker simultaneously: doubles the security and
  lifecycle test surface before the first implementation is proven.