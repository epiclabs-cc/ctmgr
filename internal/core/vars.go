package core

import "regexp"

// tagVarRe is the IMG_TAG* variable-naming convention: the exact-case prefix
// IMG_TAG, optionally followed by an underscore and one or more variable-name
// characters (IMG_TAG_DB, IMG_TAG_WEB). The whole name matches varNameRe
// ([A-Za-z0-9_]+) by construction, so every IsTagVar-accepted name is also a
// valid SetConfiguredTag varName — no extra charset gate is needed.
var tagVarRe = regexp.MustCompile(`^IMG_TAG(_[A-Za-z0-9_]+)?$`)

// IsTagVar reports whether name is a ctmgr-managed image TAG variable:
// exactly IMG_TAG or IMG_TAG_<SUFFIX> (case-sensitive; the suffix may hold
// letters, digits, and underscores). This is the tracking convention of the
// per-var status (ADR-0003, amended 2026-12-08) and the upgrade VAR gate: a
// stack variable that is referenced by the compose file AND defined in .env
// but does NOT match the convention — an image NAME like IMG_NAME_DB, a
// port, a setting — is never drift-tracked and never upgradeable; status
// reports it as an informational note instead of comparing it against the
// running images (an IMG_NAME value would never match a tag suffix anyway,
// so tracking it would manufacture permanent false drift).
func IsTagVar(name string) bool {
	return tagVarRe.MatchString(name)
}
