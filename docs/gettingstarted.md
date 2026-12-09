# Getting started with ctmgr

The linear first-time path: install, bootstrap, connect one host, look at
your stacks, back one up, upgrade it. This page gives you a working setup;
the [deployment guide](deployment.md) is the reference for everything it
links to.

## 1. What is ctmgr?

ctmgr manages container stacks on remote Docker hosts over SSH: it backs
them up, shows what image versions are running and where they drift from
the configured tags, and upgrades a stack's images with a one-command
rollback. It is agentless — the only things it needs on the container host
are an SSH server, the `docker`/`docker compose` CLIs, and `tar`. A small
daemon can also serve a dashboard and run backup schedules so you don't
have to be at a shell.

## 2. Install

The one-command path (Linux; download, checksum-verify, install, and wire
up the systemd or OpenRC service — detected automatically):

```console
$ curl -fsSL -o install.sh https://github.com/epiclabs-cc/ctmgr/releases/latest/download/install.sh
$ chmod +x install.sh
$ sudo ./install.sh
```

Review the script before running it — it is plain `bash`; read it
[here](https://github.com/epiclabs-cc/ctmgr) (the same file lives at the
repository root: `install.sh`). Useful flags: `--user <name>` (the operator
user the service runs as), `--version <tag>`, `--no-service` (binary only),
`--uninstall`; see [deployment.md §2](deployment.md#2-get-the-binary) for
all of them.

Alternatives, one line each (details in
[deployment.md §2](deployment.md#2-get-the-binary)):

- **Plain binary** — download a tagged release from the
  [releases page](https://github.com/epiclabs-cc/ctmgr/releases) or a
  CI-built binary from GitHub Actions, and drop it on your `PATH`.
- **Container image** — `ghcr.io/epiclabs-cc/ctmgr` (Alpine, amd64+arm64);
  see [deployment.md §11](deployment.md#11-running-ctmgr-from-a-container).
- **From source** — `git clone https://github.com/epiclabs-cc/ctmgr && cd
  ctmgr && go build ./cmd/ctmgr`.

## 3. Bootstrap the daemon

The daemon refuses to run until at least one dashboard user exists, and
user management is CLI-only — it never goes through the browser. Create
the first admin **as the user the service runs as** (the database lives in
that user's home directory; install.sh prints exactly this line for the
operator it chose):

```console
$ sudo -u <operator> /usr/local/bin/ctmgr user add <operator> --admin
Password for <operator>: ********
Confirm password: ********
✓ <operator> created (admin)
```

(You'll be prompted twice for a hidden password. Scripting it instead?
`printf '%s\n' "$PASSWORD" | sudo -u <operator> /usr/local/bin/ctmgr user
add <operator> --password-stdin`.)

Then start the service (install.sh already enables + starts it, but start
it explicitly if it is not up yet — the daemon exits until the admin above
exists, and systemd retries it automatically every few seconds):

```console
$ sudo systemctl start ctmgr      # systemd
$ sudo rc-service ctmgr start     # OpenRC
```

Now open the dashboard at `http://127.0.0.1:8080` and sign in with the
admin account. The default bind is **localhost only** — a bare install
exposes nothing externally. To reach the dashboard from your workstation,
either name the hosts that may reach the daemon
(`serve.listen: 0.0.0.0:8080` + `serve.allowed_hosts` entries in the
config — a wildcard bind is fail-closed on the Host guard, so loopback
Hosts plus `allowed_hosts` are all that is ever answered) or put a
TLS-terminating reverse proxy (nginx/Caddy) in front of it; ctmgr itself
never speaks TLS. See
[deployment.md §13](deployment.md#13-the-daemon-serve-schedules-dashboard-and-relwatch).

## 4. Connect your first host

`ctmgr init` scaffolds the config file (it never overwrites an existing
one). Every question has a sensible default — press Enter to accept it:

```console
$ ctmgr init
host name [default]:
Container host address ("host" or "host:port"): host.example.com
SSH user to connect as [you]: ctmgr
Path to the private SSH key [~/.ssh/ctmgr_ed25519]:
Path to the known_hosts file [~/.ssh/known_hosts]:
Remote stacks directory [containers]:
wrote /home/you/.config/ctmgr/config.yaml

next steps:
  - the private key /home/you/.ssh/ctmgr_ed25519 does not exist yet — run 'ctmgr ssh-keygen' to generate a dedicated ed25519 keypair (no passphrase) and get the ready-to-run ssh-copy-id command
  - ctmgr verifies host keys strictly — record the host key in your known_hosts before the first ctmgr run (ctmgr refuses unknown hosts by design; verify the host key out-of-band first):
      ssh-keyscan host.example.com >> ~/.ssh/known_hosts
  - run 'ctmgr host check'
  - the full walkthrough, including every config field, is in docs/deployment.md
```

> **Why a dedicated user on the container host?** Use an account like
> `ctmgr`, not your personal login or `root` (see
> [deployment.md §3](deployment.md#3-set-up-ssh-access)).

`ctmgr ssh-keygen` generates the keypair (no passphrase — ctmgr cannot
prompt for one) and prints the commands to run:

```console
$ ctmgr ssh-keygen
generated ed25519 keypair:
  private key: '/home/you/.ssh/ctmgr_ed25519'
  public key:  '/home/you/.ssh/ctmgr_ed25519.pub'

next steps:
  1. install the public key on the remote host:
       ssh-copy-id -i '/home/you/.ssh/ctmgr_ed25519.pub' ctmgr@host.example.com
  2. ctmgr verifies host keys strictly — record the host key in your
     known_hosts before the first ctmgr run (ctmgr refuses unknown hosts
     by design; verify the host key out-of-band first):
       ssh-keyscan host.example.com >> ~/.ssh/known_hosts
```

Run both printed commands (the keyscan one first is fine), then confirm
the host is ready:

```console
$ ctmgr host check
✓ whoami
✓ docker CLI
✓ docker compose
✓ stacks dir
✓ tar
```

Five probes: who you connected as, the remote `docker` CLI, the compose
plugin, the stacks directory (a warning if missing), and `tar` (needed by
backups, also a warning if missing). Exit 0 means the hard checks passed.

## 5. See your stacks

```console
$ ctmgr status
STACK    CONFIGURED  RUNNING  STATE
nginx    1.27.4      1.27.4   OK
grafana  11.3.0      11.2.2   DRIFT
  ↳ no running image ends in :11.3.0
pihole   2024.07     2024.07  STOPPED
  ↳ no running containers (stack stopped); last image: 2024.07
```

- **OK** — some running image ends in `:<configured tag>`.
- **DRIFT** — something is running, but no image carries the configured
  tag (stale version, or digest-pinned). Informational: ctmgr reports it,
  it never fixes it on its own.
- **STOPPED** — the stack's containers are all exited (a deliberate stop
  or a crash). Also informational — "not running" is its own state, never
  drift.

(A stack without an `IMG_TAG` in its `.env` shows **UNCONFIGURED**, and a
probe failure shows **ERROR** — both make the command exit 1. Stacks are
directories under the remote `stacks_dir`, each with a `compose.yml` and a
`.env` declaring `IMG_TAG`; see
[deployment.md §4](deployment.md#4-prepare-the-container-host).)

## 6. Back up a stack

```console
$ ctmgr backup nginx
✓ nginx /home/you/backups/ctmgr/host1/nginx/host1_nginx_20261207-0905_UTC.tar.gz
1 ok, 0 failed
```

Every backup lands twice: on the container host (under
`backup.remote_dir`, default `~/backups/ctmgr`) and pulled to the control
host (under `backup.dir/<hostname>/<stack>/`, default
`~/backups/ctmgr/<hostname>/<stack>/`). `ctmgr backup --all` backs up
every discovered stack; `--mode stop-start` stops the stack for the tar
and brings it back up (databases deserve that, or their own dump tools —
see [deployment.md §8](deployment.md#8-backups)).

List what was pulled (local-only: works even when the host is down):

```console
$ ctmgr list backups
host1/nginx: 1 backups, 3.2 KB
  host1_nginx_20261207-0905_UTC.tar.gz   3.2 KB   2026-12-07 09:05
```

Retention: the container host keeps the newest `keep_remote` tarballs per
stack (default 7); local copies are kept forever by default (`keep_local:
0` = keep everything). See
[deployment.md §8](deployment.md#8-backups) for the knobs.

## 7. Upgrade & roll back

```console
$ ctmgr upgrade nginx 1.27.5
✓ nginx 1.27.4 → 1.27.5
affected images: nginx:1.27.5
untouched images: redis:7.2-alpine
```

The upgrade rewrites `IMG_TAG` in the stack's `.env`, pulls the new images
— **the pull IS the tag-existence check: a tag that cannot be pulled is
undone automatically, and the old containers keep running** — then
recreates the containers and verifies the running set. Didn't like it?

```console
$ ctmgr rollback nginx
✓ nginx 1.27.5 → 1.27.4
rollback sidecar consumed
```

Before any edit the upgrade snapshots `.env` to a rollback sidecar on the
host, so `ctmgr rollback <stack>` always restores the exact pre-upgrade
file and re-deploys it (single generation: only the most recent upgrade is
restorable). The full flow — multi-variable upgrades, failure behavior,
the manual fallback — is in
[deployment.md §10](deployment.md#10-upgrading--rolling-back-a-stack).

## 8. What's next?

- **The dashboard** (`http://127.0.0.1:8080`) shows every configured host
  and its stacks' status (drift included), plus backup/upgrade history and
  your schedules. It is strictly read-only: upgrades and rollbacks stay
  CLI-only by design, so a browser can never rewrite a production `.env`.
- **Schedules** — let the daemon back stacks up on a cron schedule while
  you sleep:
  `ctmgr schedule set --host default --cron "0 3 * * *"`. The daemon's
  tick loop runs one backup at a time through the same code path the CLI
  uses. See
  [deployment.md §13](deployment.md#13-the-daemon-serve-schedules-dashboard-and-relwatch).
- **RelWatch availability** (optional) — point
  `serve.relwatch.url` at a RelWatch instance and the dashboard flags
  stacks whose configured tag is behind the registry's latest. See
  [deployment.md §13](deployment.md#13-the-daemon-serve-schedules-dashboard-and-relwatch).
- **More hosts** — define a `hosts:` map and select with `--host`; see
  [deployment.md §7](deployment.md#7-multiple-container-hosts).
- **Keeping ctmgr itself current** — `ctmgr self-update` (dry-run first:
  `ctmgr self-update --check`); see
  [deployment.md §12](deployment.md#12-updating-ctmgr-itself).
- **Reaching the dashboard from another machine** — bind wider
  (`serve.listen: 0.0.0.0:8080`) and name the hosts or subnets that may
  reach the daemon in `serve.allowed_hosts` (host names, or CIDR prefixes
  like `192.168.1.0/24` for direct browse-by-IP access). See
  [deployment.md §13](deployment.md#13-the-daemon-serve-schedules-dashboard-and-relwatch)
  and [ADR-0013](adr/0013-phase-2-serve.md) (wildcard listens fail closed
  on the Host guard, so unlisted Hosts get an actionable 421).
- **When something breaks** — the
  [troubleshooting table](deployment.md#9-troubleshooting-quick-reference)
  covers the common messages (unknown host keys, passphrase-protected
  keys, missing stacks dir).
- **The design, in full** — every decision has an ADR; start at
  [docs/adr/](adr/) (the daemon is
  [ADR-0013](adr/0013-phase-2-serve.md)).
