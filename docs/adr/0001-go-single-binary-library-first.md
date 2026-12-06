# ADR-0001 — Go, single binary, library-first packaging

Date: 2026-12-06
Status: Accepted

## Context

ctmgr must be a simple, easy-to-deploy container management tool. Phase 1 is a
CLI only; Phase 2 adds an API daemon and web UI. The project brief calls for a
single binary that is cross-platform and trivially distributable, and the team
wants to avoid rework when the Phase 2 daemon arrives.

## Decision

- Use Go 1.23+ as the language baseline.
- Ship a single static binary; no CGO anywhere, so cross-compilation stays
  trivial (plain `GOOS`/`GOARCH` builds, later GoReleaser).
- Library-first packaging: core logic — stack discovery, remote exec, backup,
  upgrade — lives in `internal/` packages (`internal/core`, `internal/ssh`,
  `internal/backup`, `internal/upgrade`) and is callable as a library. The
  `cmd/` layer is a thin wrapper over that library, so the Phase 2 daemon can
  wrap the same internals without rework.
- Phase 1 is stateless: no SQLite in v1. Live state read over SSH is the
  source of truth. SQLite and the DB layer arrive in Phase 2 with the API
  daemon.
- Prefer the Go standard library. Accepted third-party dependencies:
  - `cobra` for the CLI,
  - an SSH library (e.g. `golang.org/x/crypto/ssh`),
  - a YAML parser (for config).

## Consequences

- Deployment is a file copy; no runtime dependencies beyond SSH and the remote
  `docker compose` CLI.
- The library boundary must be respected in code review: business logic never
  leaks into `cmd/`.
- Phase 1 features that need persistence (e.g. rollback history) must rely on
  the host's files (`.env`, backups) rather than a database until Phase 2.
- No CGO means certain pure-Go alternatives must be chosen for any dependency
  that offers a C-backed implementation.
