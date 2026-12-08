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

## Amendment — 2026-12-08: drift is per tracked variable

The v0.2.0 multi-var upgrades (`ctmgr upgrade <stack> VAR=TAG …`) made the
single-`IMG_TAG` drift rule stale: a stack whose compose file interpolates
`IMG_TAG` *and* `DB_TAG` (plus more) declares several image versions, but
status compared only `IMG_TAG` against the running set — a stale `DB_TAG`
was invisible to `ctmgr status`, the exact blind spot upgrades had just
learned to edit.

- **Tracked variables** = the `${VAR}` references the stack's compose file
  interpolates **and** its `.env` defines (the intersection;
  `core.UsedVars` supplies the referenced set via one `grep -oE` over the
  compose file, no compose invocation). Compose references a variable
  `.env` does not define → an informational Note, not a state change.
- **Configured** now means **at least one tracked variable** — not merely
  an `IMG_TAG` assignment. A db-only stack driven by `DB_TAG` is
  CONFIGURED without any `IMG_TAG`; a stack whose compose file references
  no variables at all stays UNCONFIGURED exactly as before.
- **Per-var drift rule** (the heuristic, running-mismatch-only per the
  previous amendment): a tracked variable is *satisfied* iff some RUNNING
  image reference ends in `:` + its value (last-colon semantics, so a
  registry port never masquerades as a tag). Any tracked variable
  unsatisfied → DRIFT (the detail names the stale variables); all
  satisfied → OK.
- **Pinned services never drift** — the rule is over *tracked variables*,
  so a service pinned to a literal image (`image: nginx:1.27.4`, no
  `${VAR}` interpolation at all) is never flagged: nothing is tracked
  about it. The same holds for a tracked variable whose `.env` value is
  empty: it cannot participate in the comparison and is noted
  (`VAR=: no value in .env`), never failed by itself.
- **Digest-pinned *references* still always DRIFT**: a running
  `image@sha256:…` can never end in `:<tag>` — an intentional, documented
  consequence of the suffix rule, unchanged from v0.1.x.
- **STOPPED rows claim no per-var drift**: the per-var computation runs
  over the RUNNING set only, and a stopped stack has none — "not running"
  remains its own state.
- **The single-variable case stays byte-identical to v0.1.x**: when the
  only tracked variable is `IMG_TAG`, the row keeps the legacy detail
  wording and gets no per-variable lines (the CONFIGURED column already
  shows the `IMG_TAG` value). Multi-var rows additionally render one
  `↳ VAR=value: satisfied/…` line per tracked variable other than
  `IMG_TAG`.

A failed compose-variable scan is the one soft failure: the row falls back
to the IMG_TAG-only check (the v0.1.x semantic) and carries a Note saying
so — an old compose file that references no variables must not blind
status. Everything else in this ADR, including the never-auto-correct
rule and the running-mismatch-only drift definition, is unchanged.

## Amendment — 2026-12-08: the IMG_TAG* variable-naming convention

The per-var amendment made "referenced ∩ defined" the tracked set — which
worked until a real stack (tandoor) referenced image **NAME** variables
(`IMG_NAME_WEB`, `IMG_NAME_DB`) that its `.env` also defined. Those became
"tracked", and status manufactured **permanent false drift**: an image
name like `tandoor/recipes` can never end in `:<tag>`, so the row could
never be OK. The tracked set needed a shape, not just an intersection.

- **The convention**: a ctmgr-managed tag variable is `IMG_TAG` exactly, or
  `IMG_TAG_<SUFFIX>` (case-sensitive; the suffix may hold letters, digits,
  and underscores — `IMG_TAG_DB`, `IMG_TAG_REDIS`, `IMG_TAG_WEB2`).
  `core.IsTagVar` is the one predicate; both the status layer and the
  upgrade preflight gate on it.
- **Status**: tracked = referenced ∩ defined ∩ convention-matching. A
  referenced+defined variable that fails the convention — an image NAME
  like `IMG_NAME_DB`, a port, a setting — is an informational Note
  (`IMG_NAME_DB: not tracked (naming convention: IMG_TAG*)`), never
  compared against the running images, never a drift cause by itself. A
  stack driven only by non-convention variables is UNCONFIGURED with an
  actionable detail naming the convention, so the fix (rename the tag vars
  to `IMG_TAG_<SUFFIX>`) is discoverable; image-NAME neighbors of a
  tracked `IMG_TAG` never disturb the OK row.
- **Upgrade**: `VAR=TAG` pairs are accepted **only** for
  convention-matching variables. `ctmgr upgrade web IMG_NAME_DB=postgres`
  is refused before any remote command with
  `refusing to upgrade: variable "IMG_NAME_DB" is not a ctmgr-managed tag
  variable (naming convention: IMG_TAG or IMG_TAG_<SOMETHING>); nothing
  was changed` — the same false-drift argument, applied to rewrites.
- **Existing `.env` files keep working**: `DB_TAG` and friends were never
  a convention, but stacks using them lose drift visibility and
  upgradeability until renamed (`DB_TAG` → `IMG_TAG_DB`); status's note
  and the upgrade refusal both point at the convention by name.

Everything else in this ADR — the per-var drift rule, the stopped-state
amendment, and the never-auto-correct rule — is unchanged.
