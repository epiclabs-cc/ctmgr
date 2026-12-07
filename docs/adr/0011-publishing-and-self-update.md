# ADR-0011 — Publishing: container image, GoReleaser artifact contract, and `ctmgr self-update`

Date: 2026-12-07
Status: Accepted

## Context

M5 turns ctmgr from a CI-built artifact into something a user can install
and keep updated. Three artifacts were already in place (M5.3): a
GoReleaser config and tagged-release workflow, an Alpine container image
published to `ghcr.io/epiclabs-cc/ctmgr` on version tags, and a
`deploy/compose.yml` sample. What remained undecided was how a
standalone-binary user upgrades ctmgr itself — a CLI that manages
*remote* stacks has, so far, no story for upgrading *itself*.

## Decision

### Publishing

- **Container image: `ghcr.io/epiclabs-cc/ctmgr`.** Alpine 3.25 base with
  exactly three contents: the ctmgr binary at `/usr/local/bin/ctmgr`,
  `ssh-keygen` (from `openssh-client`, because `ctmgr ssh-keygen` shells
  out to it), and CA certificates (TLS for any HTTPS the binary does).
  There is deliberately no docker CLI in the image — ctmgr drives the
  *remote* host's docker over SSH (ADR-0002).
- **Images publish on release tags only** — version tags (`v0.1.0`) plus
  a rolling `latest`, multi-arch (`linux/amd64` + `linux/arm64`). Ordinary
  pushes to `main` get a build-only docker job in CI (the image is
  compile-checked and smoke-run, never published), so the registry only
  ever holds what a tagged release vouches for.
- **The GoReleaser archive layout is the self-update contract.** A
  release `vX.Y.Z` ships `ctmgr_vX.Y.Z_linux_amd64.tar.gz` /
  `ctmgr_vX.Y.Z_linux_arm64.tar.gz` (GoReleaser's *default* archive
  naming — self-update constructs that exact name) plus `checksums.txt`
  (sha256, one `<sha256>  <filename>` line per artifact). `.goreleaser.yaml`
  documents the coupling in both directions: renaming either artifact
  breaks `self-update` silently.

### Self-update policy (`ctmgr self-update`)

- **Install-in-place in v0.1.0, owner decision.** The safer-looking
  check-only-first rollout was rejected deliberately: with almost no users
  yet, the cheapest way to find the install-path bugs is to let everyone
  exercise it from day one. `--check` exists as the dry-run; a
  downgrade-in-place flag does not (removing versions is what release
  history on GitHub is for).
- **Checksum verification before any replacement.** The downloaded
  archive's sha256 is compared against the release's `checksums.txt`
  *before* anything is extracted (CWE-354 posture). A mismatch is a loud
  error, the temp file is deleted, and nothing on disk changes.
- **Only the one expected member is extracted** (CWE-22 posture): entries
  named exactly `ctmgr`; path-escaping names (`..`, absolute paths) and
  symlink/hardlink entries abort the whole install; benign siblings
  (LICENSE, README.md) are skipped.
- **Atomic replace, same-filesystem by construction.** The extracted
  binary is written as `<dir-of-exec>/ctmgr.new-<pid>` (mode 0755 —
  release binaries are world-executable; preserving the old file's mode
  buys nothing), then `os.Rename`d over the running path. Because the
  `.new` file is created in the executable's own directory, the rename is
  always same-filesystem — the classic "rename across devices" failure
  cannot happen. Any failure removes the `.new` file; the original binary
  is untouched. The executable path comes from `os.Executable()`, which
  on Linux resolves `/proc/self/exe` — an extra symlink-walk is redundant,
  so none is done.
- **Container caveat:** if `/.dockerenv` exists, self-update prints a
  warning — `docker pull ghcr.io/epiclabs-cc/ctmgr:<tag>` is the real
  upgrade path; replacing an image layer's file is a mutation of the
  container-local copy at best — and then proceeds anyway (the warning is
  informational, not a blocker).
- **Size caps everywhere** (CWE-770 posture): 1 MiB for API JSON and
  `checksums.txt`, 200 MB for archives; responses beyond the cap are
  refused, not truncated silently. A fixed 30 s HTTP client timeout keeps
  a hung endpoint from hanging the CLI.
- **Standard library only** (ADR-0001 allowlist): net/http,
  archive/tar, compress/gzip, crypto/sha256. No third-party
  self-updater.
- **`GITHUB_TOKEN` raises the API rate limit when set, and is sent only
  to the API host** — asset downloads redirect to GitHub's CDN, and the
  token must not leak there.
- The repository slug is a constant in `internal/selfupdate`; change it
  (and the workflows) if the repository ever moves.

## Consequences

- `ctmgr self-update` never touches the running binary until every
  verification step has passed; the failure modes are "loud error,
  nothing changed" by construction, and the tests pin that for every
  failure path (checksum mismatch, truncated archive, escape entry,
  symlink entry, missing asset).
- Self-update and the container image are *both* upgrade paths for the
  same binary, with the image as the sanctioned one inside containers.
  Users who pin the image version get the atomicity of `docker pull`
  instead.
- The archive naming is now frozen API. Any future change (e.g. adding a
  `.sig` per archive) must keep `ctmgr_<tag>_<os>_<arch>.tar.gz` and
  `checksums.txt` byte-compatible or update `internal/selfupdate` in the
  same release.
- `ctmgr upgrade <stack> <tag>` (ADR-0005) and `ctmgr self-update` are
  deliberately different commands with different targets: the former
  upgrades a *stack's* images on the remote host, the latter upgrades the
  *CLI itself* on the control host.
