# ADR-0012 — Multi-host configuration, selection, and per-host views

Date: 2026-12-08
Status: Accepted

## Context

v0.2.0's headline: ctmgr grows from one container host to several. Real
setups run more than one Docker host (ct01/ct02) with same-named stacks on
each, and one ctmgr binary on the control host should manage all of them
without duplicating configs.

[ADR-0006](0006-config-format-and-location.md) anticipated this shape at
v1 time — "multi-host support, if it comes later, is a config-list change —
not a factor in current design" — and the groundwork landed over v0.1:

- tarball names already embed the container host's own `uname -n`
  ([ADR-0004](0004-backup-model.md));
- the local backup tree is already host-major
  (`backup.dir/<hostname>/<stack>/`, ADR-0004 amended 2026-12-07);
- the library (backup/upgrade/core) already takes the host config as a
  parameter, so nothing below the config layer needs to know how many
  hosts exist ([ADR-0001](0001-go-single-binary-library-first.md)'s
  library-first payoff).

What was undecided was the config schema, how the two host forms coexist
with strict decoding, how a command picks its host, and how the naming in
the config relates to the naming in the backup tree.

## Decision

- **Config: a `hosts:` map of named host entries, with the legacy
  `host:` block kept working unchanged.** `hosts:` maps a host name
  (`^[A-Za-z0-9_-]+$`, file-name-safe — it appears in `stacks.<host>`
  keys, error messages, and addressing) to the same fields the legacy
  block carries (`address`, `user`, `key`, `known_hosts`), plus an
  optional per-host `stacks_dir` override. A legacy single-host config
  keeps working with zero migration: at load it becomes an implicit host
  named `default`, so every command works with no `--host` flag exactly
  as before. `host:` and `hosts:` are mutually exclusive — a config
  defining both is rejected at decode with the move instructions in the
  error.
- **The `stacks:` key is polymorphic and disambiguated at decode.** Flat
  (`stacks.<stack>`) belongs to the legacy form; nested
  (`stacks.<host>.<stack>`) belongs to the hosts form. Both shapes cannot
  live on one struct under one YAML key, so the document is decoded
  through one of two strict shadow structs (`configFlatStacks` /
  `configNestedStacks` in `internal/config`) chosen by the config's host
  form. This preserves everything strict decoding bought
  ([ADR-0006](0006-config-format-and-location.md)): unknown-field errors
  keep their file+line context, and no third type of key sneaks in. The
  flat form is rejected under `hosts:` (a stack named like a host would
  silently change meaning), and a nested form without `hosts:` is
  rejected with instructions for both directions. After load, both forms
  normalize into the same model: `Hosts` (name → connection config,
  always populated — legacy becomes `{"default": …}`) and `StacksByHost`
  (host → stack → overrides; legacy flat stacks land under `default`).
- **Selection: `--host <name>` is a global flag; implicit selection when
  unambiguous; a loud, actionable error when ambiguous.** With zero or
  one host (or a legacy config) every command works with no flag. A
  multi-host config without `--host` fails with an error wrapping
  `config.ErrAmbiguousHost`, restated at the cmd layer in the copyable
  `--host ct-a|ct-b` form naming the configured entries; an unknown name
  names the hosts the config actually defines. `ctmgr list backups --host`
  is deliberately a *different* flag: a local filter on the remote-hostname
  backup directory, not an entry selector (see the naming point below).
- **Per-host view: `HostView(name)` projects a single-host-shaped
  Config, so the library needed ZERO changes.** `Config.HostView` (and
  its `SelectHost` resolution core) rebuilds the exact shape the
  pre-multi-host consumers read — `Host` with the resolved per-host
  `stacks_dir`, `Stacks` flattened from `StacksByHost[name]` so
  `EffectiveBackup(stack)` keeps working, the global `Backup` policy —
  and drops the maps. A scoped diff verified that `internal/ssh`,
  `internal/core`, `internal/backup`, and `internal/upgrade` are
  untouched by the multi-host work: every command loads the config,
  selects the host, and hands the view down. This is ADR-0001's
  library-first boundary paying off exactly as designed.
- **Config host names are addressing aliases; the backup tree keeps the
  REMOTE hostname.** A config entry named `ct01` is a key for addressing
  (`--host ct01`) and per-host config (`stacks.ct01.web`); it never
  pretends to be the machine's identity. Tarball names and the local
  `backup.dir/<hostname>/` tree keep the container host's own `uname -n`
  (sanitized, captured at pull time), already established by ADR-0004.
  The two can differ, and `ctmgr list backups` therefore filters by the
  hostname directory, not the config alias — mapping alias → hostname
  would require SSH that a purely local listing refuses to do.
- **Onboarding writes and reads the new form.** `ctmgr init` scaffolds
  the `hosts:` format — a host-name prompt (default `default`) plus a
  `--host-name` flag for non-interactive use, validated by the same
  `config.ValidateHostName` rule the loader applies. `ctmgr ssh-keygen`
  reads configs leniently (`LoadConfigDefaults`); since a hosts-form
  decode leaves the legacy `Host` block empty, the loader projects one
  host into it through the same `HostView` machinery — the single
  `hosts:` entry, or the `default` entry when several exist — so
  `ctmgr ssh-keygen` prints real commands for hosts-form configs (a
  regression caught and fixed before landing); several entries without a
  `default` leave the fields empty so no arbitrary host is guessed.

## Consequences

- Legacy configs need zero migration, and freshly scaffolded configs
  behave like legacy ones when the host keeps its `default` name
  (`config.DefaultHostName` matches the implicit legacy name).
- For hosts-form configs, per-stack keying moves to the nested
  `stacks.<host>.<stack>` form; the legacy flat mirror (`Config.Stacks`)
  stays populated only for legacy configs and carries no decode role
  (`yaml:"-"`). The legacy mirrors exist until their consumers migrate;
  new code reads `Hosts` / `StacksByHost` / `HostView`.
- `--all-hosts` cross-host fan-out (backup/upgrade across every host in
  one command) is deferred: v0.2.0 is single-selection first — every
  command operates on exactly one host view. The selection seam is where
  fan-out will hang when it comes.
- The two-host e2e (`TestMultiHostSelectionE2E`) points both config
  entries at one fixture endpoint: it proves the plumbing — ambiguity
  error, per-name selection, the hostname-keyed backup tree — not true
  two-host diversity. A second, differently-shaped fixture host is a
  harness extension, not a schema question.
- Per-host `backup.*` blocks (a per-host backup policy instead of one
  global one) are not in the v0.2.0 schema; `EffectiveBackupFor`'s merge
  chain notes where they slot in when they arrive.
- `CTMGR_SSH_KEY` remains a legacy-form override only: one environment
  key cannot stand in for several hosts' keys, and hosts-form configs
  keep their per-entry keys.
