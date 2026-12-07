# ADR-0010 — Streaming seam: `Runner.Stream`, tarball pull via remote `cat`, and the unquoted `remote_dir` allowlist

Date: 2026-12-07
Status: Accepted

## Context

`Runner.Run` caps each output stream at 8 MiB in memory (the B1 hardening):
bytes beyond the cap are discarded from the `Result`, `Result.Truncated`
reports the clipping, and a truncated result is treated as an error — never
as partial data. The M3 backup tarballs routinely exceed 8 MiB, so a pull
through `Run` would either fail or require buffering unbounded data in
memory. At the same time, ADR-0004 mandates the create-on-host-then-pull
model with host-side copies: the tarball is created on the container host
and pulled to the ctmgr host, and ctmgr installs no agent on the host
(ADR-0002), so the pull has to ride the SSH exec channel.

## Decision

- **`Runner` gains `Stream(ctx context.Context, cmd string, stdout
  io.Writer) (Result, error)`.** The command's stdout is written
  incrementally to the caller-provided writer and never buffered in memory;
  stderr stays captured and capped exactly like `Run`'s. Cancellation and
  process-reaping semantics are identical to `Run`. `Run` remains the home
  of small, bounded-by-design outputs (status probes, engine CLI output).
- **The pull is a remote `cat <file>` streamed through `Stream`.** No SCP
  protocol is implemented and no third-party SCP dependency is introduced —
  ADR-0001's standard-library-only allowlist holds. The transfer rides the
  same exec channel every other ctmgr command uses. Corruption is
  detectable because gzip embeds a CRC, and the pulled file's gzip header
  is verified (`gzip.NewReader`) before the backup is called good — a
  truncated or mangled transfer can never pass wearing a `.tar.gz` name.
- **`backup.remote_dir` is validated in `internal/config.ValidateRemoteDir`:**
  an optional leading `~` (alone or followed by `/` — `~user` paths are
  deliberately not allowed), then the same strict charset allowlist as
  `stacks_dir` (`[A-Za-z0-9._/-]+`, never starting with `-`). The path is
  therefore embedded **unquoted** in remote commands on purpose: quoting
  would defeat the remote shell's tilde expansion. The allowlist makes the
  unquoted embedding injection-proof by construction — no shell
  metacharacter can exist in the string (CWE-78, defense by construction).
  Every other remote argument (stack paths, listed file names) is still
  `QuotePOSIX`-quoted per the standing rule.
- **ADR-0004's model is preserved unchanged:** the tarball is created on the
  container host, pulled, and retained host-side — the host copy is the
  second copy, a safety net alongside the pulled local file.
- **DST fall-back is documented, not worked around.** Falling back to
  standard time can repeat a wall-clock minute, so two backups in the same
  repeated minute would want the same per-minute name
  (`hostname_stack_YYYYMMDD-HHmm.tar.gz`). The `[ -f ]` name-collision probe
  fails loudly in that case ("backup already exists for this minute; retry
  in a minute") instead of silently overwriting or racing a concurrent
  backup. A silent overwrite is worse than a loud retry.

## Consequences

- Every fake runner in the test suite (ADR-0008) implements `Stream` — the
  `Runner` interface grew, so all fakes grew with it.
- Streaming callers must keep draining the writer: backpressure flows to
  the remote process by design. A slow or stalled local disk throttles the
  transfer rather than buffering it.
- The backup core (`tarPullRetain` — name, tar, pull, verify, retention) is
  shared by both ADR-0004 modes; live and stop-start differ only in what
  happens around the core.
- `keep_remote: 0` is indistinguishable from an unset field (plain `int`
  zero value), so an explicit `0` normalizes to the default (7). Keeping
  zero remote copies is not expressible in v1; this is documented on
  `config.BackupConfig`.
