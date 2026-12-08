package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/spf13/cobra"

	"github.com/epiclabs-cc/ctmgr/internal/backup"
	"github.com/epiclabs-cc/ctmgr/internal/config"
	"github.com/epiclabs-cc/ctmgr/internal/core"
	"github.com/epiclabs-cc/ctmgr/internal/ssh"
)

var (
	backupAll  bool
	backupMode string
)

var backupCmd = &cobra.Command{
	Use:   "backup (<stack> | --all)",
	Short: "Back up one stack or every discovered stack",
	Long: `Back up one stack (tar + pull + verify) or every stack discovered
under stacks_dir. The mode comes from the config (default: live); --mode
forces a mode for this run only.`,
	Args: cobra.MaximumNArgs(1),
	RunE: func(c *cobra.Command, args []string) error {
		return runBackup(c.Context(), cfgFile, args, backupAll, backupMode, hostFlag, os.Stdout)
	},
}

// validateBackupTarget is the pure either/or rule: exactly one of the
// positional <stack> and --all must be given. Nothing to back up is not a
// shrug either — the error says what to do instead.
func validateBackupTarget(stackArg string, all bool) (stack string, useAll bool, err error) {
	switch {
	case all && stackArg != "":
		return "", false, fmt.Errorf("use either `ctmgr backup <stack>` or `ctmgr backup --all`, not both")
	case all:
		return "", true, nil
	case stackArg != "":
		return stackArg, false, nil
	default:
		return "", false, fmt.Errorf("nothing to back up: pass a stack name (`ctmgr backup <stack>`) or `--all` to back up every discovered stack")
	}
}

// validateBackupMode checks the --mode flag's value up front, before any
// connection: an empty flag means "use the config's mode"; anything but
// live/stop-start is an actionable error.
func validateBackupMode(mode string) error {
	if mode != "" && mode != config.ModeLive && mode != config.ModeStopStart {
		return fmt.Errorf("--mode %q is invalid; use %q or %q", mode, config.ModeLive, config.ModeStopStart)
	}
	return nil
}

// runBackup resolves the config (and the --host selection, ADR-0012),
// connects, and dispatches to the target loop. Thin by design (ADR-0001):
// all backup logic lives in internal/backup; this is wiring, printing, and
// exit mapping only.
func runBackup(ctx context.Context, flagPath string, args []string, all bool, mode, hostName string, out io.Writer) error {
	stack, useAll, err := validateBackupTarget(argsOrEmpty(args), all)
	if err != nil {
		return err
	}
	if err := validateBackupMode(mode); err != nil {
		return err
	}
	path, err := resolveConfigPath(flagPath)
	if err != nil {
		return err
	}
	cfg, err := config.Load(path)
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	view, err := selectHostView(cfg, hostName)
	if err != nil {
		return err
	}

	client, err := ssh.Connect(ctx, view.Host)
	if err != nil {
		return err
	}
	// Close on every path out of here — return, panic, or the ctx signal
	// unwinding the handler. A close failure is a warning, not a result.
	defer func() {
		if cerr := client.Close(); cerr != nil {
			_, _ = fmt.Fprintf(os.Stderr, "ctmgr: warning: closing SSH connection: %v\n", cerr)
		}
	}()

	return runBackupTargets(ctx, view, client, stack, useAll, mode, out)
}

// runBackupTargets backs up the target stack(s) sequentially and prints one
// line per result plus a summary. It takes the Runner as a parameter so the
// cmd layer is testable end-to-end with a fake runner (same seam as
// runStatusTable and runChecks).
func runBackupTargets(ctx context.Context, cfg config.Config, r ssh.Runner, stack string, useAll bool, mode string, out io.Writer) error {
	// A --mode flag wins over the config — including clearing per-stack
	// stacks.<name>.backup.mode overrides (config owns the rule).
	if mode != "" {
		cfg.OverrideBackupMode(mode)
	}

	var targets []string
	if useAll {
		stacks, err := core.DiscoverStacks(ctx, r, cfg.StacksDir)
		if err != nil {
			if errors.Is(err, core.ErrStacksDirMissing) {
				_, _ = fmt.Fprintf(out, "ctmgr: stacks dir %q not found on the remote host — run 'ctmgr host check' to diagnose\n", cfg.StacksDir)
				return ExitError{Code: 1}
			}
			return err
		}
		if len(stacks) == 0 {
			_, _ = fmt.Fprintf(out, "ctmgr: no stacks found in %q on the remote host — nothing to back up\n", cfg.StacksDir)
			return nil
		}
		targets = stacks
	} else {
		targets = []string{stack}
	}

	ok, failed := 0, 0
	for _, t := range targets {
		res, err := backup.Run(ctx, r, cfg, t)
		switch {
		case err == nil && res.State == backup.StateOK:
			ok++
			_, _ = fmt.Fprintf(out, "✓ %s %s\n", res.Stack, res.LocalPath)
		default:
			failed++
			detail := res.Detail
			if err != nil {
				detail = err.Error()
			}
			_, _ = fmt.Fprintf(out, "✗ %s %s\n", res.Stack, detail)
		}
	}
	_, _ = fmt.Fprintf(out, "%d ok, %d failed\n", ok, failed)
	if failed > 0 {
		return ExitError{Code: 1}
	}
	return nil
}

// argsOrEmpty normalizes cobra's positional args to the one-or-none shape
// validateBackupTarget expects.
func argsOrEmpty(args []string) string {
	if len(args) == 0 {
		return ""
	}
	return args[0]
}
