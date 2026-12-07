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
	res, err := r.Run(ctx, "cat "+ssh.QuotePOSIX(stackDir+"/.env"))
	if err != nil {
		return "", false, fmt.Errorf("read .env in %s: %w", stackDir, err)
	}
	if res.Truncated {
		return "", false, truncatedErr(".env in " + stackDir)
	}
	if res.ExitCode != 0 {
		// A missing .env means the stack is simply not configured (nothing
		// declares an IMG_TAG yet). Any other failure — permissions, a
		// directory in place of the file — is a real error and surfaces with
		// the remote's own stderr.
		if strings.Contains(res.Stderr, "No such file") {
			return "", false, nil
		}
		return "", false, fmt.Errorf("cat %s/.env failed with exit code %d (stderr: %s)",
			stackDir, res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	t, ok := parseEnvIMGTag(res.Stdout)
	return t, ok, nil
}

// parseEnvIMGTag parses .env content as untrusted input and returns the last
// IMG_TAG value. Rules: lines are trimmed (CRLF tolerated); `export ` is
// tolerated as a prefix; comment lines (leading `#`) are ignored; surrounding
// single or double quotes on the value are stripped; the LAST IMG_TAG wins
// (a later assignment is the one a shell would export).
func parseEnvIMGTag(content string) (tag string, found bool) {
	tag, found = "", false
	for _, line := range strings.Split(content, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue // not a KEY=VALUE line: ignore it
		}
		if strings.TrimSpace(key) != "IMG_TAG" {
			continue
		}
		tag, found = stripQuotes(strings.TrimSpace(value)), true
	}
	return tag, found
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
// Presence check: grep -q '^<var>=' — exit 0 means the variable is present
// and the file is rewritten in place:
//
//	sed -i 's|^<var>=.*|<var>=<tag>|' <envpath>
//
// exit 1 means it is absent and a line is appended:
//
//	printf '%s\n' '<var>=<tag>' >> <envpath>
//
// Any other exit code (2 is grep's "error", e.g. unreadable file) is a real
// error surfacing with the remote's stderr tail.
//
// Replace semantics: the sed replaces EVERY line starting with <var>=, so a
// .env with duplicate IMG_TAG lines ends up with all of them set to <tag>.
// That is deliberate: the reader (ReadConfiguredTag) is last-wins, so the
// writer setting all lines keeps the two views consistent. A future
// multi-var editor (VAR=TAG upgrade, recorded follow-up) must keep the same
// all-lines rule per variable.
//
// CRLF caveat: a .env edited on Windows keeps CRLF endings on untouched
// lines, while the sed-rewritten line and the appended line use LF. The
// shell sources either fine, so this is documented here, not handled.
func SetConfiguredTag(ctx context.Context, r ssh.Runner, stackDir, varName, tag string) error {
	if !varNameRe.MatchString(varName) {
		return fmt.Errorf("invalid variable name %q: variable names must match ^[A-Za-z0-9_]+", varName)
	}
	if err := ValidateTag(tag); err != nil {
		return fmt.Errorf("cannot set %s in %s/.env: %w", varName, stackDir, err)
	}

	envPath := ssh.QuotePOSIX(stackDir + "/.env")
	grepRes, err := r.Run(ctx, "grep -q "+ssh.QuotePOSIX("^"+varName+"=")+" "+envPath)
	if err != nil {
		return fmt.Errorf("check for %s in %s/.env: %w", varName, stackDir, err)
	}
	switch grepRes.ExitCode {
	case 0:
		sed := "sed -i " + ssh.QuotePOSIX(fmt.Sprintf("s|^%s=.*|%s=%s|", varName, varName, tag)) + " " + envPath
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
