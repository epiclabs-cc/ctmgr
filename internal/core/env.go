package core

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"github.com/epiclabs-cc/ctmgr/internal/ssh"
)

// ReadConfiguredTag reads the stack's .env over SSH and returns the IMG_TAG
// value, plus whether one was configured at all (ADR-0003).
//
// The .env content is remote output and therefore untrusted: it is only ever
// parsed into the returned tag (compared/displayed by callers), and the tag
// is never re-interpolated into a remote command.
func ReadConfiguredTag(ctx context.Context, r ssh.Runner, stackDir string) (tag string, configured bool, err error) {
	vars, err := ReadConfiguredVars(ctx, r, stackDir, []string{"IMG_TAG"})
	if err != nil {
		return "", false, err
	}
	t, ok := vars["IMG_TAG"]
	return t, ok, nil
}

// ReadConfiguredVars reads the stack's .env over SSH with ONE cat and
// returns the current values of the requested variables (the multi-var
// upgrade's preflight read). A variable that has no assignment in the file
// is simply absent from the returned map — the caller decides what "not
// configured" means. A missing .env yields an empty, non-nil map; any other
// failure (transport, truncation, permissions) is a real error.
//
// Like ReadConfiguredTag, the content is untrusted remote output: it is only
// ever parsed into the returned values, never re-interpolated into a remote
// command.
func ReadConfiguredVars(ctx context.Context, r ssh.Runner, stackDir string, vars []string) (map[string]string, error) {
	res, err := r.Run(ctx, "cat "+ssh.QuotePOSIX(stackDir+"/.env"))
	if err != nil {
		return nil, fmt.Errorf("read .env in %s: %w", stackDir, err)
	}
	if res.Truncated {
		return nil, truncatedErr(".env in " + stackDir)
	}
	if res.ExitCode != 0 {
		// A missing .env means the stack is simply not configured (nothing
		// declares the requested variables yet). Any other failure —
		// permissions, a directory in place of the file — is a real error
		// and surfaces with the remote's own stderr.
		if strings.Contains(res.Stderr, "No such file") {
			return map[string]string{}, nil
		}
		return nil, fmt.Errorf("cat %s/.env failed with exit code %d (stderr: %s)",
			stackDir, res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	out := make(map[string]string, len(vars))
	for _, v := range vars {
		if value, ok := parseEnvVar(res.Stdout, v); ok {
			out[v] = value
		}
	}
	return out, nil
}

// parseEnvIMGTag parses .env content as untrusted input and returns the last
// IMG_TAG value.
func parseEnvIMGTag(content string) (tag string, found bool) {
	return parseEnvVar(content, "IMG_TAG")
}

// parseEnvVar parses .env content as untrusted input and returns the last
// assignment of varName. Rules: lines are trimmed (CRLF tolerated); `export `
// is tolerated as a prefix; comment lines (leading `#`) are ignored;
// surrounding single or double quotes on the value are stripped; the LAST
// assignment wins (a later assignment is the one a shell would export).
func parseEnvVar(content, varName string) (value string, found bool) {
	value, found = "", false
	for _, line := range strings.Split(content, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		key, val, ok := strings.Cut(line, "=")
		if !ok {
			continue // not a KEY=VALUE line: ignore it
		}
		if strings.TrimSpace(key) != varName {
			continue
		}
		value, found = stripQuotes(strings.TrimSpace(val)), true
	}
	return value, found
}

// stripQuotes removes one matching pair of surrounding single or double
// quotes, the way a POSIX shell would when sourcing the file.
func stripQuotes(v string) string {
	if len(v) >= 2 {
		if (v[0] == '"' && v[len(v)-1] == '"') || (v[0] == '\'' && v[len(v)-1] == '\'') {
			return v[1 : len(v)-1]
		}
	}
	return v
}

// tagRe is the charset gate for every tag that will enter a remote command
// (SetConfiguredTag's sed/printf, upgrade's commands): docker tag charset,
// explicitly WITHOUT the colon, so a full image reference with a registry
// or a digest-pinned IMG_TAG (e.g. "sha256:...") is rejected up front —
// those stacks cannot be upgraded and must fail loudly before anything is
// changed. It also excludes sed-replacement metacharacters (&, \) and the
// sed delimiter (|) by construction, which is what makes the rewrite below
// injection-proof.
var tagRe = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

// varNameRe is the caller contract for SetConfiguredTag's varName: a .env
// variable name is letters, digits, and underscores (it is embedded in
// grep/sed patterns and, unquoted inside the sed script, must not carry
// shell-relevant characters).
var varNameRe = regexp.MustCompile(`^[A-Za-z0-9_]+$`)

// tagCharsetNote is the shared tail of every tag-validation error: what is
// accepted and why the colon is excluded.
const tagCharsetNote = "tags must match ^[A-Za-z0-9._-]+ (docker tag charset; no colon — full image refs with registries are not valid IMG_TAG values)"

// ValidateTag reports whether tag is a valid IMG_TAG value: non-empty and
// fully matching ^[A-Za-z0-9._-]+ (docker tag charset; no colon — full refs
// with registries are not valid IMG_TAG values). The error names the
// offending characters, so a typo like "1.2 3" or a digest-pinned value is
// actionable at a glance.
func ValidateTag(tag string) error {
	if tag == "" {
		return fmt.Errorf("invalid tag %q: empty; %s", tag, tagCharsetNote)
	}
	if !tagRe.MatchString(tag) {
		return fmt.Errorf("invalid tag %q: character(s) %q not allowed; %s",
			tag, offendingChars(tag), tagCharsetNote)
	}
	return nil
}

// ValidateVarName reports whether varName matches ^[A-Za-z0-9_]+ — the
// caller contract of SetConfiguredTag's varName (it is embedded in grep/sed
// patterns and, unquoted inside the sed script, must not carry
// shell-relevant characters). Exported so multi-var callers can preflight
// EVERY variable before any remote command runs (the zero-command
// guarantee of the upgrade preflight).
func ValidateVarName(varName string) error {
	if !varNameRe.MatchString(varName) {
		return fmt.Errorf("invalid variable name %q: variable names must match ^[A-Za-z0-9_]+", varName)
	}
	return nil
}

// offendingChars collects the characters of s that are outside the tag
// charset, deduplicated, in order of first appearance — the exact offending
// characters for ValidateTag's error message.
func offendingChars(s string) string {
	seen := map[rune]bool{}
	var b strings.Builder
	for _, c := range s {
		if isTagChar(c) || seen[c] {
			continue
		}
		seen[c] = true
		b.WriteRune(c)
	}
	return b.String()
}

// isTagChar reports whether c is in the IMG_TAG charset [A-Za-z0-9._-].
func isTagChar(c rune) bool {
	switch {
	case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		return true
	}
	return c == '.' || c == '_' || c == '-'
}

// SetConfiguredTag sets <varName>=<tag> in the stack's remote .env,
// replacing an existing assignment or appending a new one (the upgrade
// flow's rewrite step, ADR-0005).
//
// Caller contract (documented AND enforced, defense in depth): varName must
// match ^[A-Za-z0-9_]+ and tag must pass ValidateTag; anything else is
// rejected before any remote command runs. The tag charset gate is what
// makes the sed below injection-proof: after validation, varName and tag
// contain no single quotes, no sed pattern delimiters (|), and no
// sed-replacement metacharacters (&, \) by construction, and they are still
// embedded through ssh.QuotePOSIX so anything that slips through arrives at
// the remote shell inert.
//
// Presence check: grep -qE '^[[:space:]]*(export[[:space:]]+)?<var>[[:space:]]*='
// — exit 0 means the variable is present (in ANY form the reader accepts:
// bare or `export `-prefixed, with optional spaces around `=`) and the file
// is rewritten in place:
//
//	sed -i -E 's|^[[:space:]]*(export[[:space:]]+)?<var>[[:space:]]*=.*|<var>=<tag>|' <envpath>
//
// (the -E and the pattern MUST stay separate from -i: GNU sed binds a
// short-flag argument to -i, so `sed -iE` silently turns "E" into a backup
// suffix and leaves the file untouched). The rewrite normalizes the matched
// line to canonical <var>=<tag>: the `export ` prefix and any spaces around
// `=` are dropped on write, because compose .env files want canonical
// KEY=VALUE lines anyway.
//
// exit 1 means it is absent and a line is appended:
//
//	printf '%s\n' '<var>=<tag>' >> <envpath>
//
// Any other exit code (2 is grep's "error", e.g. unreadable file) is a real
// error surfacing with the remote's stderr tail.
//
// Replace semantics: the sed replaces EVERY line the reader would accept as
// a <var> assignment (bare or export-prefixed, spaces around `=` included),
// so a .env with duplicate IMG_TAG lines ends up with all of them set to
// <tag>.
// That is deliberate: the reader (ReadConfiguredTag) is last-wins, so the
// writer setting all lines keeps the two views consistent. A future
// multi-var editor (VAR=TAG upgrade, recorded follow-up) must keep the same
// all-lines rule per variable.
//
// CRLF caveat: a .env edited on Windows keeps CRLF endings on untouched
// lines, while the sed-rewritten line and the appended line use LF. The
// shell sources either fine, so this is documented here, not handled.
func SetConfiguredTag(ctx context.Context, r ssh.Runner, stackDir, varName, tag string) error {
	if err := ValidateVarName(varName); err != nil {
		return err
	}
	if err := ValidateTag(tag); err != nil {
		return fmt.Errorf("cannot set %s in %s/.env: %w", varName, stackDir, err)
	}

	envPath := ssh.QuotePOSIX(stackDir + "/.env")
	// The pattern mirrors the reader (parseEnvIMGTag): the variable may be
	// written bare or export-prefixed, with optional spaces around `=`. Any
	// line matching this ERE would be seen by the reader, so it must be
	// rewritten, not appended after. varName is [A-Za-z0-9_]+ (validated
	// above), so it is safe inside the ERE.
	grepPat := fmt.Sprintf("^[[:space:]]*(export[[:space:]]+)?%s[[:space:]]*=", varName)
	grepRes, err := r.Run(ctx, "grep -qE "+ssh.QuotePOSIX(grepPat)+" "+envPath)
	if err != nil {
		return fmt.Errorf("check for %s in %s/.env: %w", varName, stackDir, err)
	}
	switch grepRes.ExitCode {
	case 0:
		// Rewrite, normalizing to canonical <var>=<tag>: the reader-accepted
		// `export ` prefix and spaces around `=` are dropped on write
		// (compose .env files want canonical KEY=VALUE lines). `-i` and `-E`
		// must be separate flags: GNU sed binds an attached short-flag
		// argument to -i, so `sed -iE` would treat "E" as a backup suffix and
		// silently leave the file untouched.
		sedScript := fmt.Sprintf("s|^[[:space:]]*(export[[:space:]]+)?%s[[:space:]]*=.*|%s=%s|", varName, varName, tag)
		sed := "sed -i -E " + ssh.QuotePOSIX(sedScript) + " " + envPath
		res, err := r.Run(ctx, sed)
		if err != nil {
			return fmt.Errorf("rewrite %s in %s/.env: %w", varName, stackDir, err)
		}
		if res.ExitCode != 0 {
			return fmt.Errorf("rewrite %s in %s/.env failed with exit code %d (stderr: %s)",
				varName, stackDir, res.ExitCode, strings.TrimSpace(res.Stderr))
		}
		return nil
	case 1:
		printf := fmt.Sprintf("printf '%%s\\n' %s >> %s", ssh.QuotePOSIX(varName+"="+tag), envPath)
		res, err := r.Run(ctx, printf)
		if err != nil {
			return fmt.Errorf("append %s to %s/.env: %w", varName, stackDir, err)
		}
		if res.ExitCode != 0 {
			return fmt.Errorf("append %s to %s/.env failed with exit code %d (stderr: %s)",
				varName, stackDir, res.ExitCode, strings.TrimSpace(res.Stderr))
		}
		return nil
	default:
		return fmt.Errorf("check for %s in %s/.env failed with exit code %d (stderr: %s)",
			varName, stackDir, grepRes.ExitCode, strings.TrimSpace(grepRes.Stderr))
	}
}
