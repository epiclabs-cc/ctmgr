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
// Every tag entering a remote command is gated by core.ValidateTag
// (^[A-Za-z0-9._-]+$, no colon), so a digest-pinned IMG_TAG ("sha256:...")
// refuses to upgrade loudly before anything changes. v1 edits the single
// variable IMG_TAG; the editor (core.SetConfiguredTag) is var-parameterized
// for a recorded multi-var (VAR=TAG) follow-up.
//
// Drift is advisory at upgrade time (ADR-0003): a DRIFT or UNCONFIGURED
// status adds a note to the Result's Detail and never blocks the upgrade.
package upgrade
