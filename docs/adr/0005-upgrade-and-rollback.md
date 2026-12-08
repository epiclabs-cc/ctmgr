# ADR-0005 — Upgrade & rollback flow

Date: 2026-12-06
Status: Accepted
Amended: 2026-12-07 — the M4 implementation revises five decisions below
(owner-approved); see [Amended (2026-12-07)](#amended-2026-12-07).
Pull-as-verify replaces the manifest precheck; rollback state is a
`.ctmgr-rollback.env` sidecar; tags entering remote commands are
charset-gated (digest-pinned stacks unsupported); v1 upgrades the
`IMG_TAG` variable only (multi-var `VAR=TAG` upgrades landed 2026-12-08,
per amendment 4 below).

## Context

Upgrading a stack means changing the declared `IMG_TAG` in `.env`, pulling
the new image, and recreating containers. An upgrade path is only
trustworthy if it can be undone; the project owner considers rollback
essential and included it in v1 scope.

## Decision

`ctmgr upgrade <stack> <tag>`:

1. Read the current `IMG_TAG` and record it (for rollback).
2. Verify the requested tag exists on the remote registry before touching
   `.env`.
3. Rewrite `IMG_TAG` in the stack's `.env`.
4. `docker compose pull` then `docker compose up -d`.
5. Verify the running state matches the requested tag.

`ctmgr rollback <stack>` restores the previously recorded `IMG_TAG` and
repeats the pull / `up -d` / verify flow.

Drift (running tag ≠ configured tag) is warned about at upgrade time, per
ADR-0003.

## Consequences

- Rollback state lives on the host's files (the previous tag recorded at
  upgrade time), consistent with the stateless Phase 1 approach — no database
  required.
- Tag-existence verification before rewriting `.env` prevents the common
  "typo'd tag bricks the stack" failure.
- Verification after `up -d` turns silent upgrade failures into explicit
  errors the admin can act on (or roll back from).
- Rollback of multiple generations is out of scope in v1: only the tag
  recorded by the most recent upgrade is restorable.

## Amended (2026-12-07)

The M4 implementation revised five decisions above (owner-approved). The
safety properties the original ADR protected are unchanged; the mechanisms
are simpler and more honest about v1's boundaries.

1. **Verification mechanism — pull-as-verify.** The planned
   manifest-precheck-before-`.env`-edit is replaced: `docker compose pull`
   IS the tag-existence check. The order is now: snapshot `.env` to the
   rollback sidecar, rewrite `IMG_TAG`, `docker compose pull`,
   `docker compose up -d`, verify the running set. A failed pull restores
   `.env` from the sidecar and leaves the stack untouched (the old
   containers keep running; no `up -d` is ever attempted) — the
   "typo'd tag bricks the stack" failure the original Decision §2 guarded
   against cannot happen. The mechanism is simpler and registry-agnostic:
   it works against any registry compose can pull from, with no registry
   API dependency.
2. **Rollback state — a sidecar file.** Rollback state is a **full `.env`
   copy** at a fixed name, `<stack>/.ctmgr-rollback.env`, mode `0600`,
   written before the first edit. Single generation: each upgrade
   overwrites it, so only the most recent upgrade is restorable (as the
   original Consequences already stated). `ctmgr rollback <stack>` restores
   it with a remote `cp` — rollback tags never enter a remote command, so
   no charset gate applies to them — then re-deploys, and **consumes**
   (removes) the sidecar on success. The sidecar is kept on **every**
   rollback failure so the rollback can be re-attempted.
3. **Tag charset gate.** Every tag entering a remote command must match
   `[A-Za-z0-9._-]+`: the new tag the upgrade's sed writes, and the current
   tag checked at preflight. Stacks pinned by digest or carrying a full
   image reference in `IMG_TAG` (values containing `:`) are explicitly
   unsupported in v1 and refuse loudly before anything is changed.
4. **Single-variable boundary.** v1 upgrades the `IMG_TAG` dimension only.
   Services whose compose.yml carries its own image tags are untouched by
   the rewrite; the upgrade output reports which image refs were affected
   and which stayed the same. The editor (`core.SetConfiguredTag`) is
   var-parameterized for this reason; the planned follow-up is multi-var
   upgrades: `ctmgr upgrade <stack> VAR=TAG [VAR=TAG…]` — **landed
   2026-12-08** (owner-approved): the upgrade flow is generalized
   all-or-nothing (per-var preflight before any remote command, ONE
   sidecar snapshot before the FIRST edit, edits in sorted-variable order,
   any edit failure restoring the full `.env` from the sidecar), and
   rollback needs no changes because the sidecar is a full-file copy —
   one `cp` restores every variable at once.
5. **No automatic rollback on verification failure.** As the original
   Decision intended: only the pull-failure undo is automatic. After a
   successful pull, a deploy or verification failure keeps `.env` at the
   new tag and the sidecar in place, and the failure output names
   `ctmgr rollback <stack>` as the recovery path.
