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
