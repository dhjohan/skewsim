# Hardened sandbox security

This document describes the sandbox contract implemented for Phase 2 Step 3.
The sandbox layer prepares hardened container infrastructure; it does not yet
execute repository build commands, PostgreSQL, migrations, or the version-skew
matrix.

## Policy boundary

`internal/sandbox` defines `SandboxSpec` and compiles it into the runtime-neutral
`oci.ContainerSpec`. The spec intentionally omits privileged mode, capability
additions, security options, network selection, mount targets, host bind
sources, devices, and Docker-specific settings. Those are fixed policy values.

Policy failures are classified `SANDBOX_POLICY_VIOLATION` before the runtime is
contacted. Daemon connectivity failures retain their own stable classification
and are never treated as sandbox policy or compatibility results.

## Required container hardening

Every compiled container:

- runs as an explicit numeric non-root `uid:gid`;
- uses a read-only root filesystem;
- drops all capabilities;
- sets `no-new-privileges:true`;
- relies on the daemon's default seccomp profile;
- has finite and bounded CPU, memory, and PID limits;
- has no TTY, no privileged mode, and no automatic removal;
- uses a per-run internal network rather than host, default, or shared
  container namespaces.

Initial bounds:

- CPU: greater than 0 and at most 4.
- Memory: greater than 0 and at most 4 GiB.
- PIDs: greater than 0 and at most 512.
- Temp and scratch filesystems: greater than 0 and at most 512 MiB each.

## Filesystem policy

| Host role | Container target | Access |
|---|---|---|
| Source snapshot | `/workspace/source` | Read-only bind |
| Shared cache | `/cache/<name>` | Read-only bind |
| Temporary filesystem | `/tmp` | Bounded writable tmpfs |
| Scratch filesystem | `/workspace/scratch` | Bounded writable tmpfs |

All bind mounts use `rprivate` propagation. Source and cache host paths must
resolve inside their trusted roots and be existing directories. Docker socket
paths, protected runtime paths, duplicate or nested mount targets, and writable
bind mounts are rejected.

Both writable filesystems use `noexec`, `nosuid`, `nodev`, and `mode=1777`.
Shared caches are immutable under this policy; cache population is a separate
trusted concern and must not make repository-execution code able to modify
shared cache content.

## Environment policy

The sandbox never copies `os.Environ()`. Fixed defaults are:

- `PATH=/usr/local/bin:/usr/bin:/bin:/usr/local/go/bin`
- `HOME=/workspace/scratch/home`
- `TMPDIR=/tmp`
- `GOTOOLCHAIN=local`

An explicit spec may override a fixed default only with a policy-approved
value, and may set the following additional keys:

- `LANG`
- `LC_ALL`
- `GOCACHE`
- `GOMODCACHE`
- `GOPATH`
- `PIP_CACHE_DIR`

`PATH` components are restricted to the sandbox allowlist. Path-valued
variables must resolve inside scratch or temp, never source or shared cache.
Invalid values are reported by variable name, not value.

## Runtime readiness

`Prepare` requires an explicit readiness policy. Production callers should use
`sandbox.UntrustedExecutionReadinessPolicy()`.

The policy must require:

- Linux containers.
- Seccomp support.
- PID limit support.
- Memory limit support.

Preparing for production untrusted execution also uses the strict policy's
Linux-host and rootless daemon requirements. Tests may relax only the optional
rootless control on rootful CI runners while retaining every sandbox-mandated
control.

A failed readiness check prevents image pulling, network creation, and
container creation. It does not produce a compatibility verdict.

## Run-state integration

`Prepare` ensures the image, creates one internal network, and creates one
container. Both creation calls are recorded in the durable resource ledger
before the runtime call is made.

Cleanup runs through `Run.Close`. The durable reconciliation order is:

1. containers;
2. networks;
3. volumes;
4. images.

Within a class, the newest ledger entry is reconciled first. This prevents a
network from being removed while a container is still attached.

## Not implemented by this phase

This phase deliberately does not implement:

- repository build command execution;
- log collection, retention limits, or result interpretation;
- PostgreSQL, migrations, roles, templates, or database readiness;
- dependency cache population;
- compatibility verdicts or false `PASS` outcomes.

Those require later phases and must not be inferred from sandbox preparation
success.

## Verification

Local and CI verification includes:

- unit tests for spec validation, compilation, mount policy, environment
  policy, ledger interaction, and cleanup order;
- Docker adapter defense-in-depth tests using an unreachable socket;
- real Linux Docker integration tests gated by `SKEWSIM_TEST_DOCKER=1` that
  prove escape-related invariants both inside the container and at the engine
  configuration level.

Real Docker integration runs only on Linux hosts. GitHub-hosted runners may use
a rootful daemon; that environment tests container controls but does not claim
production rootless readiness.