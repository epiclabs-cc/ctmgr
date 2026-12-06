# ADR-0003 — Stack discovery & conventions

Date: 2026-12-06
Status: Accepted

## Context

ctmgr needs a predictable way to find stacks and determine which image
version each stack declares versus what is actually running. The project
brief establishes directory and file conventions for stacks on the remote
host.

## Decision

- Stacks live under a configurable remote directory (default `containers/`),
  one directory per stack.
- Each stack directory contains a compose file: `compose.yml` is the default;
  `docker-compose.yml` is also accepted.
- Each stack directory contains a `.env` file with a standardized `IMG_TAG`
  variable holding the declared image version. This promotes explicit image
  tags over `latest`.
- v1 assumes simple bind mounts inside each stack directory; volume-plugin or
  external-storage layouts are out of scope for v1.
- Drift between the configured `IMG_TAG` and the running image is surfaced by
  `ctmgr status` (drift flag) and warned about during upgrades. Drift is
  never silently auto-corrected by ctmgr.

## Consequences

- Users must follow the directory/`.env` conventions for a stack to be
  managed; this is documented as a requirement, not auto-migrated.
- Stack discovery is a simple directory scan — cheap, stateless, and easy to
  unit-test with a mock command runner.
- Running image tags/digests are read live via `docker compose ps` /
  `inspect`, so `status` always reflects reality rather than a cached record.
