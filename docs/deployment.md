# Deploying ctmgr against a single host

A step-by-step guide to getting ctmgr running against one container host.

**Current scope:** ctmgr is pre-alpha (v0.1 is the tagged-release target, see
[TODO.md](../TODO.md)). Today the CLI ships three operational commands:
`ctmgr host check`, `ctmgr status`, and `ctmgr backup` (section 7 below).
Upgrades/rollback (M4) do not exist yet, and there are no tagged releases yet
(GoReleaser is M5); CI-built binaries exist today — see step 2. Everything
below is about what works now.

## 1. Prerequisites

On the **container host**:

- Docker with the compose plugin (`docker compose version` works). ctmgr
  runs the remote `docker` / `docker compose` CLIs over SSH; it does not
  install them ([ADR-0002](adr/0002-ssh-remote-exec-no-agent.md)).
- An SSH server.
- A remote user with a **POSIX-compatible login shell** (`sh`, `bash`, or
  `dash`) — ctmgr's probes assume it (see the README).
- Docker access for that user: the host check runs `docker compose version`
  as that user, so it must be allowed to talk to the Docker daemon.
- The stacks conventions are in place (step 4 below).

On the **control host** (where you run ctmgr):

- The ctmgr binary (step 2).
- An SSH private key the remote user accepts (step 3).

ctmgr is agentless: **no ctmgr-specific agent is installed on the container
host** ([ADR-0002](adr/0002-ssh-remote-exec-no-agent.md)). The only things it
needs there are standard SSH and the docker CLIs. (Authentication in v1 *is*
SSH key access — there is no application-level auth yet, see
[ADR-0007](adr/0007-auth-deferral.md).)

## 2. Get the binary

Three routes; the first two need no Go toolchain on the control host.

**From CI artifacts (no Go toolchain needed).** Every push to `main`
cross-compiles ctmgr and uploads a `ctmgr-binaries` artifact containing
`ctmgr-linux-amd64` and `ctmgr-linux-arm64`, both stamped with the commit
they were built from (`ctmgr version 0.0.0-dev.<sha>`). Download it from the
newest green run on `main` (command verified end-to-end — it produced a
working binary printing `ctmgr version 0.0.0-dev.a1a6157`). Download
artifacts outside your repository checkout (the repo's .gitignore covers
`ctmgr-artifacts/`):

```console
$ gh run download "$(gh run list --branch main --limit 1 --json databaseId --jq '.[0].databaseId')" \
    -n ctmgr-binaries -D ctmgr-artifacts
$ chmod +x ctmgr-artifacts/*
$ sudo mv ctmgr-artifacts/ctmgr-linux-amd64 /usr/local/bin/ctmgr   # arm64: use ctmgr-linux-arm64
```

The same artifact is available from the GitHub Actions UI: pick the run →
Artifacts → `ctmgr-binaries`. Verify the stamp — the sha printed must match
the run's commit:

```console
$ ctmgr version
ctmgr version 0.0.0-dev.a1a6157
```

Tagged, GoReleaser-produced releases remain future work (M5,
[TODO.md](../TODO.md)).

**Iterating on the build machine.** With Go installed, build straight into a
`PATH` directory — `~/.local/bin` is typically on `PATH`, and every rebuild
just overwrites the binary:

```console
$ go build -o ~/.local/bin/ctmgr ./cmd/ctmgr
```

**From source** (to inspect or modify the code first):

```console
$ git clone https://github.com/epiclabs-cc/ctmgr
$ cd ctmgr
$ go build ./cmd/ctmgr      # produces ./ctmgr; go.mod declares go 1.26.0
```

Verify:

```console
$ ./ctmgr version
ctmgr version dev
```

`dev` is the version baked into plain source builds; CI builds stamp the
commit at build time (see above). (`ctmgr --version` works too.)

## 3. Set up SSH access

Use a dedicated user on the container host (e.g. `ctmgr`), not your personal
login or `root`. Generate an **unencrypted** key — ctmgr v1 cannot prompt for
passphrases:

```console
$ ssh-keygen -t ed25519 -f ~/.ssh/ctmgr_ed25519   # press enter for an empty passphrase
$ ssh-copy-id -i ~/.ssh/ctmgr_ed25519.pub ctmgr@host.example.com
```

ctmgr can do this for you: `ctmgr ssh-keygen` generates a dedicated ed25519
keypair (no passphrase, per v1) and prints the ssh-copy-id command.

Test the login shell works non-interactively:

```console
$ ssh -i ~/.ssh/ctmgr_ed25519 ctmgr@host.example.com whoami
ctmgr
```

Then record the host key locally. ctmgr verifies host keys **strictly**
against the configured `known_hosts` file and refuses unknown hosts by
design — there is no blind trust-on-first-use — so the key must be in the
file *before* the first ctmgr run. Verify the host key out-of-band first.

Default port 22:

```console
$ ssh-keyscan host.example.com >> ~/.ssh/known_hosts
```

Non-standard port (e.g. 2222) — the `-p` matters: knownhosts normalizes
non-default-port entries to a `[host]:port` name, so a keyscan without `-p`
records a key that never verifies ([internal/config/keyscan.go](../internal/config/keyscan.go)):

```console
$ ssh-keyscan -p 2222 host.example.com >> ~/.ssh/known_hosts
```

Make sure both files are private (ctmgr checks and warns otherwise — see
step 5):

```console
$ chmod 600 ~/.ssh/ctmgr_ed25519 ~/.ssh/known_hosts
```

## 4. Prepare the container host

Stacks follow the discovery conventions of
[ADR-0003](adr/0003-stack-discovery-conventions.md):

- Stacks live under a configurable remote directory, `stacks_dir`
  (default `containers`). A relative `stacks_dir` resolves against the
  **remote user's home directory**.
- One directory per stack.
- Each stack directory contains a compose file: `compose.yml` is preferred;
  `docker-compose.yml` is also accepted. A directory with **no compose file
  is ignored** by discovery — it is a plain directory, not a stack.
- Each stack directory contains a `.env` file with an `IMG_TAG` variable
  holding the declared image version (explicit tags over `latest`). A stack
  without `.env` or without `IMG_TAG` shows as `UNCONFIGURED` in
  `ctmgr status`.

A minimal worked example on the container host (relative to the remote
user's home directory):

```console
$ mkdir -p containers/nginx
$ cat > containers/nginx/.env <<'EOF'
IMG_TAG=1.27.4
EOF
$ cat > containers/nginx/compose.yml <<'EOF'
services:
  web:
    image: nginx:${IMG_TAG}
EOF
```

ctmgr compares what is actually running against `IMG_TAG`; declaring the
image as `nginx:${IMG_TAG}` in the compose file keeps the two in sync, since
Compose interpolates `.env` from the project directory.

## 5. Write the config

Run `ctmgr init` to scaffold this file interactively (pass flags for
non-interactive use); it never overwrites an existing config. The rest of
this section documents the schema.

ctmgr reads a YAML config from `--config`, `$CTMGR_CONFIG`, or by default
`~/.config/ctmgr/config.yaml` (see [ADR-0006](adr/0006-config-format-and-location.md)
and the README). A complete single-host config:

```yaml
host:
  address: host.example.com       # required; "host" or "host:port"
  user: ctmgr                     # required; SSH user to connect as
  key: ~/.ssh/ctmgr_ed25519       # required; unencrypted private key (~ expanded)
  known_hosts: ~/.ssh/known_hosts # required; strict host-key verification
stacks_dir: containers            # optional; default "containers"
```

Schema and rules, matching `internal/config`:

- `host.address` — `"host"` or `"host:port"`, port 1–65535 (default 22).
  IPv6 literals need brackets: `"[::1]:22"`. Validation rejects a `user@host`
  form ("put the user in host.user, not in the address") and any whitespace
  in the address.
- `host.user` — the SSH user to connect as. Required.
- `host.key` — path to the **unencrypted** private SSH key; `~` is expanded.
  Required.
- `host.known_hosts` — path to the known_hosts file used for strict
  host-key verification; `~` is expanded. Required.
- `stacks_dir` — optional, defaults to `containers`. Only letters, digits,
  dot, underscore, slash are allowed, and it must not start with `-` (a
  remote shell would read that as an option).
- Decoding is **strict**: unknown YAML fields are errors, reported with file
  and line context. Multi-document YAML files are rejected outright (only
  the first document would ever be read).
- Every key path must exist as a file at load time, or config loading fails
  with a message naming the field and the fix.

Two environment overrides:

- `CTMGR_CONFIG` — path to the config file, when `--config` is not given.
  Precedence: `--config` flag, then `CTMGR_CONFIG`, then the default path.
- `CTMGR_SSH_KEY` — overrides `host.key`, so secrets never need to live in
  the config file. **The environment variable wins over the file**
  ([ADR-0006](adr/0006-config-format-and-location.md)).

Two warnings you may see at startup are guidance, not errors — the command
still runs:

```
warning: SSH key /home/you/.ssh/ctmgr_ed25519 is group/world-readable (mode 0644); fix: chmod 600 /home/you/.ssh/ctmgr_ed25519
warning: known_hosts /home/you/.ssh/known_hosts is group/world-writable (mode 0664); host-key verification is only as strong as this file; fix: chmod 600 /home/you/.ssh/known_hosts
```

Fix both with `chmod 600` — anything with write access to `known_hosts` can
replace your host keys.

## 6. First run

With a stack in place (step 4) and the config written (step 5):

```console
$ ctmgr host check
✓ whoami
✓ docker CLI
✓ docker compose
✓ stacks dir
```

Four probes, in order:

1. **whoami** — runs `whoami` remotely and compares it to `host.user`. A
   mismatch reports `connected as "X", config expects "Y"`.
2. **docker CLI** — `command -v docker` on the remote host.
3. **docker compose** — `docker compose version` on the remote host.
4. **stacks dir** — checks the configured `stacks_dir` exists remotely. This
   one is a **warning only**: a failure is printed with `✗` but does not
   affect the exit code.

Exit codes: `host check` exits **0** when all hard checks pass (a
stacks-dir finding is a warning), **1** otherwise. Note that host check
results are advisory — every probe's output and exit code comes from the
remote host, so the checks cannot be a security boundary (see the
[README](../README.md) for the full advisory-trust note).

Then check your stacks:

```console
$ ctmgr status
STACK     CONFIGURED  RUNNING    STATE
nginx     1.27.4      1.27.4     OK
```

Each stack row is one of:

- **OK** — some running image reference ends in `:<IMG_TAG>`.
- **DRIFT** — something is running, but no image carries the configured tag.
  This covers both a stale running tag and images running by digest
  (digest-pinned references never match a plain tag). An empty running set
  is drift too. Drift is informational: **the command still exits 0**.
- **UNCONFIGURED** — the stack has no `.env` or no `IMG_TAG`; exit 1.
- **ERROR** — a probe failed (transport, truncation, malformed output);
  exit 1. One broken stack does not hide the state of the others.

ctmgr never changes anything to resolve drift — status only reports
([ADR-0003](adr/0003-stack-discovery-conventions.md)).

Useful options: `ctmgr status --stack nginx` limits the report to one stack
(exact directory-name match; a filter that matches nothing is an error, not
an empty table). If the stacks dir itself is missing remotely, status says
so and points at `host check`:

```
ctmgr: stacks dir "containers" not found on the remote host — run 'ctmgr host check' to diagnose
```

## 7. Backups

`ctmgr backup <stack>` backs up one stack; `ctmgr backup --all` backs up
every stack discovered under `stacks_dir` (one at a time, sequential, one
result line per stack). What is backed up is the **stack directory on the
container host** — the compose file and `.env`, tarred on the host and
pulled to the control host ([ADR-0004](adr/0004-backup-model.md)).

Two modes, per stack:

- **`live`** (the default) — tar the stack directory **while the stack keeps
  running**. Fast, best-effort consistency.
- **`stop-start`** — `docker compose stop`, tar while the stack is down,
  then `docker compose up -d` and verify at least one container is running
  again (one automatic retry).

Which mode for which stack: **databases need more than a live tar** — either
the `stop-start` mode or the database's own dump tooling (`pg_dump`,
`mysqldump`, …) scheduled alongside ctmgr. The ADR-0004 caveat, verbatim in
spirit: *a running database backed up live should be restored via its own
dump tools, not by restoring the tarball alone.* Stateless stacks are what
the live mode is for.

### Configuring backups

Defaults are applied for anything left unset; per-stack overrides inherit
unset fields from the top level:

```yaml
backup:                           # optional section; values shown are the defaults
  dir: ~/backups/ctmgr            # local backup dir on the CONTROL host (~ expanded locally)
  remote_dir: ~/backups/ctmgr     # backup dir on the CONTAINER host (~ expanded by the remote shell)
  mode: live                      # "live" or "stop-start"
  keep_remote: 7                  # tarballs kept per stack on the container host
  timezone: local                 # "local", "UTC", or an IANA zone name (e.g. "Europe/Berlin")
stacks:
  db:                             # a per-stack override; unset fields inherit
    backup:
      mode: stop-start
      keep_remote: 3
```

Notes on the two directory knobs:

- `backup.dir` is a **local** path: a leading `~` is expanded against the
  control host's user at load time.
- `backup.remote_dir` is a **remote** path: its leading `~` must reach the
  remote shell unexpanded, so it is **never expanded at load time** and is
  embedded unquoted into remote commands. It is therefore strictly
  allowlisted (letters, digits, dot, underscore, slash, an optional leading
  `~`, never starting with `-`) — a path outside that charset is rejected at
  load time rather than quoted ([ADR-0010](adr/0010-streaming-seam.md)).
- `ctmgr backup --mode stop-start` (or `--mode live`) forces the mode for
  that one run only, overriding the config — including per-stack overrides.

A `keep_remote: 0` is treated as unset (it inherits the default 7); keeping
zero remote copies is not expressible in v1.

### What lands where

Tarball name: `<hostname>_<stack>_<YYYYMMDD>-<HHmm>_<TZ>.tar.gz`, e.g.
`host1_web_20261207-0905_UTC.tar.gz`. The hostname comes from the container
host (`uname -n`, sanitized — remote output is untrusted); the timestamp
follows `backup.timezone`, so the same instant names differently under
different zones. The `_<TZ>` suffix echoes the configured timezone in one
of three forms: `UTC` for a `UTC` config; the IANA name with `/` replaced
by `-` and anything outside `[A-Za-z0-9+-]` dropped for a zone config
(e.g. `Europe/Berlin` → `Europe-Berlin`); or the timestamp's UTC offset
(`+HHMM`/`-HHMM`, e.g. `+0100`) for a `local` config. Tarballs created
before the suffix existed keep their plain names and are still pruned
([ADR-0004](adr/0004-backup-model.md)). Two copies of every tarball:

- **On the container host:** `backup.remote_dir/<tarball>`, created by the
  remote tar. Retention applies here.
- **On the control host:** `<backup.dir>/<hostname>/<stack>/<tarball>` — the
  pulled copy, written `0600` in a `0700` directory. The local layout is
  **host-major**: the hostname level matches the hostname already embedded
  in the tarball name, so backups pulled from several container hosts
  aggregate cleanly under one local dir ([ADR-0004](adr/0004-backup-model.md),
  amended 2026-12-07). The remote layout is unchanged — it is per-host by
  construction (each container host has its own `backup.remote_dir`).
  **Migrating legacy local backups** (pulled before the hostname level
  existed): `mkdir -p ~/backups/ctmgr/<hostname> && mv ~/backups/ctmgr/<stack> ~/backups/ctmgr/<hostname>/` —
  files left under the old layout stay invisible to `ctmgr list` until moved.
  **The tarball contains plaintext secrets from `.env`; keep both copies
  private.**

The pull streams the remote file over the SSH exec channel (a `cat`
through `Runner.Stream` — no SCP, see [ADR-0010](adr/0010-streaming-seam.md))
and the pulled file's gzip header is verified before the backup is reported
good.

### Retention

- **On the container host:** the newest `keep_remote` tarballs **per stack**
  are kept; older ones are pruned (oldest first). Prune failures are
  warnings on a successful backup, never errors.
- **On the control host:** everything pulled is kept — **local copies are
  never auto-deleted in v1** ([ADR-0004](adr/0004-backup-model.md)); disk
  management there is the admin's until a later policy change.

### When things go wrong

- **A backup of the same minute already exists** (possible after a DST
  fall-back repeats a wall-clock minute, or two runs race): the command
  fails loudly — `backup already exists for this minute; retry in a
  minute` — and never overwrites.
- **stop-start, and the stack does not come back up** (a failed restart
  after one automatic retry): the backup itself already succeeded, and the
  failure line names the safety-net tarball — a stack left down is never
  silent ([ADR-0004](adr/0004-backup-model.md)):

  ```
  $ ctmgr backup db
  ✗ db STACK MAY BE DOWN — the stack was stopped for the backup but did not come back up (exit 1: …)
  the backup itself succeeded: the local tarball is safe at /home/you/backups/ctmgr/host1/db/host1_db_20261207-0905_+0100.tar.gz; a remote copy is at ~/backups/ctmgr/host1_db_20261207-0905_+0100.tar.gz
  0 ok, 1 failed
  ```

  The local tarball stays on disk (it is the safety net — fix the stack
  with `docker compose up -d` in the stack directory, then check
  `ctmgr status`).

### Listing local backups

`ctmgr list backups` lists every backup pulled to this machine, grouped per
container host and stack (`host/stack` headers), with sizes and timestamps.
`ctmgr list backups <stack>` narrows to one stack — across every host that
has it. The listing is purely local — it needs no SSH connection and works
when the container host is unreachable. An empty result (no backups yet) is
informational, not an error.

## 8. Troubleshooting quick reference

| Symptom (message you see) | Likely cause | Fix |
| --- | --- | --- |
| `ssh: host "…" is not in …; refusing to trust an unknown host` | Host key not in the configured `known_hosts` file yet | Verify the host key out-of-band, then `ssh-keyscan <host> >> <known_hosts>` |
| Same message for a `host:port` config | Recorded the key without the port-aware keyscan | `ssh-keyscan -p <port> <host> >> <known_hosts>` (non-default ports need `-p`) |
| `ssh: host key for "…" does NOT match the key in … (possible man-in-the-middle)` | The host was re-keyed — or something is intercepting | Verify out-of-band; if genuinely re-keyed, remove the stale line from `known_hosts` and re-run the keyscan |
| `warning: known_hosts … is group/world-writable (mode …); … fix: chmod 600 …` | Permissive file mode on `known_hosts` | `chmod 600 <known_hosts>` |
| `warning: SSH key … is group/world-readable (mode …); fix: chmod 600 …` | Permissive file mode on the private key | `chmod 600 <key>` |
| `ssh: key … is passphrase-protected; ctmgr v1 cannot prompt for passphrases` | Encrypted private key | Decrypt once with `ssh-keygen -p -f <key>` (empty new passphrase), or point `host.key`/`CTMGR_SSH_KEY` at an unencrypted key |
| `host.address "…" contains "@"; put the user in host.user, not in the address` | `user@host` written in `address` | Move the user to `host.user`; keep `address` a bare host or `host:port` |
| `<path>: config contains multiple YAML documents (<path>)` | A second YAML document (often a stray `---`) in the config file | Keep one document per config file |
| `<path>: config file is empty; add a host section (see README)` | Empty config file | Add the `host` section |
| `… invalid config: …` naming a field and line | Typo'd/unknown YAML field (decoding is strict) | Fix or remove the field named at that line |
| `stacks dir <dir> not found (stack discovery needs it)` (host check, `✗` but exit 0) | Stacks dir absent on the remote host | Create it (relative paths resolve against the remote user's home) |
| `ctmgr: stacks dir "…" not found on the remote host — run 'ctmgr host check' to diagnose` (status, exit 1) | Same, seen from `status` | Create the dir; `host check` confirms |
| `connected as "X", config expects "Y"` | Wrong user in config, or key installed for a different account | Align `host.user` with the key's account |
| `docker CLI not found on the remote host; install Docker` | Docker not installed / not on PATH for that user | Install Docker on the container host |
| `docker compose plugin not found; install the compose plugin` | Compose plugin missing | Install the compose plugin |

## 9. Updating / verifying a stack manually

`ctmgr` does not perform upgrades yet — that is the M4 feature
(`ctmgr upgrade` / `ctmgr rollback`, see [TODO.md](../TODO.md) and
[ADR-0005](adr/0005-upgrade-and-rollback.md)). The manual equivalent today:

1. Edit the stack's `.env` on the host: set `IMG_TAG` to the new version.
2. From the stack directory: `docker compose pull` then
   `docker compose up -d`.
3. Verify the running tag matches: `docker compose ps`, or simply run
   `ctmgr status` — the stack should show **OK** again. Before the new tag
   is running, status reports **DRIFT** (`no running image ends in
   :<IMG_TAG>`), and it keeps reporting drift — ctmgr will not correct it
   for you.

To roll back manually, set `IMG_TAG` back to the previous version and repeat
steps 2–3.
