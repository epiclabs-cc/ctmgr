# ADR-0013 — Phase 2: `ctmgr serve`, the daemon, and its storage

Date: 2026-12-08
Status: Accepted (owner-approved Phase 2 spec)

## Context

Phase 1 (v0.1–v0.2, ADRs 0001–0012) delivered a stateless CLI: every
operation is a foreground command over SSH, state lives in the remote
stack tree (compose files, `.env`) and in local backup tarballs, and
multi-generation rollback is carried by the `.ctmgr-rollback.env` sidecar
([ADR-0005](0005-upgrade-and-rollback.md)). The project brief's Phase 2
turns ctmgr into a *daemon era* tool: an API and dashboard, application
auth ([ADR-0007](0007-auth-deferral.md) deferred it until there was
something to protect), persistent state/history, and scheduled backups.

What had to be decided: what the daemon owns versus what stays CLI-first,
how one process can serve both an API and a web UI without reworking the
library ([ADR-0001](0001-go-single-binary-library-first.md)), where
persistent state lives, how users and sessions authenticate, what the
daemon listens on and how TLS happens, whether multi-host survives
([ADR-0012](0012-multi-host.md)), how backups get scheduled, how RelWatch
fits in as a *consumer* relationship, and how install.sh changes for a
long-running process.

## Decision

- **What the daemon owns: visibility and unattended operation.** `serve`
  exists to (a) make stack state visible without SSH access — a browser
  pointed at the dashboard answers "what is running and is it drifted?"
  from anywhere the daemon is reachable — and (b) run things *unattended*
  that the CLI today requires a human to type: scheduled backups. It does
  NOT become the primary way to perform destructive or state-changing
  flows: upgrades and rollbacks stay CLI-first in v0.3.0 — no
  browser-triggered upgrade/rollback, deliberately. A dashboard button
  that rewrites production `.env` files is the kind of power that should
  at minimum require a shell on the control host.
- **Architecture: one process, two faces, wrapping `internal/`.** `serve`
  is a single Go binary serving both a JSON API under `/api/v1` and a
  server-rendered HTML dashboard — Go `html/template`, no SPA toolchain,
  no node, single-binary and static-build posture preserved
  ([ADR-0011](0011-publishing-and-self-update.md)). Both faces are thin
  handlers over the same `internal/` packages the CLI uses
  (core/backup/upgrade/store): ADR-0001's library boundary was kept for
  exactly this — the daemon is a second front end, not a fork.
- **Storage: SQLite via `modernc.org/sqlite`, in one file next to the
  config's home.** The daemon's tables are: `users`, `sessions`,
  `backup_runs`, `upgrade_runs`, `rollback_generations`, and `schedules`.
  Config (`config.yaml`) and secrets (`.env`, `CTMGR_SSH_KEY`) STAY
  file-based — the DB is operational state and history, not
  configuration. The driver is `modernc.org/sqlite`, the pure-Go SQLite
  (transpiled C, no CGO): this preserves BOTH hard constraints the v1
  build bought — `CGO_ENABLED=0` static binaries and the musl/Alpine
  container compatibility (the popular `mattn/go-sqlite3` is cgo and
  would break both, so the driver choice is effectively forced).
  `golang.org/x/crypto/argon2` (x/crypto already allowed) does password
  hashing; `golang.org/x/term` (x-family, same allowlist) reads
  hidden-input passwords for `ctmgr user add`. The Phase 2 scheduling work
  adds `robfig/cron/v3` (v3.0.1) — accepted Phase 2 addition to the
  dependency allowlist: hand-rolling a correct 5-field cron parser and
  next-run calculator is bug-prone in exactly the ways a scheduler must
  not be (field ranges, leap years, day-of-month/day-of-week OR semantics),
  and the library is pure Go, so the no-CGO posture is preserved (it
  appears in `go.mod` beside the SQLite driver; ADR-0001's "prefer the
  standard library" rule yields to "correctness over hand-rolled" here,
  the same trade the YAML parser made in Phase 1).
- **Auth: argon2id users, admin bootstrap via CLI, serve refuses zero
  users.** Passwords are hashed argon2id (never stored plaintext); the
  admin bootstrap is the CLI command `ctmgr user add <username> --admin`
  (interactive hidden-input prompt, or `--password-stdin` for scripting)
  — user management NEVER goes through the browser in this design. The
  daemon refuses to start with zero users in the DB: an unauthenticated
  open dashboard is a misconfiguration, not a default. Sessions: the
  dashboard uses session cookies (HttpOnly, SameSite, expiry); the API
  uses bearer tokens. Password change, password reset, and audit details
  follow when the handlers land.
- **Listening: `127.0.0.1:8080` by default, override with config or
  `--listen`; TLS is the reverse proxy's job.** The default bind is
  loopback so a bare install exposes nothing externally. Exposing the
  dashboard beyond localhost is done behind a reverse proxy (nginx/Caddy
  container or host) that terminates TLS — ctmgr itself never speaks TLS
  in v0.3.0, and the deployment guide documents this loudly. A
  `--listen`/`serve.listen` override exists for operators who know what
  they are doing (e.g. binding a LAN address behind their own proxy).
- **Multi-host from day one.** The daemon serves EVERY host in the
  config ([ADR-0012](0012-multi-host.md)) — the dashboard shows all
  hosts' stacks, and per-host views use the existing `HostView` seam.
  No re-work of the Phase 1 host model is needed.
- **Backup scheduling: DB schedules, cron-validated, a tick loop, and a
  run-on-next-start opt-in.** Schedules are rows (`host`, `stack` or
  host-wide-NULL, `cron` expression, `enabled`,
  `run_on_next_start`), validated against the cron syntax at write time.
  The daemon runs a tick loop (cron evaluation, one backup at a time
  through the same `internal/backup` path the CLI uses, results into
  `backup_runs`). `run_on_next_start` covers the laptop/desktop pattern
  where the daemon is off at the scheduled time: the next daemon start
  runs the missed backup once, then clears the flag.
- **RelWatch read-integration (optional).** If `serve.relwatch.url`
  (+ optional token) is configured, the dashboard/API gain an AVAILABLE
  column fed by RelWatch's existing JSON API (RelWatch already tracks
  OCI registry tags across providers — ctmgr consumes, never
  duplicates). A missing/unreachable RelWatch degrades the AVAILABLE
  field to ABSENT: it is never an error and never blocks anything.
- **Trust boundary: no upgrade/rollback API endpoints in v0.3.0.** The
  API's write surface is limited to what the daemon owns (users,
  sessions, schedules, and reads); state-changing stack flows keep
  requiring the CLI and therefore a shell on the control host. When
  browser-triggered upgrades arrive later, they arrive with their own
  threat model (CSRF, confirmation, audit) — not by adding a route.
- **install.sh grows daemon support.** The installer detects systemd vs
  OpenRC and installs the matching service unit; the binary download is
  checksum-verified; the daemon runs as a dedicated operator user
  (`SUDO_USER` or `--user`). OpenRC's unit uses
  `command_background`/`command_user` (no supervisor built in).
  `install.sh --uninstall` removes the unit and the binary (disabling
  the service first when running as root); the operator's data is left
  untouched — the operator decides about their home-directory data.

## Consequences

- The single-binary, no-CGO, musl-compatible build posture survives
  Phase 2 (pure-Go SQLite + stdlib templates + x/crypto + x/term — all
  inside the dependency allowlist of [ADR-0001](0001-go-single-binary-library-first.md)).
- ctmgr gains a persistent file (the SQLite DB) — the first Phase 1
  non-tarball state. It must be included in backup/restore thinking for
  the control host itself; it lives under `~/.local/share/ctmgr/` by
  default, and its location is configuration (`serve.db`).
- The daemon is the second consumer of the `internal/` library —
  validation of ADR-0001's boundary claim, and a forcing function for
  any seam the CLI hid.
- Scheduling makes `internal/backup` reachable from a long-running
  process: its context-cancellation and per-stack isolation
  ([ADR-0004](0004-backup-model.md)) now matter across calls, not just
  within one CLI run.
- Phasing: the foundation lands first (store package, schema, user CLI,
  config `serve:` block), then handlers, then scheduling, then RelWatch.
  Each pass keeps the CLI gate green and the CLI behavior unchanged.

## Amendment — 2026-12-09: wildcard listens fail closed on the Host guard (v0.3.1)

The "Listening" decision above predates the Host-header allowlist the
v0.3.0 security review added (CWE-346/350, DNS rebinding): every request
whose Host header names nothing the daemon answers is refused with 421
before anything else runs. That guard derived one extra allowed host from
the configuration: the host component of `serve.listen`, when non-loopback
— a deliberate wider bind was treated as an exposure decision, so clients
addressing the daemon by that address were expected.

That derivation is meaningless for a WILDCARD bind ("0.0.0.0:8080",
"[::]:8080", "*:8080"): its host component names every interface, no real
request's Host can ever equal it, and the owner-reported consequence was
that browsing to `<host-ip>:8080` was answered 421 `{"error":"not found"}`
on every name. The amendment (v0.3.1):

- **Wildcard listens derive NO allowed host — fail closed.** With a
  wildcard bind the allowlist is the loopback names plus
  `serve.allowed_hosts` entries, nothing else. This is the correct
  posture by construction: a wildcard bind exposes the daemon to every
  interface, so the operator must deliberately name the hosts that may
  reach it. A wildcard listen with no `allowed_hosts` entries serves
  loopback-Host clients only — deliberate, not a bug — and the serve
  banner says so (`(non-loopback access requires serve.allowed_hosts
  entries)`) when it starts that way.
- **The guard's 421 body is actionable, and never echoes the Host
  value.** Rejected requests get
  `host header not allowed — add the address to serve.allowed_hosts or
  access via localhost` (JSON `{"error": …}`). The rejected name is
  attacker controlled and must not appear in a response the operator's
  browser renders; the old body (`"not found"`) gave the operator of the
  legitimate-but-unlisted Host no path forward.
- **Non-loopback, non-wildcard listens keep the pre-amendment behavior**:
  a named LAN IP or interface bind still allows clients to address the
  daemon by that address, unchanged.
- **`serve.allowed_hosts` entries may be CIDR prefixes** ("192.168.1.0/24",
  IPv4 or IPv6) alongside host names: a CIDR entry matches IP-literal Host
  headers only, via prefix containment — it admits the direct,
  browse-by-IP posture and opens nothing for domain Hosts. The guard
  remains rebinding-safe by construction: it matches the Host STRING (an
  IP literal is checked against the prefixes; a domain Host is only ever
  string-compared) and performs no DNS resolution, and a rebind attack
  always presents the attacker's own domain — which no CIDR entry can
  match and which the operator must list explicitly to allow.

Deployment guidance: see the daemon section (§13) of the deployment guide
— the recipe for non-loopback dashboard access is either
`serve.allowed_hosts` entries or the reverse-proxy pattern.
