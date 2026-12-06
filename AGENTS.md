# AGENTS.md for ctmgr

* Matt Pocock's skills (https://github.com/mattpocock/skills) are installed GLOBALLY (clone at ~/dev/skills/mattpocock-skills, registered in global opencode.json). Per-repo setup via setup-matt-pocock-skills ran in M0 with a local-file ticket tracker; a switch to GitHub issues (epiclabs-cc/ctmgr) is planned but deferred.
* This project will be open source, Apache 2.0 licensed.
  * We will use GitHub and an org I already have established:
    * epiclabs-cc/ctmgr

## Agent skills

### Issue tracker

Issues and specs live as local markdown under `.scratch/`; a switch to GitHub Issues (epiclabs-cc/ctmgr) is planned but deferred. See `docs/agents/issue-tracker.md`.

### Triage labels

The five canonical default labels. See `docs/agents/triage-labels.md`.

### Domain docs

Single-context: one `GLOSSARY.md` (created lazily) plus `docs/adr/` (ADRs 0001–0009 exist). See `docs/agents/domain.md`.