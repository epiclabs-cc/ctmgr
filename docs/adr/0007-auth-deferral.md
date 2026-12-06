# ADR-0007 — Auth deferral: no application-level auth in Phase 1

Date: 2026-12-06
Status: Accepted

## Context

The project brief calls for an auth system with an admin bootstrap CLI
command. In Phase 1, ctmgr is a local CLI operated by the admin who already
owns SSH access to the container host — there is no API surface to protect
yet. Phase 2 adds an API daemon and web UI.

## Decision

- No application-level authentication in Phase 1. A local CLI operated by the
  admin who owns the SSH keys needs none.
- Admin bootstrap (`ctmgr user add`) and application authentication arrive in
  Phase 2, together with the API and web UI that make them necessary.
- Authentication in v1 is SSH key access to the container host: the ctmgr
  host's public key must be installed on the remote host (per ADR-0002).

## Consequences

- Phase 1 stays small: no user store, sessions, or password handling while
  there is nothing to authenticate to.
- Security posture in v1 rests entirely on SSH key hygiene on the ctmgr host;
  the 0600 handling of secret-bearing backups (ADR-0004) is part of that
  posture.
- When Phase 2 adds the API, user/auth design should start fresh rather than
  inheriting assumptions from the CLI-only phase.
