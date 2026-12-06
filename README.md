# ctmgr

ctmgr is a simple container manager for container stacks running on a remote Docker (or, after v1, Podman) host.

Phase 1 is a CLI covering three core jobs:

- run backups of container stacks (tar-based, with retention),
- show which image versions a stack is running and where they drift from the configured tag,
- upgrade a stack's image version, and roll back.

It talks to the container host over SSH using the remote `docker compose` CLI — no agent is installed on the host.

Status: pre-alpha scaffolding. See [PROJECT-BRIEF.md](PROJECT-BRIEF.md) for the full brief and [docs/adr/](docs/adr/) for architecture decisions.
