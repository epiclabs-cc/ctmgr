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
	Use:   "upgrade <stack> <tag | VAR=TAG [VAR=TAG…]>",
	Short: "Upgrade one stack's image tag (pull-as-verify, with a rollback point)",
	Long: `Rewrite the stack's image tag(s) in its .env, snapshot the file to a rollback
sidecar, pull the new images, recreate the containers, and verify the running
set. Two forms:

  ctmgr upgrade <stack> <tag>          rewrite IMG_TAG (v0.1.x behavior)
  ctmgr upgrade <stack> VAR=TAG ...    rewrite one or more variables

A failed pull is undone automatically; on a deploy or verification failure
'ctmgr rollback <stack>' restores the pre-upgrade .env (every variable at
once — the sidecar is a full copy of the file).`,
	Args: cobra.MinimumNArgs(1),
	RunE: func(c *cobra.Command, args []string) error {
		return runUpgrade(c.Context(), cfgFile, args[0], args[1:], hostFlag, os.Stdout)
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

// runUpgrade classifies the tag arguments (bare tag vs VAR=TAG pairs),
// resolves the config (and the --host selection, ADR-0012), connects, and
// runs the upgrade. Thin by design (ADR-0001): all validation and flow
// logic lives in internal/upgrade; this is wiring, printing, and exit
// mapping only.
func runUpgrade(ctx context.Context, flagPath, stack string, tagArgs []string, hostName string, out io.Writer) error {
	bare, vars, err := parseUpgradeTags(tagArgs)
	if err != nil {
		return err
	}
	cfg, client, err := connectFor(ctx, flagPath, hostName)
	if err != nil {
		return err
	}
	defer closeQuietly(client)
	if bare != "" {
		return runUpgradeTargets(ctx, cfg, client, stack, bare, out)
	}
	return runUpgradeTargetsVars(ctx, cfg, client, stack, vars, out)
}

// parseUpgradeTags classifies the upgrade's post-stack arguments into the
// two accepted forms. A bare tag (no '=') is the v0.1.x IMG_TAG compat form;
// arguments containing '=' are VAR=TAG pairs. Mixing the two forms is an
// error, as is the same variable appearing twice (last-wins would be
// surprising for a fleet change). Variable-name and tag charsets are NOT
// checked here: the library preflights every pair BEFORE any remote
// command, so bad names/tags change nothing — that gate stays in one place.
func parseUpgradeTags(args []string) (bare string, vars map[string]string, err error) {
	var pairs []string
	for _, a := range args {
		if strings.Contains(a, "=") {
			pairs = append(pairs, a)
		} else if bare != "" {
			return "", nil, fmt.Errorf("either a single tag, or VAR=TAG pairs — not both (got %q and %q)", bare, a)
		} else {
			bare = a
		}
	}
	if bare != "" && len(pairs) > 0 {
		return "", nil, fmt.Errorf("either a single tag, or VAR=TAG pairs — not both (got %q and %q)", bare, pairs[0])
	}
	if len(pairs) == 0 {
		return bare, nil, nil
	}
	vars = make(map[string]string, len(pairs))
	for _, p := range pairs {
		name, tag, _ := strings.Cut(p, "=")
		if _, dup := vars[name]; dup {
			return "", nil, fmt.Errorf("duplicate variable %q in the upgrade arguments; each variable may appear once", name)
		}
		vars[name] = tag
	}
	return "", vars, nil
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

// runUpgradeTargets upgrades one stack (the bare-tag IMG_TAG compat form)
// and prints the result. It takes the Runner as a parameter so the cmd layer
// is testable end-to-end with a fake runner (same seam as runBackupTargets
// and runStatusTable).
func runUpgradeTargets(ctx context.Context, cfg config.Config, r ssh.Runner, stack, tag string, out io.Writer) error {
	return runUpgradeResult(out, upgrade.Upgrade(ctx, r, cfg, stack, tag))
}

// runUpgradeTargetsVars upgrades one stack's VAR=TAG set and prints the
// result (same seam as runUpgradeTargets).
func runUpgradeTargetsVars(ctx context.Context, cfg config.Config, r ssh.Runner, stack string, vars map[string]string, out io.Writer) error {
	return runUpgradeResult(out, upgrade.UpgradeVars(ctx, r, cfg, stack, vars))
}

// runUpgradeResult prints an upgrade Result and maps a StateError to exit
// code 1 (the shared tail of both upgrade forms).
func runUpgradeResult(out io.Writer, res upgrade.Result) error {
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
