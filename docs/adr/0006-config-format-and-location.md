# ADR-0006 — Config format & location

Date: 2026-12-06
Status: Accepted

## Context

ctmgr needs to know which container host to talk to, where stacks live, and
per-stack settings such as backup mode and retention. Phase 1 targets a
single container host; multi-host is a possible future need but not designed
around now.

## Decision

- Configuration is YAML at `~/.config/ctmgr/config.yaml`.
- v1 supports a single host entry. Multi-host support, if it comes later, is
  a config-list change — not a factor in current design.
- Environment-variable overrides for secrets and paths (e.g. SSH key path),
  so secrets never need to live in the config file.
- Per-stack configuration (backup mode, retention, etc.) lives in the same
  file, in per-stack sections.

## Consequences

- One file, one host: config is trivial to write, review, and validate in
  M1 (`ctmgr host check` will surface config problems early).
- The config schema should keep the host entry in a place that maps naturally
  to a list later, without building list-handling UI/schema complexity now.
- Env-var override behavior must be documented so admins know which values
  win.
- YAML parsing adds one third-party dependency (accepted in ADR-0001).
