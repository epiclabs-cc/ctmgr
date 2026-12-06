# ADR-0005 — Upgrade & rollback flow

Date: 2026-12-06
Status: Accepted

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
