# ctmgr — TODO

## Completed — v0.1.1 (2026-12-07)

### M0 — Scaffolding
- [x] git init (SHA-256, matching the remote) + README stub + .gitignore; pushed to epiclabs-cc/ctmgr; Apache-2.0 LICENSE came from the remote's initial commit
- [x] go.mod (github.com/epiclabs-cc/ctmgr, go 1.26.0), project layout (cmd/ctmgr, internal/{core,ssh,backup,upgrade})
- [x] CI skeleton (GitHub Actions: golangci-lint + build/vet/test on push and PR)
- [x] Owner: clone mattpocock/skills to ~/dev/skills/mattpocock-skills + register in global opencode.json skills array (global install, outside repo)
- [x] Run setup-matt-pocock-skills once in this repo (local-file ticket tracker for now)
- [x] Remove obsolete empty skills/ dir at project root
- [x] Write ADRs 0001–0009 (see docs/adr/)

### M1 — Core & SSH layer
- [x] Config file load/validate (YAML, single host) — strict decoding with file+line context, actionable validation errors, `~` expansion, `CTMGR_SSH_KEY` override
- [x] SSH client: key auth, remote command exec with captured stdout/stderr/exit code — strict known_hosts verification, no blind TOFU, ctx-cancellable
- [x] Mockable command-runner interface (for unit tests) — `ssh.Runner`, implemented by `*ssh.Client`, faked in core tests (ADR-0008)
- [x] `ctmgr host check` — connectivity + engine CLI presence probe (whoami, docker, docker compose, stacks-dir warning)

### M2 — Stack discovery & status
- [x] Scan stacks dir (configurable, default `containers/`) for compose.yml/docker-compose.yml — quoted ls -1 + per-candidate file probe, compose.yml preferred, missing dir → actionable sentinel
- [x] Parse .env → IMG_TAG; read running image digests via docker compose ps / inspect — untrusted-input parsing (quotes/CRLF/export/last-wins); compose ps --format json, array + NDJSON shapes, last-colon image rule
- [x] `ctmgr status` — table: stack, configured tag, running tag(s), drift flag — drift = no running image ends in :IMG_TAG; drift exits 0, unconfigured/error exit 1; --stack filter
- [x] Status STOPPED state (M2 polish, 2026-12-08, [ADR-0003 amendment](docs/adr/0003-stack-discovery-conventions.md)) — the status probe now asks compose for ALL containers (`docker compose ps -a --format json`, both output shapes still accepted): a deliberately stopped stack reports its own state **STOPPED** (informational, exit 0) instead of DRIFT, with the last-run image shown in the RUNNING column; a container counts as running only when compose reports `"State":"running"` (no State field → treated as NOT running, noted in the Detail); drift is now a running mismatch only (exited containers can never rescue or cause it); upgrade/rollback/backup drift-advisory probes use the same ps -a command while post-deploy verification stays running-only; empty ps output (never-deployed project) is also STOPPED, not drift — new `core.ProjectImages`/`ContainerState`, unit tests across core/cmd/upgrade/backup, e2e STOPPED test, deployment.md status/upgrade sections updated

### M2.5 — Binary artifacts (pulled forward from M5)
- [x] CI build job: stamped linux/amd64 + linux/arm64 artifacts on every push to main (GoReleaser and tagged releases remain in M5)

### M2.6 — Onboarding commands (small insert before M3)
- [x] `ctmgr init` — scaffold `~/.config/ctmgr/config.yaml` if absent (never overwrite): prompt for address / user / key path / known_hosts path / stacks_dir, validate with the existing `internal/config` rules, write 0600; point at the deployment guide for the rest — implemented via `onboard.InitConfig`: never-overwrite scaffolding, `~`-expansion of key/known_hosts, 0600 file in a 0700 parent dir; validation uses the new format-only `config.ValidateShape` split (no file-existence checks, so paths may not exist yet) and the result round-trips through `config.Load` unchanged; cmd layer stays thin (ADR-0001) with interactive prompting on stderr, all-flags non-interactive mode, and next-steps output sourced from the freshly written config
- [x] `ctmgr ssh-keygen` — generate a dedicated ed25519 keypair for ctmgr when none is configured: shell out to the local `ssh-keygen` binary (no passphrase, v1 constraint — x/crypto cannot *write* OpenSSH private-key format); print the ready-to-run `ssh-copy-id` command for the configured user/address — implemented via `onboard.GenerateKey` (refuses to overwrite an existing key/.pub, test-injected runner) with `onboard.LoadConfigDefaults` sourcing user/key/known_hosts leniently from the config (strict decode + `ValidateShape`, but no file-existence checks — the key may not exist yet, that is the point); the printed `ssh-copy-id` line is port-aware (`-p <port>` for non-default ports) and the message reuses `config.KeyscanHint` for the keyscan next step, so the two packages cannot drift

### M3 — Backups
- [x] `ctmgr backup <stack|--all>` — live tar mode (remote tar → local backup dir) — implemented via `internal/backup.Run` dispatching on the stack's effective mode into the shared tar/pull/verify/retain core (`tarPullRetain`): sanitized `uname -n` hostname, remote `tar czf`, pull through `Runner.Stream`, gzip-header verification before the backup is called good; cobra command with `--all` (sequential loop over discovered stacks) and a `--mode` run override that beats config and per-stack overrides
- [x] stop-tar-start mode with restart-failure handling — `docker compose stop` → shared core → `up -d` + `ps` verify (one automatic retry); a stack that will not come back up is `StateStackDown` with a loud `✗` naming the safety-net tarball and the remote copy (exit 1); a failure while the stack is stopped brings it back up best-effort before the loud error; a failed `stop` aborts before any tar; drift is advisory and never blocks
- [x] Naming: hostname_stack_YYYYMMDD-HHmm.tar.gz; SCP pull; retention (7 daily default, per-stack override) — names are built locally from the sanitized hostname, the allowlisted stack name, and a `backup.timezone`-aware timestamp (a same-minute collision fails loudly instead of overwriting — DST fall-back documented, not worked around); the pull is NOT SCP: a remote `cat` streamed through the new `Runner.Stream` seam (no third-party SCP dependency, ADR-0001 allowlist holds — see [ADR-0010](docs/adr/0010-streaming-seam.md)); retention prunes on the container host only (`keep_remote`, 7 daily default, per-stack override, prune hiccups are warnings) — local copies are never auto-deleted in v1
- [x] Backup of stack dir incl. .env (documented: contains secrets, 0600 perms) — the remote tar takes the whole stack directory; the pulled file lands `0600` in a `0700` per-stack dir (`backup.dir/<stack>/`); plaintext-secrets risk documented in the deployment guide's Backups section
- [x] `ctmgr list backups [stack]` — local-only backup listing (no SSH; works when the host is down)
- [x] local backup dir gains a hostname level (~/backups/ctmgr/<hostname>/<stack>/) — multi-host-ready local layout; legacy local backups move manually

### M4 — Upgrades & rollback
- [x] `ctmgr upgrade <stack> <tag>` — verify tag exists remotely, rewrite .env, pull, up -d, verify — implemented as pull-as-verify ([ADR-0005](docs/adr/0005-upgrade-and-rollback.md), amended 2026-12-07): the pull IS the tag-existence check; on pull failure `.env` is restored from the `.ctmgr-rollback.env` sidecar (full copy, 0600, written before the edit) and the stack is untouched; after a successful pull, deploy/verify failures keep the sidecar and name `ctmgr rollback` (no automatic rollback); tags entering remote commands are charset-gated `^[A-Za-z0-9._-]+$` (digest-pinned stacks refuse loudly); success reports affected vs untouched image refs (v1 upgrades the IMG_TAG variable only)
- [x] `ctmgr rollback <stack>` — restore previous IMG_TAG — restores the full `.env` from the sidecar via a remote `cp` (rollback tags never enter remote commands), re-runs the shared deploy/verify core, and consumes the sidecar on success; the sidecar is kept on every rollback failure so the rollback can be re-attempted
- [x] Drift warning if running tag ≠ configured tag at upgrade time — advisory `advisory: stack status is drift (…); continuing` note in the upgrade output ([ADR-0003](docs/adr/0003-stack-discovery-conventions.md)), never a blocker

### M5 — Hardening & release
- [x] Docker SSH+DinD integration harness in CI; include SSH keepalive (deferred from M1 review M2)
- [x] Error-handling & SSH security review (code-reviewer pass) — 2 HIGH + 4 MED + 5 LOW fixed, 3 deferred (see the v0.2.0 review follow-ups)
- [x] GoReleaser + tagged v0.1.0 release, README/docs polish — reworded 2026-12-07: GoReleaser config, release workflow, and the Alpine container image are implemented and verified (see the ticked line below); the tag itself lands only after M5.4 (`self-update`) is in, since it is the final act — tag landed 2026-12-07, release published (binaries + checksums + ghcr image, release run 47947389829)
- [x] GoReleaser config + release workflow + container image — implemented and verified (see [ADR-0011](docs/adr/0011-publishing-and-self-update.md)): `.goreleaser.yaml` (v2 schema), `.github/workflows/release.yml`, Alpine 3.25 image on ghcr.io/epiclabs-cc/ctmgr (version + latest; amd64 + arm64), build-only docker job in CI on ordinary pushes, `deploy/compose.yml` sample; archives keep GoReleaser's default `ctmgr_<tag>_<os>_<arch>.tar.gz` naming + `checksums.txt` because `ctmgr self-update` depends on them
- [x] Tag `v0.1.0` — the release act itself, after this pass (self-update is in; the tag was deliberately deferred so the release includes it) — tagged and pushed 2026-12-07; release workflow ran clean on first contact (jobs: release ✅, container ✅)
- [x] `ctmgr self-update` — check for (and optionally install) newer published releases from GitHub epiclabs-cc/ctmgr ([ADR-0011](docs/adr/0011-publishing-and-self-update.md)); named `self-update` because `ctmgr upgrade <stack> <tag>` is the M4 stack-upgrade command — implemented via `internal/selfupdate`: install-in-place in v0.1.0 (owner decision, few users → catch issues early) with sha256 verification against GoReleaser's `checksums.txt` before any replacement, single-member extraction (path-escape entries and symlinks rejected), atomic same-filesystem rename over the running binary, `--check` dry-run, dev-build note, container caveat warning (image tag is the upgrade path), 1 MiB/200 MB response caps, `GITHUB_TOKEN` sent only to the API; stdlib only (net/http, archive/tar, compress/gzip, crypto/sha256)
- [x] v0.1.1 patch release — self-update asset selection fixed (selected by tag name; GoReleaser names by version); full install-mode loop closure against the live release verified

## v0.2.0 — CLI maturity

- [x] **Multi-host** (headline, 2026-12-08, [ADR-0012](docs/adr/0012-multi-host.md)) — the config grows a `hosts:` map of named entries (name charset `^[A-Za-z0-9_-]+$`, optional per-host `stacks_dir`; `host:` + `hosts:` mutually exclusive at decode) while the legacy `host:` block keeps working unchanged as one implicit host named `default` — zero-migration compat; the polymorphic `stacks:` key (flat `stacks.<stack>` for legacy, nested `stacks.<host>.<stack>` for hosts-forms) is disambiguated at decode through strict shadow structs chosen by host form, preserving KnownFields strictness and file+line error context; both forms normalize into one model (`Hosts` always populated, `StacksByHost` for per-host overrides); selection via `SelectHost`/`HostView(name)` — the global `--host` flag projects every command onto a single-host view so the library (backup/upgrade/core/ssh) needed ZERO changes (ADR-0001 payoff, verified by scoped diff), implicit selection for one-host/legacy configs, and an actionable ambiguity error restated in the `--host a|b` form (wrapping `config.ErrAmbiguousHost`) for 2+ hosts; naming kept honest: config host names are addressing aliases, tarballs and the local backup tree keep the remote `uname -n` hostname (and `ctmgr list backups --host` filters by the hostname directory, not the alias); onboarding writes the new format (`ctmgr init` hosts: scaffold with a host-name prompt + `--host-name` flag, `config.ValidateHostName` shared) and `LoadConfigDefaults` projects hosts-form configs so `ctmgr ssh-keygen` prints real commands (regression fixed before landing); two-host e2e (`TestMultiHostSelectionE2E`, one fixture endpoint — plumbing proof) covers the ambiguity error, per-name selection across host-touching commands, and hostname-keyed local listing; deferred follow-ups: `--all-hosts` fan-out, per-host `backup.*` blocks, true two-host fixture diversity

### Review follow-ups (from the M5.2 review)
- [ ] backup: same-minute collision probe is TOCTOU-racy (two concurrent ctmgr runs can overwrite) — atomic create if concurrency ever becomes real (review L4)
- [ ] stop-start verification: parse compose ps State field and require ≥1 running (current check is object-count only) (review L5)
- [ ] onboard/init: reprompt maps validation errors to fields by substring match — typed errors instead (review L7)

- [x] **Multi-var upgrades** — `ctmgr upgrade <stack> VAR=TAG [VAR=TAG…]` per the ADR-0005 amended follow-up (`core.SetConfiguredTag` was already var-parameterized): preflight per var (var-name + tag charset, zero commands on refusal), ONE sidecar snapshot before the FIRST edit, edits in sorted-var order with any failure restoring `.env` from the full-.env sidecar (rollback unchanged — one cp restores every var); per-var status columns remain open as the natural companion.
- [ ] **Local retention policy** — the ADR-0004 "later policy change": v1 keeps every local copy; add configurable local keep-N/pruning to match the remote story.

## Phase 2 — daemon era (the PROJECT-BRIEF Phase 2 definition)

- [ ] `ctmgr serve` — API daemon wrapping the same `internal/` library ([ADR-0001](docs/adr/0001-go-single-binary-library-first.md): no rework — the library boundary was kept for exactly this)
- [ ] Server-rendered web dashboard co-hosted with the API (RelWatch model: no SPA toolchain, single binary preserved; UI inspiration: epiclabs-cc/relwatch)
- [ ] Auth — admin bootstrap (`ctmgr user add`) + per-user sign-in ([ADR-0007](docs/adr/0007-auth-deferral.md): deferred until the API made it necessary)
- [ ] SQLite state/history — backup log, upgrade history, and multi-generation rollback (the stateless-sidecar design deferred this to the DB era) ([ADR-0001](docs/adr/0001-go-single-binary-library-first.md))
- [ ] Backup scheduling in the daemon (surfaced 2026-12-08: "run backups" is a core brief function; a daemon makes schedule-native execution natural)
- [ ] RelWatch read-integration — `ctmgr status` gains an AVAILABLE column fed by RelWatch's JSON API (it already tracks OCI registry tags across providers; ctmgr consumes, never duplicates)

## Phase 3 — future (candidate list, not committed)

- RelWatch automation: webhooks into the ctmgr daemon; per-stack upgrade policies (auto-upgrade stateless stacks, hold anything with a database) — extending the ADR-0005 amended single-var boundary into policy
- Podman support ([ADR-0002](docs/adr/0002-ssh-remote-exec-no-agent.md) deferred it to post-v1; project brief: "Docker (or Podman, after v1)")
- Container `edge` images on `main` pushes (deferred during the v0.1.0 publishing discussions)
- Whatever the next testing rounds and Phase 2 direction surface
