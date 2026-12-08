# ctmgr

ctmgr manages container stacks on remote Docker hosts over SSH — backups,
status/drift checks, upgrades with rollback, and (since the daemon era) a
dashboard and scheduled backups.

Install with one command (Linux; download, checksum-verify, install, and
wire up the systemd or OpenRC service):

```console
$ curl -fsSL -o install.sh https://github.com/epiclabs-cc/ctmgr/releases/latest/download/install.sh
$ chmod +x install.sh
$ sudo ./install.sh
```

New here? **[docs/gettingstarted.md](docs/gettingstarted.md)** walks the
whole first-time path — bootstrap the daemon, connect a host, see your
stacks, back one up, upgrade it — in about ten commands.

## What it does

- **Agentless, over SSH** — ctmgr runs the *remote* `docker`/`docker
  compose` CLIs; nothing is installed on the container host
  ([ADR-0002](docs/adr/0002-ssh-remote-exec-no-agent.md)).
- **Status & drift** — `ctmgr status` compares each stack's configured
  tag with what is actually running; drift (no running image ends in
  `:<tag>`) is reported, never auto-fixed. Tag variables follow the
  `IMG_TAG*` naming convention (`IMG_TAG`, `IMG_TAG_DB`, …).
- **Backups with retention** — tar-based, two copies (container host +
  control host), per-stack `stop-start` or `live` mode, remote retention
  via `keep_remote`, optional local retention via `keep_local`.
- **Upgrade & rollback** — `ctmgr upgrade <stack> <tag>` pulls the new
  images (the pull is the tag-existence check: a failed pull is undone
  automatically, old containers keep running), recreates and verifies;
  `ctmgr rollback <stack>` restores the pre-upgrade `.env` from the
  rollback sidecar.
- **The daemon** — `ctmgr serve` runs a JSON API and a read-only,
  server-rendered dashboard on `127.0.0.1:8080`, records backup/upgrade
  history in an embedded SQLite database, and runs cron-scheduled backups
  ([ADR-0013](docs/adr/0013-phase-2-serve.md)).
- **RelWatch availability (optional)** — point `serve.relwatch.url` at a
  RelWatch instance and the dashboard flags stacks whose configured tag
  is behind the registry's latest. ctmgr consumes RelWatch; it never
  duplicates it.
- **Multi-host** — a `hosts:` config manages several container hosts;
  commands select one with `--host`
  ([ADR-0012](docs/adr/0012-multi-host.md)).

The two manuals:

- **[Getting started](docs/gettingstarted.md)** — the linear first-time path.
- **[Deployment guide](docs/deployment.md)** — the step-by-step reference:
  install ([§2](docs/deployment.md#2-get-the-binary)), SSH access
  ([§3](docs/deployment.md#3-set-up-ssh-access)), config
  ([§5](docs/deployment.md#5-write-the-config)), multiple hosts
  ([§7](docs/deployment.md#7-multiple-container-hosts)), backups
  ([§8](docs/deployment.md#8-backups)), troubleshooting
  ([§9](docs/deployment.md#9-troubleshooting-quick-reference)), upgrades &
  rollback ([§10](docs/deployment.md#10-upgrading--rolling-back-a-stack)),
  running from a container
  ([§11](docs/deployment.md#11-running-ctmgr-from-a-container)), updating
  ctmgr itself (`ctmgr self-update`,
  [§12](docs/deployment.md#12-updating-ctmgr-itself)), and the daemon
  ([§13](docs/deployment.md#13-the-daemon-serve-schedules-dashboard-and-relwatch)).

## For developers

- **Status:** pre-alpha scaffolding moving into the Phase 2 daemon era.
  The project brief is [PROJECT-BRIEF.md](PROJECT-BRIEF.md); every
  architecture decision has an ADR under [docs/adr/](docs/adr/), the
  daemon's design in
  [ADR-0013](docs/adr/0013-phase-2-serve.md).
- **Building:** `go build ./cmd/ctmgr` (Go 1.26, per `go.mod`); CI builds
  static `CGO_ENABLED=0` binaries for linux/amd64 + arm64 and publishes
  release archives, `checksums.txt`, an `install.sh`, and the
  `ghcr.io/epiclabs-cc/ctmgr` Alpine image
  ([ADR-0011](docs/adr/0011-publishing-and-self-update.md)).
- **Architecture:** a library-first single binary — all logic lives under
  `internal/` (config, ssh, core, backup, upgrade, onboard, store,
  server, relwatch, selfupdate), `cmd/` is thin flag parsing and printing
  ([ADR-0001](docs/adr/0001-go-single-binary-library-first.md)). The
  daemon wraps the same `internal/` packages the CLI uses.

Licensed under the Apache License 2.0.
