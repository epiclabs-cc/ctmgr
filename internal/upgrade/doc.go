// Package upgrade implements stack image upgrades and the rollback sidecar
// (ADR-0005, as amended: pull-as-verify).
//
// The pull IS the tag-existence check: Upgrade rewrites the stack's IMG_TAG
// only after snapshotting .env to a rollback sidecar
// (<stackDir>/.ctmgr-rollback.env, a full copy of the pre-upgrade .env,
// 0600, single generation — the next upgrade overwrites it), and if
// `docker compose pull` then fails, .env is restored from the sidecar and
// the stack is left untouched. A successful pull is followed by
// `docker compose up -d` and a post-rewrite verification of the running
// images; on a deploy or verification failure the sidecar is KEPT so
// `ctmgr rollback` can restore it.
//
// Rollback is the inverse move: it copies the sidecar back over .env and
// re-runs the SAME deploy/verify core (deployAndVerify — pull, up -d,
// verify). On success the sidecar is consumed; on any failure it is kept so
// the rollback can be re-attempted. Rollback's tags never enter a remote
// command — the restore is a file copy, so no charset gate applies to
// rollback tags; they are parsed only for display (From/To).
//
// Every tag entering a remote command is gated by core.ValidateTag
// (^[A-Za-z0-9._-]+$, no colon), so a digest-pinned IMG_TAG ("sha256:...")
// refuses to upgrade loudly before anything changes. The flow is generalized
// to multi-var upgrades (UpgradeVars, the ADR-0005 amended follow-up):
// `VAR=TAG` pairs, preflighted per variable before any remote command, ONE
// sidecar snapshot before the FIRST edit, edits in sorted-variable order,
// and any edit failure restores the FULL .env from the sidecar — rollback
// needs no changes, one cp restores every variable at once. Upgrade (the
// bare-tag entry) is the single-variable case, IMG_TAG, unchanged.
//
// Drift is advisory at upgrade time (ADR-0003): a DRIFT or UNCONFIGURED
// status adds a note to the Result's Detail and never blocks the upgrade.
package upgrade
