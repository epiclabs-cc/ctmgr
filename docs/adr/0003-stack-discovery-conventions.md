# ADR-0003 — Stack discovery & conventions

Date: 2026-12-06
Status: Accepted (amended 2026-12-08)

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

## Amendment — 2026-12-08: stopped stacks are their own state (not drift)

The original "empty running set is drift" rule turned out to conflate two
different situations: a stale running tag (a real drift, worth warning
about) and a stack that is simply not running (deliberate `docker compose
stop`, a never-deployed project, a crashed-but-exited container set). The
latter is not a mismatch — there is nothing running to mismatch.

- The status probe now asks compose for **all** of the project's
  containers: `docker compose ps -a --format json` (not the running-only
  `ps`). A deliberately stopped stack must be visible as its own state,
  not hidden behind an empty probe.
- A container counts as running only when compose reports
  `"State":"running"`. A container with no State field is treated as **not
  running** (status would rather say STOPPED than claim a healthy running
  set it cannot see).
- New status state **STOPPED**: no container of the project is running
  (exited containers present, or none at all). Informational like OK and
  drift — `status` exits 0. The RUNNING column shows the **last-run
  image** (the first container `ps -a` reports) so the operator can see
  what the stack ran before it stopped.
- Drift is now a **running mismatch only**: some container is running, and
  no running image ends in `:<IMG_TAG>`. An exited container can never
  rescue or cause drift.
- Upgrade/rollback flows switch their drift-advisory probe to the same
  `ps -a` command; their post-deploy **verification** stays running-only
  (`ps`), since a stopped stack must never verify as deployed.

Everything else in this ADR (directory conventions, `IMG_TAG`, the
never-auto-correct rule) is unchanged.
