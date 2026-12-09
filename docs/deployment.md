# Deploying ctmgr against a single host

A step-by-step guide to getting ctmgr running against one container host.

If you're starting from zero, read
[gettingstarted.md](gettingstarted.md) first — this guide is the
reference.

**Current scope:** ctmgr is pre-alpha but covers the full CLI surface —
`init`, `ssh-keygen`, `host check`, `status`, `backup`, `list backups`,
`upgrade`, `rollback`, `self-update`, `version` — plus the Phase 2 daemon
era: `user`, `serve` (API + dashboard), `schedule`, and SQLite-backed
history ([ADR-0013](adr/0013-phase-2-serve.md), see
[section 13](#13-the-daemon-serve-schedules-dashboard-and-relwatch)).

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
needs there are standard SSH, the docker CLIs, and `tar` (for backups).
Authentication is layered: SSH key access for the CLI, and — since the
daemon era — application-level users and sessions for the dashboard/API
([ADR-0007](adr/0007-auth-deferral.md) deferred it until there was
something to protect; [ADR-0013](adr/0013-phase-2-serve.md) delivered it,
see [section 13](#13-the-daemon-serve-schedules-dashboard-and-relwatch)).

## 2. Get the binary

Four routes; the first two need no Go toolchain on the control host.

**The install script (recommended).** Every release ships an `install.sh` —
the same file at the repository root — published as a release asset (wired in
[.goreleaser.yaml](../.goreleaser.yaml) via `extra_files`), so it is always
available at:

```console
$ curl -fsSL -o install.sh https://github.com/epiclabs-cc/ctmgr/releases/latest/download/install.sh
$ chmod +x install.sh
$ sudo ./install.sh
```

Review the script before running it (it is plain `bash` with
`set -euo pipefail`; read it in the repo: [install.sh](../install.sh)). What
it does:

1. Detects the architecture (`uname -m`: `x86_64` → amd64, `aarch64` →
   arm64) and the init system — systemd (`systemctl` present **and**
   `/run/systemd/system` exists) or OpenRC (`rc-status`/`/sbin/openrc`).
2. Resolves the release: the `--version <tag>` flag, or the GitHub API's
   latest release (curl; `GITHUB_TOKEN` is honored for the API rate limit,
   sent only to the API).
3. Downloads `ctmgr_<version>_linux_<arch>.tar.gz` **and** the release's
   `checksums.txt` to a temp directory and verifies the archive's sha256
   against it **before extracting** — a mismatch fails loudly and nothing is
   installed (the same checksum-first contract as `ctmgr self-update`).
   Nothing downloaded is ever passed to `eval`; the unit files are generated
   locally, not fetched.
4. Installs the binary with `install -Dm755` to `<prefix>/bin/ctmgr`
   (`--prefix`, default `/usr/local`).
5. Unless `--no-service`, writes the init unit for the detected system and
   enables + starts it:

   - **systemd** — `/etc/systemd/system/ctmgr.service`: `Type=simple`,
     `User=<operator>`, `Environment=HOME=<operator home>`,
     `ExecStart=<prefix>/bin/ctmgr serve`, `Restart=on-failure`,
     `RestartSec=3`, `NoNewPrivileges=true`, `WantedBy=multi-user.target`,
     `After`/`Wants=network-online.target`. `ProtectHome` is intentionally
     omitted: the daemon reads the operator's SSH keys and writes backups
     into their home directory. Then `systemctl daemon-reload && systemctl
     enable --now ctmgr`.
   - **OpenRC** — `/etc/init.d/ctmgr`: the openrc-run skeleton
     (`command=<prefix>/bin/ctmgr`, `command_args="serve"`,
     `command_background="yes"`, `pidfile="/run/ctmgr-<user>.pid"`,
     `command_user="<user>"`, logs under `/var/log/ctmgr/`,
     `depend() { need net; }`), `chmod +x`, then `rc-update add ctmgr
     default && rc-service ctmgr start`.

   On an unknown init system the script installs the binary only and prints
   manual instructions.

**The operator user** (`--user <name>`): the service runs AS the operator —
ctmgr creates no dedicated service user. The resolution order is `--user`,
then `$SUDO_USER` (when run via sudo), then a prompt (falling back to the
current user when there is no tty). The user must exist on this machine;
their `$HOME` is passed to the daemon because the config, SSH key,
`known_hosts`, and backups all live there (§5, §3, §8).

**Bootstrap.** After installing, create the operator's dashboard account
(the daemon listens on `127.0.0.1:8080` by default — the script prints this
and points at §5 below and
[section 13](#13-the-daemon-serve-schedules-dashboard-and-relwatch)):
the daemon refuses to run until one admin exists, so the service install.sh
just started exits immediately (under systemd it is retried every few
seconds; under OpenRC the service simply shows stopped) — run this, then
start the service again if needed:

```console
$ sudo -u <operator> /usr/local/bin/ctmgr user add <operator> --admin
```

**Flags.** `--version <v>` (pin a release), `--user <name>` (operator user),
`--prefix <path>` (default `/usr/local`), `--no-service` (binary only),
`--uninstall` (disable + remove the service, remove the binary; the
operator's data under `$HOME` is left untouched).

**Testing without root.** A non-default `--prefix` routes the unit paths too
(`<prefix>/etc/systemd/system`, `<prefix>/etc/init.d`) and the activation
commands are printed instead of run — so you can inspect the generated files
without root:

```console
$ ./install.sh --prefix /tmp/ctmgr-test
```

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

Tagged, GoReleaser-produced releases land on `vX.Y.Z` tags; download them
from [the releases page](https://github.com/epiclabs-cc/ctmgr/releases) —
or let `ctmgr self-update` fetch and install them (section 12 below).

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

### The database

Starting with Phase 2 ([ADR-0013](adr/0013-phase-2-serve.md)), ctmgr keeps
persistent state in an embedded **SQLite** database:

**Where it lives.** By default `~/.local/share/ctmgr/ctmgr.db` (created on
first use, along with its `0700` parent directory — the database holds
password hashes). Override the location with the `serve.db` config key:

```yaml
serve:
  db: /var/lib/ctmgr/ctmgr.db
```

**What it stores.** Dashboard users, daemon sessions, backup and upgrade
history, rollback generations, and backup schedules — the tables the
stateless `.env`-sidecar design of Phase 1 deliberately deferred to the
database era (see [ADR-0013](adr/0013-phase-2-serve.md) for why SQLite and
why now).

**Pure Go.** The driver is `modernc.org/sqlite`, the CGO-free SQLite
implementation. That keeps the CGO_ENABLED=0 static builds intact and the
musl/Alpine container image working unchanged — the choice that ruled out
`mattn/go-sqlite3`.

**Users.** The dashboard's accounts are managed only from the CLI — user
management never goes through the browser:

```console
$ ctmgr user add alice --admin        # bootstrap the first admin (hidden password prompt, asked twice)
$ printf '%s\n' "$PASSWORD" | ctmgr user add bob --password-stdin
$ ctmgr user list
USERNAME  ADMIN  CREATED
alice     yes    2026-12-08 10:15
bob       no     2026-12-08 10:16
$ ctmgr user remove bob
```

Rules worth knowing:

- Usernames are 1–32 characters, lowercase-first (letters, digits,
  underscore, dash), and case is normalized to lowercase — `Alice` is
  stored as `alice`.
- Passwords are at least 8 characters, hashed with **argon2id** (64 MiB,
  per-user salt) — the plaintext is never stored, and
  `--password-stdin` strips exactly one trailing newline, so
  `printf '%s\n' "$PW"` is the canonical pipe.
- The **last admin can never be removed**; the error tells you to create
  another admin first (`ctmgr user add <username> --admin`).
- `ctmgr user add` works even before the hosts are fully configured — it
  reads the config's `serve` section leniently, so an empty or missing
  config file just means the database defaults.

## 6. First run

With a stack in place (step 4) and the config written (step 5):

```console
$ ctmgr host check
✓ whoami
✓ docker CLI
✓ docker compose
✓ stacks dir
✓ tar
```

Five probes, in order:

1. **whoami** — runs `whoami` remotely and compares it to `host.user`. A
   mismatch reports `connected as "X", config expects "Y"`.
2. **docker CLI** — `command -v docker` on the remote host.
3. **docker compose** — `docker compose version` on the remote host.
4. **stacks dir** — checks the configured `stacks_dir` exists remotely. This
   one is a **warning only**: a failure is printed with `✗` but does not
   affect the exit code.
5. **tar** — `command -v tar` on the remote host; backups need it. Also a
   **warning only** (`tar not found on the remote host; backups need it`).

Exit codes: `host check` exits **0** when all hard checks pass (a
stacks-dir or tar finding is a warning), **1** otherwise. Note that host
check results are advisory — every probe's output and exit code comes from
the remote host, so the checks cannot be a security boundary: the SSH
channel itself is ([ADR-0002](adr/0002-ssh-remote-exec-no-agent.md)).

Then check your stacks:

```console
$ ctmgr status
STACK  CONFIGURED  RUNNING  STATE
nginx  1.27.4      1.27.4   OK
```

Each stack row is one of:

- **OK** — every tracked variable is satisfied (see below; in the
  single-`IMG_TAG` case: some running image reference ends in
  `:<IMG_TAG>`).
- **DRIFT** — something is running, but at least one tracked variable is
  unsatisfied: no running image reference ends in `:<value>` for it. The
  detail names the stale variables. This covers both a stale running tag
  and digest-pinned images (a digest reference never matches a plain
  tag). Drift is informational: **the command still exits 0**.
- **STOPPED** — nothing is running: the project's containers are all exited
  (a deliberate `docker compose stop`, a crash) or it has none at all. A
  stopped stack is its own state, **never drift**
  ([ADR-0003](adr/0003-stack-discovery-conventions.md), amended 2026-12-08),
  and is informational like drift: exit 0. The RUNNING column shows the
  **last-run image** (`ps -a` sees exited containers too).
- **UNCONFIGURED** — the stack has no tracked variable (see below); exit 1.
- **ERROR** — a probe failed (transport, truncation, malformed output);
  exit 1. One broken stack does not hide the state of the others.

ctmgr never changes anything to resolve drift — status only reports
([ADR-0003](adr/0003-stack-discovery-conventions.md)).

### Per-variable status (multi-var stacks)

A compose file may interpolate more than one image variable — `web` on
`image:${IMG_TAG}` and `db` on `image:${IMG_TAG_DB}`, for example (that is
exactly what `ctmgr upgrade <stack> VAR=TAG …` edits). Status tracks each
variable the compose file references **and** `.env` defines **and** that
follows the IMG_TAG* naming convention (below), and compares it against
the running set independently:

```console
$ ctmgr status webapp
STACK   CONFIGURED  RUNNING     STATE
webapp  2.1.0       2.1.0,16.4  DRIFT
  ↳ IMG_TAG=2.1.0: satisfied
  ↳ IMG_TAG_DB=16.5: no running image ends in :16.5
```

(CONFIGURED keeps the v0.1.x form — the bare `IMG_TAG` value — even when
other variables are tracked; `IMG_TAG` itself gets no detail line, its
value IS the CONFIGURED cell. Every other tracked variable gets one `↳`
detail line.)

### The IMG_TAG* naming convention

A ctmgr-managed tag variable is **`IMG_TAG`** exactly, or
**`IMG_TAG_<SUFFIX>`** — case-sensitive, the suffix holding letters,
digits, and underscores (`IMG_TAG_DB`, `IMG_TAG_REDIS`,
`IMG_TAG_WEB2`). This is the tracking convention of both `status` and
`upgrade` ([ADR-0003](adr/0003-stack-discovery-conventions.md), amended
2026-12-08):

- A compose-referenced, `.env`-defined variable **outside** the convention
  — an image **NAME** like `IMG_NAME_DB`, a port, a setting — is only an
  informational note (`IMG_NAME_DB: not tracked (naming convention:
  IMG_TAG*)`): it is never compared against the running images and never
  causes drift by itself. (An image name can never match a tag suffix, so
  tracking one would manufacture permanent false drift — the exact bug
  the convention prevents on image-name-driven stacks like tandoor.)
- A stack driven only by non-convention variables is **UNCONFIGURED**
  (exit 1) with a detail naming the convention, so the fix — renaming the
  tag variables to `IMG_TAG_<SUFFIX>` — is discoverable.
- `upgrade` accepts `VAR=TAG` pairs **only** for convention-matching
  variables; anything else is refused before any remote command:

  ```
  ✗ refusing to upgrade: variable "IMG_NAME_DB" is not a ctmgr-managed tag variable (naming convention: IMG_TAG or IMG_TAG_<SOMETHING>); nothing was changed
  ```

The rules, all per [ADR-0003](adr/0003-stack-discovery-conventions.md) as
amended 2026-12-08:

- **Tracked = referenced ∩ defined ∩ IMG_TAG*.** Status scans the compose
  file for `${VAR}` references (a plain `grep` over the file — no compose
  invocation) and reads their values from `.env` in one pass. A variable
  compose references but `.env` does not define is an informational note,
  not a state change.
- **Satisfied = some RUNNING image ends in `:<value>`.** Suffix match,
  last-colon semantics — `registry:5000/app:16.4` satisfies
  `IMG_TAG_DB=16.4` without its registry port being mistaken for the tag.
- **Any unsatisfied tracked variable → DRIFT**, naming the stale ones.
  Variables compose does not reference are invisible to status by design:
  a service pinned to a literal image (no `${VAR}`) never drifts.
- **A variable with no value in `.env` cannot participate** and is noted
  (`VAR=: no value in .env`), never a drift cause by itself.
- **Stopped stacks claim no per-var state** — the comparison runs over
  running containers only.

Useful options: `ctmgr status --stack nginx` limits the report to one stack
(exact directory-name match; a filter that matches nothing is an error, not
an empty table). If the stacks dir itself is missing remotely, status says
so and points at `host check`:

```
ctmgr: stacks dir "containers" not found on the remote host — run 'ctmgr host check' to diagnose
```

## 7. Multiple container hosts

Everything above manages **one** container host. ctmgr also manages
several: define a `hosts:` map instead of the single `host:` block
([ADR-0012](adr/0012-multi-host.md)), and select which host a command
talks to with the global `--host` flag:

```yaml
hosts:
  ct-a:
    address: 10.0.0.11             # same fields as the host: block,
    user: ctmgr                    # per entry
    key: ~/.ssh/ctmgr_ed25519
    known_hosts: ~/.ssh/known_hosts
  ct-b:
    address: 10.0.0.12:2222
    user: ctmgr
    key: ~/.ssh/ct-b_ed25519
    known_hosts: ~/.ssh/known_hosts
stacks_dir: containers              # global default; a hosts entry may
                                    # override it with its own stacks_dir
```

Host names (`ct-a`, `ct-b`) are yours to choose — letters, digits,
underscore, dash (they must be file-name-safe: they appear in
`stacks.<host>` keys and in error messages).

**Selecting a host.** With two or more hosts defined, every
host-touching command needs `--host`:

```console
$ ctmgr status --host ct-a
$ ctmgr backup web --host ct-b
$ ctmgr upgrade web 1.27.4 --host ct-a
```

Without the flag, a multi-host config is an error that names your
options — copy one:

```
$ ctmgr status
ctmgr: config defines multiple hosts (ct-a, ct-b): select a host explicitly with --host; specify one with --host, e.g. --host ct-a|ct-b
```

A config with exactly one `hosts:` entry (or the legacy `host:` block)
never needs `--host` — the single host is implicit. An unknown name is
an error naming the hosts the config actually defines.

**Legacy configs keep working unchanged.** Your existing single-host
`host:` config is not deprecated and needs no migration: it keeps
working with no `--host` flag, and internally it is one implicit host
named `default`. `host:` and `hosts:` cannot be mixed — a config
defining both is rejected with the move instructions in the error.

**Per-stack overrides move to `stacks.<host>.<stack>`.** With several
hosts, the same stack name usually exists on each, so the flat
`stacks.<stack>` keying is ambiguous and the nested form is required:

```yaml
stacks:
  ct-a:
    web:                           # stacks.<host>.<stack>
      backup:
        mode: stop-start
  ct-b:
    web:
      backup:
        mode: live
```

(The flat `stacks.<stack>` form remains valid under the legacy `host:`
block, and a nested `stacks:` block under a hosts-form config is
rejected — a stack named like a host would silently change meaning.)

**Config alias vs. remote hostname.** These are two different names and
ctmgr never conflates them ([ADR-0012](adr/0012-multi-host.md)):

- The **config host name** (`ct-a`) is an addressing alias — the
  `--host` selector and the `stacks.<host>` key. It exists only in the
  config.
- The **remote hostname** (what `uname -n` reports on the container
  host) is what tarball names carry and what the local backup tree is
  keyed by (§8): `backup.dir/<hostname>/<stack>/`. A tarball pulled via
  `--host ct-a` lands under the container host's own hostname, not under
  `ct-a`. Consequently `ctmgr list backups --host <name>` filters by the
  **remote hostname** directory — a purely local listing (it needs no
  SSH, so it cannot map the alias to a hostname).

**Scaffolding a multi-host config.** `ctmgr init` always writes the
`hosts:` format: it prompts for a **host name** (default `default`, so a
freshly scaffolded single-host setup behaves like the legacy one) before
the connection fields. Non-interactively, `--host-name` sets the map key:

```console
$ ctmgr init --host-name ct-a --address 10.0.0.11 --user ctmgr \
    --key ~/.ssh/ctmgr_ed25519 --known-hosts ~/.ssh/known_hosts
```

To add a second host later, append it under `hosts:` by hand — `init`
never overwrites an existing config.

## 8. Backups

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
  keep_local: 0                   # pulled tarballs kept per stack on the CONTROL host; 0 = keep everything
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

`keep_local` opts each stack into **local retention** (pruning the pulled
copies under `<dir>/<hostname>/<stack>/` to the newest N, oldest first).
Unlike `keep_remote` there is no default to fall back to: `keep_local: 0`
**is** the default and means **keep everything locally** — the v0.1.x
posture, so upgrading never starts deleting backups on its own, and an
explicit `keep_local: 0` (or leaving it unset) is the same unlimited policy.
A negative value is rejected at load. Prune safety mirrors the remote rule:
only names matching exactly this host+stack's tarball pattern are candidates
(other stacks, other hosts, and stray files are never touched), and prune
failures are warnings on a successful backup, never errors
([ADR-0004](adr/0004-backup-model.md), amended 2026-12-08).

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

## 9. Troubleshooting quick reference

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
| `tar not found on the remote host; backups need it` (host check, `✗` but exit 0) | `tar` missing on the container host | Install `tar` — backups create the remote tarball with it |
| `ctmgr: stacks dir "…" not found on the remote host — run 'ctmgr host check' to diagnose` (status, exit 1) | Same, seen from `status` | Create the dir; `host check` confirms |
| `connected as "X", config expects "Y"` | Wrong user in config, or key installed for a different account | Align `host.user` with the key's account |
| `docker CLI not found on the remote host; install Docker` | Docker not installed / not on PATH for that user | Install Docker on the container host |
| `docker compose plugin not found; install the compose plugin` | Compose plugin missing | Install the compose plugin |

## 10. Upgrading & rolling back a stack

ctmgr automates the upgrade/rollback flow
([ADR-0005](adr/0005-upgrade-and-rollback.md), amended 2026-12-07), built
around one rule: **the `docker compose pull` IS the tag-existence check** —
a tag that cannot be pulled never reaches a running container.

### `ctmgr upgrade <stack> <tag | VAR=TAG…>`

Two argument forms ([ADR-0005](adr/0005-upgrade-and-rollback.md), as
amended for multi-var): a single bare tag rewrites `IMG_TAG` — the v0.1.x
behavior, unchanged — and one or more `VAR=TAG` pairs rewrite those
variables instead. Mixing a bare tag with pairs, or repeating a variable,
is an argument error. Every requested variable must already be configured
in the stack's `.env`, and every requested AND current value must pass the
tag charset gate, all before any remote command runs.

What the upgrade does, in order:

1. **Drift advisory.** If the stack is already in drift (running tag ≠
   configured tag) — or the status probe fails — the upgrade continues but
   notes it: `advisory: stack status is drift (…); continuing`. Drift is
   never a blocker ([ADR-0003](adr/0003-stack-discovery-conventions.md)).
   The probe lists all of the stack's containers (`docker compose ps -a`,
   per the ADR-0003 amendment), so a deliberately stopped stack reports
   STOPPED — its own state, no advisory — and upgrading it simply pulls the
   new tag and brings the stack up on it.
2. **Snapshot.** The stack's `.env` is copied, before any edit, to the
   rollback sidecar `<stacks_dir>/<stack>/.ctmgr-rollback.env` (mode
   `0600`, a full copy of the file). A snapshot failure aborts with `.env`
   unmodified.
3. **Variable rewrite.** Each requested variable in the remote `.env` is
   rewritten to its new tag, one `VAR=TAG` at a time in sorted-variable
   order. The edits are all-or-nothing: ANY failure restores `.env` from
   the sidecar — a full copy of the file, so every variable is undone at
   once — and aborts loudly; a half-edited `.env` never survives.
4. **`docker compose pull` — verification.** This is the tag-existence
   check. If the pull fails, `.env` is restored from the sidecar, the
   sidecar is removed, and the stack is untouched — the old containers
   keep running, and no `up -d` is ever attempted:

   ```
   ✗ web tag 1.27.4 is not pullable — .env restored to 1.27.3, sidecar removed; stack untouched (old containers still running)
   ```

5. **`docker compose up -d`.** Recreates the containers with the pulled
   images.
6. **Verification.** The image set compose now expects (`config --images`)
   must all be running; a compose too old for `config --images` falls back
   to a running-tag heuristic.
7. **Report.** The upgrade ends with a `✓` line and an affected/untouched
   report of the image refs the rewrite changed and the ones it did not
   (services with their own tags in compose.yml are untouched — a variable
   that no service interpolates changes no image):

   ```
   $ ctmgr upgrade web 1.27.4
   ✓ web 1.27.3 → 1.27.4
   affected images: nginx:1.27.4
   untouched images: redis:7.2-alpine

   $ ctmgr upgrade web IMG_TAG=1.27.4 IMG_TAG_DB=16.5
   ✓ web IMG_TAG=1.27.3, IMG_TAG_DB=16.4 → IMG_TAG=1.27.4, IMG_TAG_DB=16.5
   affected images: nginx:1.27.4, postgres:16.5
   untouched images: redis:7.2-alpine
   ```

   The verification needs no multi-var machinery: the `config --images`
   expected-set check resolves ALL `.env` interpolations, so every changed
   variable shows up in the running-set comparison.

   The rollback sidecar stays on the host after a successful upgrade
   (`<stacks_dir>/<stack>/.ctmgr-rollback.env`) and is overwritten by the
   next upgrade — single generation, only the most recent upgrade is
   restorable.

### Failure behavior — no automatic rollback

The only automatic undo is the pull failure above. After a **successful**
pull, ctmgr never rolls back on its own — the admin decides (per
[ADR-0005](adr/0005-upgrade-and-rollback.md)). The failure output names the
recovery commands and preserves the sidecar:

- **Deploy (`up -d`) failure** — the images are already local, so `.env`
  stays at the new tag and the sidecar is kept:

  ```
  ✗ web deploy failed after successful pull; images are local; .env left at 1.27.4; run 'ctmgr rollback web' or fix and re-run
  rollback sidecar kept at containers/web/.ctmgr-rollback.env
  ```

- **Verification failure** — the stack may be running mixed versions; the
  exact recovery commands are printed and the sidecar is kept:

  ```
  ✗ web verification failed — stack may be running mixed versions; recovery: 'ctmgr rollback web' (the pre-upgrade .env is preserved) or 'ctmgr backup web' first
  cause: image(s) in the compose file but not running: nginx:1.27.4
  rollback sidecar kept at containers/web/.ctmgr-rollback.env
  ```

### `ctmgr rollback <stack>`

Restores `.env` from the sidecar (a remote `cp` of the full file — every
variable the last upgrade touched is restored at once, and rollback tags
never enter a remote command, so whatever the old `.env` held is
restorable), re-runs
the same pull / `up -d` / verify core, and on success consumes the sidecar:

```
$ ctmgr rollback web
✓ web 1.27.4 → 1.27.3
rollback sidecar consumed
```

With no sidecar present there is nothing to restore:

```
✗ web no rollback point for web (containers/web/.ctmgr-rollback.env does not exist); only the most recent upgrade is restorable
```

On **any** rollback failure (restore, pull, deploy, verification) the
sidecar is kept — fix the cause and re-run `ctmgr rollback <stack>`.

### Tag charset rule

Every tag entering a remote command must match `^[A-Za-z0-9._-]+$`
(letters, digits, dot, underscore, dash — **no colon**). This applies to
the new `<tag>` argument and to the stack's current `IMG_TAG` alike.
Digest-pinned stacks are explicitly unsupported: a value containing `:`
(a full image reference or `sha256:…`) refuses loudly before anything is
changed:

```
✗ web refusing to upgrade: invalid tag "1.27 4": character(s) " " not allowed; tags must match ^[A-Za-z0-9._-]+ (docker tag charset; no colon — full image refs with registries are not valid IMG_TAG values); nothing was changed
```

A digest-pinned current `IMG_TAG` hits the same gate and asks you to
`fix the .env manually first`.

### Manual fallback

The manual equivalent, if you ever need it: edit the stack's `.env` on the
host (set `IMG_TAG` to the new version), run `docker compose pull` then
`docker compose up -d` in the stack directory, and verify with
`docker compose ps` or `ctmgr status` — until the new tag is actually
running, status reports **DRIFT** (`no running image ends in
:<IMG_TAG>`), and it keeps reporting drift — ctmgr will not correct it for
you. To roll back manually, set `IMG_TAG` back to the previous version and
repeat.

## 11. Running ctmgr from a container

For hosts where you'd rather not install a binary at all, an Alpine-based
image is published to `ghcr.io/epiclabs-cc/ctmgr` on every version tag
(version tags plus a rolling `latest`; multi-arch: `linux/amd64` +
`linux/arm64`).

**What's inside.** Alpine 3.25, the ctmgr binary at
`/usr/local/bin/ctmgr`, `ssh-keygen` (from `openssh-client`, for
`ctmgr ssh-keygen`), and CA certificates. There is deliberately **no docker
CLI in the image** — ctmgr drives the *remote* host's docker over SSH, so
the container is a CLI runner: it SSHes out to the container host just like
the standalone binary would. (The daemon-era mounts below predate `serve`:
running the daemon from the container also works — it too only SSHes out —
but `serve` additionally writes the SQLite database under
`~/.local/share/ctmgr` (see §5, the database), which is not among the
volumes below; mount a directory for it if you run `serve` this way.)

**Volumes.** The image runs as root with `HOME=/root`, so the state that the
bare-metal layout keeps under `$HOME` must be mounted:

| Container path             | Holds                                   |
| -------------------------- | --------------------------------------- |
| `/root/.config/ctmgr`      | `config.yaml` (see §5)                  |
| `/root/.ssh`               | the SSH key, `known_hosts` (see §3)     |
| `/root/backups/ctmgr`      | local backup copies (see §8)            |

`deploy/compose.yml` in the repository wires exactly those mounts. Copy it
somewhere persistent, then:

```console
$ docker compose run --rm ctmgr host check
$ docker compose run --rm ctmgr status
```

Since every invocation is a fresh `run --rm` container, an interactive
one-off works too — useful for the initial `ctmgr init`:

```console
$ docker compose run --rm -it ctmgr init
```

**Upgrading ctmgr in a container.** The image tag is the upgrade path:
bump the version in `deploy/compose.yml` and `docker compose pull`. If you
run `ctmgr self-update` inside a container anyway, it warns and proceeds —
replacing only the container-local binary (see §12).

## 12. Updating ctmgr itself

`ctmgr self-update` checks GitHub for a newer published release and, by
default, installs it in place. Use `--check` for a dry-run:

```console
$ ctmgr self-update --check
ctmgr 0.1.0 → v0.2.0 available: https://github.com/epiclabs-cc/ctmgr/releases/tag/v0.2.0
$ ctmgr self-update
downloading ctmgr_0.2.0_linux_amd64.tar.gz from https://github.com/epiclabs-cc/ctmgr/releases/download/v0.2.0/ctmgr_0.2.0_linux_amd64.tar.gz
installed: replaced /usr/local/bin/ctmgr with v0.2.0 — run 'ctmgr version' to confirm
```

**v0.1.0 note.** v0.1.0 shipped with an asset-selection bug in
self-update: it looked for `ctmgr_v…` archives that don't exist (GoReleaser
names archives with the version *without* the leading `v`). Binaries from
before v0.1.1 must update manually once (download the release archive, or
rebuild from source); from v0.1.1 onward self-update works against all
future releases.

**What is verified.** The release archive is downloaded and its sha256 is
checked against the release's `checksums.txt` *before* anything is
extracted or replaced. A mismatch is a loud error and changes nothing.
Only the `ctmgr` member of the archive is extracted; the replacement is
written next to the current binary and `rename`d over it atomically, so a
failed update leaves the old binary exactly as it was. Setting
`GITHUB_TOKEN` in the environment raises the GitHub API rate limit
(optional; it is sent only to the API, never on asset downloads).

**Inside a container?** Self-update replaces only the container-local
binary, which is why it prints a warning first — the upgrade path for
container users is the image: bump the version in `deploy/compose.yml`
and `docker compose pull` (see §11).

**Manual path.** If self-update cannot run (broken binary, no network
from the control host), re-download the archive for your platform from
[the releases page](https://github.com/epiclabs-cc/ctmgr/releases), verify
it against `checksums.txt` (`sha256sum -c checksums.txt`), and unpack the
`ctmgr` binary over the old one. Self-update releases exist for
linux/amd64 and linux/arm64 only.

See [ADR-0011](adr/0011-publishing-and-self-update.md) for the policy
behind the artifact contract and the atomic-replace design.

## 13. The daemon: serve, schedules, dashboard, and RelWatch

Phase 2 ([ADR-0013](adr/0013-phase-2-serve.md)) turns ctmgr into a
daemon-era tool: one process serving a JSON API under `/api/v1` and a
server-rendered HTML dashboard, backed by the SQLite store
([§5, the database](#the-database)), running scheduled backups, and —
optionally — consulting RelWatch for update availability. Everything the
daemon does is a thin handler over the same `internal/` packages the CLI
uses, so CLI and daemon never disagree.

### Running `serve`

The [install script](#2-get-the-binary) wires the service unit (systemd
`Type=simple` / OpenRC `command_background`) that runs
`ctmgr serve` as the operator user. Manually, run it in the foreground:

```console
$ ctmgr serve
ctmgr serve: listening on 127.0.0.1:8080 (JSON API under /api/v1; press Ctrl-C to stop)
```

- **Bootstrap rule:** the daemon refuses to start while the database has
  zero users — create the first admin first
  (`sudo -u <operator> ctmgr user add <operator> --admin`, §2/§5 above).
  This makes an unauthenticated open dashboard a misconfiguration, not a
  default.
- **Listening:** `127.0.0.1:8080` by default — loopback, so a bare install
  exposes nothing. Override in the config (`serve.listen`) or per run
  (`ctmgr serve --listen "0.0.0.0:8080"`; IPv6 literals need brackets).
- **Getting to the dashboard from another machine (non-loopback):** either
  recipe works — name the hosts that may reach the daemon, or put a proxy
  in front of it:
  1. **`serve.allowed_hosts` entries** — bind a wider interface
     (`serve.listen: 0.0.0.0:8080` binds every interface) and list the
     names a browser may use in `serve.allowed_hosts`:

     ```yaml
     serve:
       listen: 0.0.0.0:8080
       allowed_hosts:
         - 192.168.1.10      # the control host's LAN IP
         - ctmgr.lan.example.com
         - 192.168.1.0/24    # CIDR: every IP-literal Host in the subnet
     ```

     Entries are host names (optionally with `:port`) or **CIDR prefixes**
     (`192.168.1.0/24`, IPv4 or IPv6 — a `/`-entry is validated as a
     prefix at load time). A CIDR entry matches IP-literal Host headers
     ONLY: it admits browsing the dashboard directly by IP address —
     `http://192.168.1.55:8080` passes anywhere in the subnet. A domain
     Host never matches a CIDR entry; domain-based access needs the
     domain itself as an entry, because the guard does no DNS resolution
     — that is the DNS-rebinding defense.
     A wildcard bind is fail-closed on the Host guard
     ([ADR-0013 amended](adr/0013-phase-2-serve.md)): the daemon derives
     no allowed host from `0.0.0.0` (it names every interface, so no Host
     header can ever match it) — with no `allowed_hosts` entries, a
     wildcard listen answers only loopback Hosts and every other browser
     gets `421 {"error":"host header not allowed — add the address to
     serve.allowed_hosts or access via localhost"}`. The serve banner
     prints the same hint when it starts that way. A NON-wildcard LAN
     bind (`serve.listen: 192.168.1.10:8080`) also lets clients address
     the daemon by that listen address.
  2. **The reverse-proxy pattern** — keep the loopback bind and expose
     the proxy's host name instead (next bullet).
- **TLS is the reverse proxy's job.** ctmgr never speaks TLS: expose the
  dashboard beyond localhost by putting a TLS-terminating proxy (nginx,
  Caddy) in front of it. The ADR-0013 rule stands: default to loopback,
  and only widen the bind (`--listen 0.0.0.0:…`) when a proxy (or an
  equally trusted network) is in front of it — and name the reachable
  hosts in `serve.allowed_hosts` (the proxy's own name, or the public
  host name when the proxy forwards the original Host; otherwise every
  proxied request is answered 421).
- **Shutdown:** Ctrl-C / SIGTERM stops accepting, lets in-flight requests
  finish (bounded at 10 s), and winds down an in-flight scheduled backup
  cleanly.

### The dashboard (read-only)

Point a browser at the listen address and sign in with a dashboard user.
The pages: **login**, **home** (one card per configured host — address,
stacks dir, discovered stack count, and whether the host was reachable —
plus the daemon version and whether RelWatch is configured),
**host** (the same STACK / CONFIGURED / RUNNING / STATE table as
`ctmgr status`, drift and STOPPED included, with the `↳` detail lines and
RelWatch availability beneath each row), **history** (backup and upgrade
runs, from the same database the CLI records into), and **schedules**
(the read-only schedule list).

The dashboard is deliberately VISIBILITY-ONLY
([ADR-0013](adr/0013-phase-2-serve.md)): there are no upgrade or rollback
buttons and no browser-triggered stack writes. State-changing flows keep
requiring the CLI — and therefore a shell on the control host. Schedule
management stays CLI-or-API too (below): a signed-in admin can create,
patch, and remove schedules through the JSON API, but the dashboard's own
schedule page remains the read-only list, and a non-admin session gets 403
from every schedule write.

### Backup schedules

Schedules are rows in the daemon's database, managed from the CLI — or,
for a signed-in admin session, through the API's schedule endpoints (the
dashboard itself stays read-only):

```console
$ ctmgr schedule set --host default --cron "0 3 * * *"          # host-wide: every stack on the host
✓ schedule 1 created: host default (host-wide) --cron "0 3 * * *"
$ ctmgr schedule set --host default --stack db --cron "0 */6 * * *"
$ ctmgr schedule list
ID      HOST      STACK        CRON        ENABLED  NEXT RUN (UTC)
1       default   (host-wide)  0 3 * * *   yes      2026-12-09 03:00
2       default   db            0 */6 * * *  yes      2026-12-09 06:00
$ ctmgr schedule remove 2
✓ schedule 2 removed
```

- The cron expression is the **standard 5-field syntax** (minute hour
  day-of-month month day-of-week), validated at creation — an invalid
  expression is rejected before it is stored.
- Without `--stack` the schedule covers the host's whole stacks directory
  (every discovered stack, one at a time). A duplicate (host, stack) pair
  is rejected — remove the existing schedule first.
- `--run-on-next-start` opts the schedule into firing **once at the
  daemon's next start** — the laptop/desktop pattern for hosts that are
  off at the scheduled time.

The daemon's tick loop evaluates the schedules every 60 s and runs the due
ones through the same `internal/backup` path the CLI uses, recording every
run into backup history. Semantics worth knowing:

- **Durable anchor:** each schedule's last-run time is persisted, so a
  daemon restart neither re-fires a just-run schedule nor loses a firing
  that came due while the daemon was down (the next cron slot after the
  restart catches it).
- **One backup at a time, daemon-wide:** a firing that arrives while
  another backup runs is skipped and refires on the next tick.
- **Failures count as runs:** a schedule that fails (SSH down, backup
  error) is recorded as a failed history row and stamps the last-run
  anchor, so an hourly schedule does not hammer a dead host every 60 s —
  it retries at its next cron slot.

### RelWatch availability (optional)

If `serve.relwatch.url` is configured, the host page and the per-stack
status API gain availability data fed by RelWatch's JSON API — ctmgr
consumes RelWatch, it never duplicates it:

```yaml
serve:
  relwatch:
    url: https://relwatch.example.com
    token: <bearer token>        # optional; sent only to RelWatch
```

- Availability is matched against each stack's **running** image
  references (already fetched for the status view — no extra SSH round
  trip), one RelWatch fetch per request, bounded at 3 s.
- `update_available` (is RelWatch's `latest_tag` semver-newer than the
  configured tag?) is claimed only for `IMG_TAG` when the configured tag
  is actually running; other tracked variables and drifted stacks surface
  the informational `latest_tag` only.
- **Degrade, never fail:** an unconfigured, unreachable, slow, or
  unmatched RelWatch renders as "no availability" and logs a daemon-log
  line — it is never an error and never blocks anything.

### The JSON API

The API shares the dashboard's session token — one token, two transports:
the `ctmgr_session` cookie (dashboard) and `Authorization: Bearer <token>`
(API). `POST /api/v1/login` with `{"username": "…", "password": "…"}`
returns the raw token and expiry:

```json
{"token": "…", "expires_at": "2026-12-08T22:15:04Z"}
```

Routes (all under `/api/v1`): `POST /login`, `POST /logout`,
`GET /status` (version, uptime, host/user counts, RelWatch configured),
`GET /hosts`, `GET /hosts/{host}/stacks`,
`GET /hosts/{host}/stacks/{stack}/status`, `GET /history/backups`,
`GET /history/upgrades`, and schedule CRUD (`GET /schedules`,
`POST /schedules`, `PATCH/DELETE /schedules/{id}` — the one API write
surface, matching the CLI's schedule management). Every route requires a
valid session; the schedule WRITES additionally require an ADMIN session —
a signed-in non-admin (a plain dashboard user) may list schedules but gets
403 from `POST`/`PATCH`/`DELETE` — so a token leak from a read-only
account cannot rewrite who gets backed up when. Stack reads dial the
container host server-side, per request, lazily: nothing dials until a
route is hit, and an unreachable host becomes an actionable JSON error,
never a bare 500.
