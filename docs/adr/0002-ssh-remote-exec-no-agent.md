# ADR-0002 — Remote execution: SSH + remote container engine CLI, no agent

Date: 2026-12-06
Status: Accepted

## Context

ctmgr needs to inspect and manipulate container stacks on a remote Docker
host. The project brief requires that no ctmgr-specific agent be installed on
the container host in v1. The ctmgr host's public SSH key is installed on the
remote host.

## Decision

- ctmgr SSHes to a single configured host and runs the remote container
  engine's CLI: `docker compose` (engine CLI plus compose plugin required on
  the remote host — this is a documented prerequisite, not something ctmgr
  installs).
- "Agentless" means no ctmgr-specific agent; ctmgr is not agentless in the
  sense of needing nothing on the host — SSH access and the docker CLI are
  required.
- Podman support is explicitly deferred until after v1.
- Every remote command must capture stdout, stderr, and the exit code.
  Failures surface with actionable error messages that include the failing
  command and relevant stderr output.

## Consequences

- Zero installation footprint on the container host beyond standard SSH.
- Behavior depends on the remote engine CLI's output format; parsing of
  `docker compose ps` / `inspect` output must tolerate version differences
  (prefer `--format json` where available).
- A `ctmgr host check` command probes connectivity and engine CLI presence so
  misconfiguration is detected early with a clear error.
- Podman parity (e.g. compose behavior differences) is out of scope until
  after v1; no abstraction should over-commit to it prematurely, but the
  command-runner interface keeps the door open.
