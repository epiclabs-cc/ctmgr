# ADR-0004 — Backup model: live tar vs stop-tar-start

Date: 2026-12-06
Status: Accepted

## Context

Backups are a primary ctmgr feature. Stacks have different consistency needs:
stateless stacks can be tarred live, while databases need either their own
dump tools or a stopped-stack backup. The brief specifies tar-based backups,
SCP pull to the ctmgr host, and retention policies on both hosts.

## Decision

Two backup modes per stack, configurable:

- **Live tar** (default): tar the stack directory (including `.env`) while
  the stack keeps running. Fast, best-effort consistency. Documented caveat:
  running databases backed up this way should be restored via their own dump
  tools, not by restoring the tarball alone.
- **Stop-tar-start**: `docker compose stop`, tar, then `docker compose up -d`
  and verify. If the restart fails, retry `up -d` and report loudly. The
  tarball is the safety net; a stack left down must never be silent.

Naming and transfer:

- Tarball name: `containerhost-hostname_stack-name_YYYYMMDD-HHmm.tar.gz`.
  Lexical sort by name equals chronological order within a day.
- Tarballs are created on the container host and pulled over SCP to a local
  backup directory on the ctmgr host.

Retention:

- Container host: keeps 7 daily backups per stack by default, configurable
  per stack.
- ctmgr host: keeps everything pulled in v1 — no local auto-delete.

Security:

- **Tarballs contain plaintext secrets from `.env`.** Enforce `0600`
  permissions on pulled tarballs and document the risk prominently.

## Consequences

- No database-aware backup logic in v1; correctness for databases rests on
  the stop-tar-start mode or external dump tooling, which must be documented.
- Restart failures after stop-tar-start need careful, loud error handling in
  the implementation and tests.
- Unlimited local retention keeps v1 simple but pushes disk management onto
  the admin until a later policy change.
