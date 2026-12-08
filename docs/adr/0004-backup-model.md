# ADR-0004 — Backup model: live tar vs stop-tar-start

Date: 2026-12-06
Status: Accepted
Amended: 2026-12-07 — tarball naming gains an optional `_<TZ>` suffix (see
Naming and transfer); retention accepts both name formats.
Amended: 2026-12-07 — the LOCAL backup dir is host-major:
`<backup.dir>/<hostname>/<stack>/`. The hostname level matches the hostname
already embedded in every tarball name (same sanitized value, one source —
dir and filename always agree; when hostname resolution falls back to the
sanitized host address, the directory uses the same fallback). Rationale:
the local dir is where backups from multiple container hosts aggregate, so
the hierarchy is pre-built for them; the REMOTE layout is unchanged — it is
per-host by construction (each container host has its own `remote_dir`).
Consequence: local files under the legacy `<backup.dir>/<stack>/` layout
become invisible to `ctmgr list` and must be moved manually:
`mkdir -p ~/backups/ctmgr/<hostname> && mv ~/backups/ctmgr/<stack> ~/backups/ctmgr/<hostname>/`.
Amended: 2026-12-08 — local retention arrives in v0.2.0 as
`backup.keep_local` (per-stack override supported). The default is `0` =
UNLIMITED local retention, exactly the v0.1.x posture: pruning only ever
happens by explicit opt-in, so upgrading must never start deleting backups
on its own. When set, the pulled copies under
`<backup.dir>/<hostname>/<stack>/` are pruned oldest-first with the same
anchored `<host>_<stack>_<timestamp>.tar.gz` regex discipline as the remote
prune — a name that does not match exactly this host+stack pair is never a
candidate, so foreign files, other stacks, and other hosts are immune; a
non-regular entry wearing a matching name is skipped loudly, never removed.
See Retention below.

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

- Tarball name:
  `<containerhost-hostname>_<stack-name>_<YYYYMMDD>-<HHmm>[_<TZ>].tar.gz`.
  Lexical sort by name equals chronological order within a day. An
  optional `_<TZ>` suffix records the configured `backup.timezone` in one
  of three forms: configured `UTC` → the literal `UTC`; configured IANA
  name → the name with `/` replaced by `-`, reduced to the charset
  `[A-Za-z0-9+-]` (e.g. `Europe/Berlin` → `Europe-Berlin`); configured
  `local` → the timestamp's UTC offset, `+HHMM`/`-HHMM` (e.g. `+0100`).
  A label that reduces to nothing falls back to the offset form.
- Tarballs are created on the container host and pulled over SCP to a local
  backup directory on the ctmgr host.

Retention:

- Container host: keeps 7 daily backups per stack by default, configurable
  per stack. The retention matcher accepts names with AND without the
  `_<TZ>` suffix, so backups made before the suffix existed (legacy
  no-suffix names) are still matched and pruned. Caveat: across a
  timezone-config change, lexical order within the same minute is decided
  by the suffix characters (the legacy name's `.` sorts before every
  suffix's `_`), not chronology — same-minute duplicates are refused at
  creation, so this only affects mixed histories, never correctness.
- ctmgr host: keeps everything pulled by default — `backup.keep_local`
  defaults to `0` = unlimited, the v0.1.x posture (no local auto-delete);
  an explicit `keep_local: N` (v0.2.0, per-stack override supported) opts
  that stack into pruning the pulled copies under
  `<backup.dir>/<hostname>/<stack>/` to the newest N, oldest-first. The
  same anchored naming-regex discipline as the container-host prune holds:
  only names matching exactly this hostname/stack pair are candidates, and
  a non-regular entry wearing a matching name is skipped with a warning,
  never removed. Pruning is pure filesystem work on the control host (no
  SSH), and every prune hiccup is a warning, never a backup failure.

Security:

- **Tarballs contain plaintext secrets from `.env`.** Enforce `0600`
  permissions on pulled tarballs and document the risk prominently.

## Consequences

- No database-aware backup logic in v1; correctness for databases rests on
  the stop-tar-start mode or external dump tooling, which must be documented.
- Restart failures after stop-tar-start need careful, loud error handling in
  the implementation and tests.
- Unlimited local retention is the DEFAULT (`keep_local: 0`) and keeps v0.1.x
  simple; it pushes disk management onto the admin until they opt into
  `keep_local: N` (v0.2.0, ADR-0004 amended 2026-12-08), which brings the
  local story in line with the remote one.
