# ctmgr

ctmgr is a simple container manager for container stacks running on a remote Docker (or, after v1, Podman) host.

Phase 1 is a CLI covering three core jobs:

- run backups of container stacks (tar-based, with retention),
- show which image versions a stack is running and where they drift from the configured tag,
- upgrade a stack's image version, and roll back.

It talks to the container host over SSH using the remote `docker compose` CLI — no agent is installed on the host.

Status: pre-alpha scaffolding. See [PROJECT-BRIEF.md](PROJECT-BRIEF.md) for the full brief and [docs/adr/](docs/adr/) for architecture decisions.

## Usage

ctmgr reads a YAML config from `--config`, `$CTMGR_CONFIG`, or (by default)
`~/.config/ctmgr/config.yaml`:

```yaml
host:
  address: host.example.com       # required; "host" or "host:port"
  user: ctmgr                     # required; SSH user to connect as
  key: ~/.ssh/id_ed25519          # required; unencrypted private key (~ expanded)
  known_hosts: ~/.ssh/known_hosts # required; strict host-key verification
stacks_dir: containers            # optional; default "containers"
```

Secrets never need to live in the config file: set `CTMGR_SSH_KEY` to override
`host.key`.

The remote user must have a POSIX-compatible login shell (`sh`, `bash`, or
`dash`) — ctmgr's probes assume it.

The first thing to run after writing a config is the host check. It verifies
SSH connectivity, the connecting user, and the remote `docker` /
`docker compose` CLIs:

```
$ ctmgr host check
✓ whoami
✓ docker CLI
✓ docker compose
✗ stacks dir: stacks dir containers not found (stack discovery needs it)
```

`host check` exits 0 when all hard checks pass (the stacks-dir finding is a
warning only), and 1 otherwise. Its results are advisory: every probe's
output and exit code comes from the remote host, so a compromised remote can
make every check report OK — the security boundary is the SSH channel itself,
not these probes. If the host's key is not in `known_hosts`
yet, ctmgr refuses to connect — verify the host key out-of-band, then add it:

```
ssh-keyscan host.example.com >> ~/.ssh/known_hosts
```

A non-standard SSH port needs `-p` in the keyscan and `host:port` in the
config:

```yaml
host:
  address: host.example.com:2222   # "host" or "host:port"
```

```
ssh-keyscan -p 2222 host.example.com >> ~/.ssh/known_hosts
```

See [docs/deployment.md](docs/deployment.md) for a step-by-step single-host deployment guide — including the [install script](docs/deployment.md#2-get-the-binary) (one command: download, checksum-verify, install, and wire up systemd or OpenRC), the [Backups section](docs/deployment.md#7-backups) and [Updating ctmgr itself](docs/deployment.md#11-updating-ctmgr-itself) (`ctmgr self-update`). A container image (`ghcr.io/epiclabs-cc/ctmgr`, Alpine) is published on release tags; see [Running ctmgr from a container](docs/deployment.md#10-running-ctmgr-from-a-container).

## Status

`ctmgr status` lists every stack in the configured `stacks_dir` and compares
the configured image tag with what is actually running:

```
$ ctmgr status
STACK     CONFIGURED  RUNNING    STATE
nginx     1.27.4      1.27.4     OK
grafana   11.3.0      11.2.2     DRIFT
  ↳ no running image ends in :11.3.0
pihole    -           2024.07    UNCONFIGURED
```

The RUNNING column shows the tag portion of each running image (or its
digest form, e.g. `sha256:...`, for digest-pinned images), and non-OK rows
are followed by an indented detail line explaining why.

A stack is in `drift` when no running image ends in `:<IMG_TAG>` — this
covers both a stale running tag and images running by digest. Drift is
informational: the command still exits 0, because nothing needs fixing
right now. `unconfigured` rows (missing `.env` or `IMG_TAG`) and `error`
rows make the command exit 1. ctmgr never changes anything to resolve
drift — status only reports (see
[ADR-0003](docs/adr/0003-stack-discovery-conventions.md)).

Stack conventions:

- one directory per stack under `stacks_dir`,
- `compose.yml` (preferred) or `docker-compose.yml` in the stack root,
- `.env` with `IMG_TAG` in the stack root.

## Upgrades & rollback

`ctmgr upgrade <stack> <tag>` rewrites the stack's `IMG_TAG`, and
`ctmgr upgrade <stack> VAR=TAG [VAR=TAG…]` rewrites any configured
variables (snapshotting `.env` to a rollback sidecar first, all-or-nothing),
pulls the new images — the pull IS the tag-existence check, so a failed
pull is undone automatically — recreates the containers, and verifies the
running set; `ctmgr rollback <stack>` restores the pre-upgrade `.env`
(every variable at once) and re-deploys. See
[docs/deployment.md, section 9](docs/deployment.md#9-upgrading--rolling-back-a-stack)
and [ADR-0005](docs/adr/0005-upgrade-and-rollback.md).
