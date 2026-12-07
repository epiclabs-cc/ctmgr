package core

import (
	"context"
	"fmt"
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
