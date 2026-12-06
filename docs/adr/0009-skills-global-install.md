# ADR-0009 — Matt Pocock skills installed globally, not per-project

Date: 2026-12-06
Status: Accepted

## Context

Matt Pocock's skills repository (https://github.com/mattpocock/skills, MIT)
provides general-purpose engineering skills — `tdd`, `code-review`,
`grilling`, `diagnosing-bugs`, and others — that are useful across all of the
owner's projects, not just ctmgr. OpenCode discovers skills from
`~/.config/opencode/skills` or via a `"skills"` array in the global
`opencode.json`; a bare project-root `skills/` directory is NOT
auto-discovered. An earlier plan called for cloning the repo into a per-project
`skills/` directory, which would have meant repeating the install and
staying in sync across every repo.

## Decision

- Install the skills repo **once, globally**: a single git clone at
  `~/dev/skills/mattpocock-skills`, registered in the global
  `~/.config/opencode/opencode.json` via a `"skills"` array entry pointing at
  the repo's inner `skills/` directory.
- Per-repo behavior is configured by running the `setup-matt-pocock-skills`
  skill once per project. In ctmgr this happens in M0, using a **local-file
  ticket tracker** until the GitHub remote (epiclabs-cc/ctmgr) exists; it may
  switch to GitHub issues later.
- The obsolete empty project-root `skills/` directory is removed — OpenCode
  would not discover it anyway.
- Global sources have lower precedence than project sources, so any project
  can still override an individual skill locally if needed.

## Consequences

- One place to update: `git pull` in `~/dev/skills/mattpocock-skills` refreshes
  the skills for every project at once.
- Skills appear in every OpenCode session across all projects — appropriate,
  since they are general-purpose.
- The skills install itself is an owner-side environment step, not part of the
  ctmgr repo; the repo only records that per-repo setup ran (see AGENTS.md).
- Any future project-specific skill can live in the repo and take precedence
  over the global copy.
