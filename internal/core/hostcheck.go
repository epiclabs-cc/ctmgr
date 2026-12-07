// Package core holds stack discovery and status logic shared by the ctmgr
// commands. In M1 it only implements the host check probe (ADR-0002).
package core

import (
	"context"
	"fmt"
	"strings"

	"github.com/epiclabs-cc/ctmgr/internal/config"
	"github.com/epiclabs-cc/ctmgr/internal/ssh"
)

// CheckResult is the outcome of one host check.
type CheckResult struct {
	// Name is the short check label printed by the CLI.
	Name string
	// OK is true when the check passed. Warn failures are non-fatal.
	OK bool
	// Warn marks a failure that must not affect the exit code.
	Warn bool
	// Detail explains a failure; empty when OK.
	Detail string
}

// HostCheck probes connectivity and engine-CLI presence on the configured
// host, in order:
//
//  1. whoami              — connected as the configured user?
//  2. command -v docker   — docker CLI installed?
//  3. docker compose version — compose plugin installed?
//  4. [ -d <stacks_dir> ] — stacks dir present (warning only)?
//  5. command -v tar      — tar available for backups (warning only)?
//
// host check results are advisory: every probe's output and exit code comes from
// the remote host, so a compromised remote can make every check report OK. The
// security boundary is the SSH channel itself, not these probes.
//
// It never returns an error: every outcome is expressed as a CheckResult so
// callers can print all findings before exiting.
func HostCheck(ctx context.Context, r ssh.Runner, cfg config.Config) []CheckResult {
	checks := make([]CheckResult, 0, 5)

	// 1. whoami — we must be connected as the configured user. The exit code
	// is checked BEFORE the stdout comparison: a missing command or missing
	// shell reports a non-zero exit (possibly with an explanatory stderr and
	// nothing useful on stdout), and comparing stdout alone would report a
	// bogus `connected as ""` instead of the real failure.
	res, err := r.Run(ctx, "whoami")
	switch {
	case err != nil:
		checks = append(checks, fail("whoami", fmt.Sprintf("whoami failed: %v", err)))
	case res.ExitCode != 0:
		checks = append(checks, fail("whoami",
			withStderr(fmt.Sprintf("remote command %q failed with exit code %d", "whoami", res.ExitCode), res)))
	case strings.TrimSpace(res.Stdout) == cfg.Host.User:
		checks = append(checks, pass("whoami"))
	default:
		checks = append(checks, fail("whoami",
			fmt.Sprintf("connected as %q, config expects %q", strings.TrimSpace(res.Stdout), cfg.Host.User)))
	}

	// 2. docker CLI.
	res, err = r.Run(ctx, "command -v docker")
	if err != nil {
		checks = append(checks, fail("docker CLI", fmt.Sprintf("docker CLI probe failed: %v", err)))
	} else if res.ExitCode != 0 {
		checks = append(checks, fail("docker CLI",
			withStderr("docker CLI not found on the remote host; install Docker", res)))
	} else {
		checks = append(checks, pass("docker CLI"))
	}

	// 3. docker compose plugin. Matched loosely via the exit code only —
	// never on exact version text, which varies between releases.
	res, err = r.Run(ctx, "docker compose version")
	if err != nil {
		checks = append(checks, fail("docker compose", fmt.Sprintf("docker compose probe failed: %v", err)))
	} else if res.ExitCode != 0 {
		checks = append(checks, fail("docker compose",
			withStderr("docker compose plugin not found; install the compose plugin", res)))
	} else {
		checks = append(checks, pass("docker compose"))
	}

	// 4. stacks dir — a warning, not a failure: M2 stack discovery needs it,
	// but nothing in M1 does. The dir is single-quoted so it can never
	// smuggle shell syntax into the remote command (CWE-78); config
	// validation allowlists its characters as a second layer.
	res, err = r.Run(ctx, fmt.Sprintf("[ -d %s ]", ssh.QuotePOSIX(cfg.StacksDir)))
	switch {
	case err != nil:
		checks = append(checks, fail("stacks dir", fmt.Sprintf("stacks dir probe failed: %v", err)))
	case res.ExitCode != 0:
		checks = append(checks, CheckResult{
			Name:   "stacks dir",
			Warn:   true,
			Detail: fmt.Sprintf("stacks dir %s not found (stack discovery needs it)", cfg.StacksDir),
		})
	default:
		checks = append(checks, pass("stacks dir"))
	}

	// 5. tar — a warning, not a failure: M2's check-cmd passes without it,
	// but backup (M3) needs tar on the container host. Warning-only keeps
	// the host usable for stacks whose backup mode is never exercised.
	res, err = r.Run(ctx, "command -v tar")
	switch {
	case err != nil:
		checks = append(checks, fail("tar", fmt.Sprintf("tar probe failed: %v", err)))
	case res.ExitCode != 0:
		checks = append(checks, CheckResult{
			Name:   "tar",
			Warn:   true,
			Detail: "tar not found on the remote host; backups need it",
		})
	default:
		checks = append(checks, pass("tar"))
	}

	return checks
}

// ExitCode maps check results to a process exit code: 0 if no non-warn
// failures, else 1.
func ExitCode(checks []CheckResult) int {
	for _, c := range checks {
		if !c.OK && !c.Warn {
			return 1
		}
	}
	return 0
}

func pass(name string) CheckResult {
	return CheckResult{Name: name, OK: true}
}

func fail(name, detail string) CheckResult {
	return CheckResult{Name: name, Detail: detail}
}

// withStderr appends the remote stderr (if any) to a failure detail so
// misconfiguration surfaces with the remote's own words (ADR-0002).
func withStderr(detail string, res ssh.Result) string {
	if s := strings.TrimSpace(res.Stderr); s != "" {
		return fmt.Sprintf("%s (stderr: %s)", detail, s)
	}
	return detail
}
