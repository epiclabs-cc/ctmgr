package cmd

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/epiclabs-cc/ctmgr/internal/config"
	"github.com/epiclabs-cc/ctmgr/internal/ssh"
	"github.com/epiclabs-cc/ctmgr/internal/upgrade"
)

var upgradeCmd = &cobra.Command{
	Use:   "upgrade <stack> <tag>",
	Short: "Upgrade one stack's image tag (pull-as-verify, with a rollback point)",
	Long: `Rewrite IMG_TAG in the stack's .env, snapshot the file to a rollback
sidecar, pull the new images, recreate the containers, and verify the
running set. A failed pull is undone automatically; on a deploy or
verification failure 'ctmgr rollback <stack>' restores the pre-upgrade .env.`,
	Args: cobra.ExactArgs(2),
	RunE: func(c *cobra.Command, args []string) error {
		return runUpgrade(c.Context(), cfgFile, args[0], args[1], hostFlag, os.Stdout)
	},
}

var rollbackCmd = &cobra.Command{
	Use:   "rollback <stack>",
	Short: "Restore the previous upgrade's .env and re-deploy the stack",
	Long: `Restore the stack's .env from the rollback sidecar written by the last
'ctmgr upgrade' and re-deploy it. On success the sidecar is consumed; on any
failure it is kept so the rollback can be re-attempted.`,
	Args: cobra.ExactArgs(1),
	RunE: func(c *cobra.Command, args []string) error {
		return runRollback(c.Context(), cfgFile, args[0], hostFlag, os.Stdout)
	},
}

// runUpgrade resolves the config (and the --host selection, ADR-0012),
// connects, and runs the upgrade. Thin by design (ADR-0001): all validation
// and flow logic lives in internal/upgrade; this is wiring, printing, and
// exit mapping only.
func runUpgrade(ctx context.Context, flagPath, stack, tag, hostName string, out io.Writer) error {
	cfg, client, err := connectFor(ctx, flagPath, hostName)
	if err != nil {
		return err
	}
	defer closeQuietly(client)
	return runUpgradeTargets(ctx, cfg, client, stack, tag, out)
}

// runRollback resolves the config (and the --host selection, ADR-0012),
// connects, and runs the rollback. Thin by design (ADR-0001), like
// runUpgrade.
func runRollback(ctx context.Context, flagPath, stack, hostName string, out io.Writer) error {
	cfg, client, err := connectFor(ctx, flagPath, hostName)
	if err != nil {
		return err
	}
	defer closeQuietly(client)
	return runRollbackTargets(ctx, cfg, client, stack, out)
}

// connectFor is the shared config-load + host-selection + SSH-connect
// preamble of the single-stack commands (status, backup, upgrade, rollback,
// host check). It returns the single-host VIEW (ADR-0012 pass 2) the
// library consumers read.
func connectFor(ctx context.Context, flagPath, hostName string) (config.Config, *ssh.Client, error) {
	path, err := resolveConfigPath(flagPath)
	if err != nil {
		return config.Config{}, nil, err
	}
	cfg, err := config.Load(path)
	if err != nil {
		return config.Config{}, nil, fmt.Errorf("load config: %w", err)
	}
	view, err := selectHostView(cfg, hostName)
	if err != nil {
		return config.Config{}, nil, err
	}
	client, err := ssh.Connect(ctx, view.Host)
	if err != nil {
		return config.Config{}, nil, err
	}
	return view, client, nil
}

// closeQuietly closes an SSH connection, reporting a failure as a warning
// on stderr (same idiom as the other commands).
func closeQuietly(client *ssh.Client) {
	if client == nil {
		return
	}
	if cerr := client.Close(); cerr != nil {
		_, _ = fmt.Fprintf(os.Stderr, "ctmgr: warning: closing SSH connection: %v\n", cerr)
	}
}

// runUpgradeTargets upgrades one stack and prints the result. It takes the
// Runner as a parameter so the cmd layer is testable end-to-end with a fake
// runner (same seam as runBackupTargets and runStatusTable).
func runUpgradeTargets(ctx context.Context, cfg config.Config, r ssh.Runner, stack, tag string, out io.Writer) error {
	res := upgrade.Upgrade(ctx, r, cfg, stack, tag)
	if err := printUpgradeResult(out, res); err != nil {
		return err
	}
	if res.State == upgrade.StateError {
		return ExitError{Code: 1}
	}
	return nil
}

// runRollbackTargets rolls one stack back and prints the result (same seam
// as runUpgradeTargets).
func runRollbackTargets(ctx context.Context, cfg config.Config, r ssh.Runner, stack string, out io.Writer) error {
	res := upgrade.Rollback(ctx, r, cfg, stack)
	if err := printRollbackResult(out, res); err != nil {
		return err
	}
	if res.State == upgrade.StateError {
		return ExitError{Code: 1}
	}
	return nil
}

// printUpgradeResult renders an upgrade result in the backup command's
// idiom: `✓ <stack> <from> → <to>` plus the affected/untouched summary
// lines when present; `✗ <stack> <detail>` (the full multiline Detail,
// recovery guidance included) otherwise.
func printUpgradeResult(out io.Writer, res upgrade.Result) error {
	return printUpgradeLines(out, res, nil)
}

// printRollbackResult is printUpgradeResult with the sidecar-consumed line
// a successful rollback adds.
func printRollbackResult(out io.Writer, res upgrade.Result) error {
	return printUpgradeLines(out, res, []string{"rollback sidecar consumed"})
}

// printUpgradeLines is the shared renderer for the upgrade and rollback
// commands.
func printUpgradeLines(out io.Writer, res upgrade.Result, okTail []string) error {
	if res.State == upgrade.StateOK {
		if _, err := fmt.Fprintf(out, "✓ %s %s → %s\n", res.Stack, res.From, res.To); err != nil {
			return err
		}
		// Affected/untouched are nil when either side of the comparison
		// could not be resolved; then nothing is printed (the library's
		// downgrade note stays in Detail).
		if res.Affected != nil {
			if _, err := fmt.Fprintf(out, "affected images: %s\n", strings.Join(res.Affected, ", ")); err != nil {
				return err
			}
		}
		if res.Untouched != nil {
			if _, err := fmt.Fprintf(out, "untouched images: %s\n", strings.Join(res.Untouched, ", ")); err != nil {
				return err
			}
		}
		for _, line := range okTail {
			if _, err := fmt.Fprintln(out, line); err != nil {
				return err
			}
		}
		return nil
	}
	_, err := fmt.Fprintf(out, "✗ %s %s\n", res.Stack, res.Detail)
	return err
}
