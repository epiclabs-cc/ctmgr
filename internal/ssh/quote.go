package ssh

import "strings"

// QuotePOSIX single-quotes s so it can be interpolated safely into a remote
// shell command (CWE-78): inside single quotes every byte is literal, and an
// embedded single quote is escaped by closing the quote, emitting an
// escaped quote, and reopening it (close, escaped quote, reopen).
// It is defense in depth alongside config's stacks_dir character allowlist:
// a hostile value must be rejected up front, and anything that slips through
// must still arrive at the remote shell inert.
func QuotePOSIX(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
