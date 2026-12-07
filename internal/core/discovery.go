package core

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/epiclabs-cc/ctmgr/internal/ssh"
)

// ErrStacksDirMissing reports that the configured stacks_dir does not exist
// on the remote host. Callers (cmd) map it to an actionable hint pointing at
// `ctmgr host check` rather than a bare error.
var ErrStacksDirMissing = errors.New("stacks dir not found on the remote host")

// stackCandidate is one discovered stack: its directory name (relative to
// stacks_dir) and the compose file found inside it.
type stackCandidate struct {
	// Name is the directory name as `ls` reported it. Remote-derived: it is
	// only ever displayed or compared, and every remote command that needs it
	// embeds the built path through ssh.QuotePOSIX so the name can never
	// smuggle shell syntax into the command (CWE-78).
	Name string
	// Dir is stacksDir + "/" + Name; ComposeFile is the bare file name
	// ("compose.yml" or "docker-compose.yml", never remote-derived: the probe
	// echoes one of exactly two literals).
	Dir         string
	ComposeFile string
}

// DiscoverStacks lists the stack directories under stacksDir and, for each,
// picks its compose file (compose.yml preferred over docker-compose.yml,
// ADR-0003). It returns the stack names in `ls` order; a candidate without a
// compose file (a plain directory) is skipped. No stacks is a valid outcome:
// an empty dir yields (nil, nil), not an error.
//
// Remote-derived stack names are treated as untrusted input: they are parsed,
// compared, and displayed, and any remote command built from them quotes the
// whole path with ssh.QuotePOSIX (defense in depth on top of the config-side
// stacks_dir allowlist).
func DiscoverStacks(ctx context.Context, r ssh.Runner, stacksDir string) ([]string, error) {
	cands, err := discoverStacks(ctx, r, stacksDir)
	if err != nil {
		return nil, err
	}
	if len(cands) == 0 {
		return nil, nil // a valid "no stacks" state, not an error
	}
	names := make([]string, 0, len(cands))
	for _, c := range cands {
		names = append(names, c.Name)
	}
	return names, nil
}

// discoverStacks is DiscoverStacks with the compose file kept: StackStatuses
// needs it and would otherwise re-probe every directory.
func discoverStacks(ctx context.Context, r ssh.Runner, stacksDir string) ([]stackCandidate, error) {
	res, err := r.Run(ctx, "ls -1 "+ssh.QuotePOSIX(stacksDir))
	if err != nil {
		return nil, fmt.Errorf("list %s: %w", stacksDir, err)
	}
	if res.Truncated {
		return nil, truncatedErr("ls " + stacksDir)
	}
	if res.ExitCode != 0 {
		// A missing stacks dir is a distinct, actionable condition; other
		// failures (permissions, ...) surface with the remote's own stderr.
		if strings.Contains(res.Stderr, "No such file") {
			return nil, fmt.Errorf("%s: %w", stacksDir, ErrStacksDirMissing)
		}
		return nil, fmt.Errorf("ls %s failed with exit code %d (stderr: %s)",
			stacksDir, res.ExitCode, strings.TrimSpace(res.Stderr))
	}

	// Parse the listing as untrusted input: one candidate per non-empty line.
	// `.`/`..`/odd names are kept as candidates — they are only probed via a
	// quoted path, never echoed raw into a command.
	var lines []string
	for _, l := range strings.Split(res.Stdout, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			lines = append(lines, l)
		}
	}

	cands := make([]stackCandidate, 0, len(lines))
	for _, name := range lines {
		cf, err := probeComposeFile(ctx, r, stacksDir+"/"+name)
		if err != nil {
			return nil, err
		}
		if cf == "" {
			continue // no compose file: a plain directory, not a stack
		}
		cands = append(cands, stackCandidate{
			Name:        name,
			Dir:         stacksDir + "/" + name,
			ComposeFile: cf,
		})
	}
	return cands, nil
}

// ComposeFile asks the remote host which compose file the stack directory
// holds, preferring compose.yml over docker-compose.yml (ADR-0003). It
// returns the bare file name ("compose.yml", "docker-compose.yml"), or ""
// when the directory holds neither (a plain directory, not a stack). It is
// the exact probe discovery uses, exported for callers that address one
// known stack directory directly (e.g. backup's stop-start mode) so the
// picking rule lives in exactly one place.
func ComposeFile(ctx context.Context, r ssh.Runner, stackDir string) (string, error) {
	return probeComposeFile(ctx, r, stackDir)
}

// probeComposeFile asks the remote host which compose file a directory holds,
// preferring compose.yml (ADR-0003). Both paths are built from stackDir and
// each is single-quoted, so any remote-derived characters arrive at the
// shell inert. No match, or a non-zero exit, returns "" (a plain directory):
// the exit code only means "[ -f ...] saw nothing" — the shell has no reason
// to fail here, so anything else is treated the same.
func probeComposeFile(ctx context.Context, r ssh.Runner, stackDir string) (string, error) {
	cmd := fmt.Sprintf(
		"if [ -f %s ]; then echo compose.yml; elif [ -f %s ]; then echo docker-compose.yml; fi",
		ssh.QuotePOSIX(stackDir+"/compose.yml"),
		ssh.QuotePOSIX(stackDir+"/docker-compose.yml"),
	)
	res, err := r.Run(ctx, cmd)
	if err != nil {
		return "", fmt.Errorf("probe compose file in %s: %w", stackDir, err)
	}
	if res.Truncated {
		return "", truncatedErr("compose-file probe in " + stackDir)
	}
	switch strings.TrimSpace(res.Stdout) {
	case "compose.yml", "docker-compose.yml":
		return strings.TrimSpace(res.Stdout), nil
	default:
		// Empty output or unexpected text: no usable compose file. The switch
		// compares against two literals we echoed ourselves, so a hostile
		// stdout can never become a stack's ComposeFile.
		return "", nil
	}
}

// truncatedErr is the error for a probe whose remote output hit the capture
// cap: by policy (never partial data) the caller must treat it as an error
// row telling the user to retry, never as usable data.
func truncatedErr(what string) error {
	return fmt.Errorf("%s: remote output truncated; retry", what)
}
