# ADR 0012: Hardened sandbox policy

- Status: Accepted
- Date: 2026-12-08

## Context

The Docker adapter already rejected privileged containers, host networking,
unsafe bind propagation, and missing resource limits, but it still accepted
definitions that root users, writable root filesystems, missing capability
drops, unconfined security controls, arbitrary mounts, environments, networks,
or unbounded writable filesystems could weaken. Those selection rules had to
be enforced above the runtime boundary so later execution phases cannot bypass
them accidentally, and so a rejected definition is never mistaken for a daemon
failure.

## Decision

### One trusted policy layer

`internal/sandbox` defines `SandboxSpec` and compiles it into the existing
runtime-neutral `oci.ContainerSpec`. The spec intentionally omits privileged
mode, capability additions, security options, network selection, mount targets,
host bind sources, and Docker-specific escape hatches. The compiled container
uses only fixed policy values.

### Required hardening

Every compiled container:

- runs as an explicit numeric non-root `uid:gid`;
- uses a read-only root filesystem;
- drops all capabilities;
- sets `no-new-privileges:true`;
- relies on the daemon's default seccomp profile;
- has finite CPU, memory, and PID limits;
- has no TTY, no privileged mode, and no automatic removal.

Policy validation happens before container creation. Invalid specifications are
classified `SANDBOX_POLICY_VIOLATION`, never as `OCI_RUNTIME_UNAVAILABLE`.

### Filesystem policy

- Source is mounted read-only at `/workspace/source`.
- Shared caches are mounted read-only at `/cache/<name>`.
- `/tmp` and `/workspace/scratch` are the only writable directories.
- Both writable directories use bounded `tmpfs` with `noexec`, `nosuid`,
  `nodev`, and mode `1777`.
- Source and cache host paths must resolve inside their trusted roots.
- Bind propagation is restricted to `rprivate`.
- Docker socket paths are rejected.

### Environment policy

The sandbox never inherits the host environment. It applies fixed defaults for
`PATH`, `HOME`, `TMPDIR`, and `GOTOOLCHAIN=local`, and permits only an explicit
allowlist of build-cache variables. `PATH` components are restricted, and
cache-related paths must be inside scratch or temp, never source or cache.
Rejected values are reported by key, not value, so environment data is not
leaked into reports.

### Networking and lifecycle

`Prepare` creates one internal bridge network per run, disables IPv6, and
attaches containers only to that network. Host networking, default networking,
and container-sharing network modes are rejected. Resource creation is recorded
in the durable run ledger before the runtime call is made.

Cleanup runs through `Run.Close`, in dependency order: containers, networks,
volumes, images; newest ledger entry first within each class.

## Consequences

- Runtime policy is enforced above the Docker SDK rather than in each later
  execution phase.
- Failed specifications remain configuration/security failures, not false
  compatibility results.
- The trusted layer remains small and deterministic, with no repository code
  executed by it.
- Runtime readiness must still be explicitly chosen. Production callers use
  `sandbox.UntrustedExecutionReadinessPolicy()`; tests may relax only the
  optional rootless control while retaining seccomp and resource controls.

## Rejected alternatives

- Exposing `HostConfig` or raw Docker security options to callers: recreates
  the bypass risk the sandbox exists to prevent.
- Making host directories writable for builds: destroys source and cache
  immutability.
- Using the host Docker daemon environment by default: leaks credentials and
  build-machine state.