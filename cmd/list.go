package cmd

import (
	"fmt"
	"io"
	"os"

	"github.com/spf13/cobra"

	"github.com/epiclabs-cc/ctmgr/internal/backup"
	"github.com/epiclabs-cc/ctmgr/internal/config"
)

// listCmd is the `ctmgr list` command group: local-artifact listings that
// never touch the container host. It has no Run of its own — running it
// prints help (cobra's default for a parent without Run).
var listCmd = &cobra.Command{
	Use:   "list",
	Short: "List local artifacts (backups) on the control host",
	Long: `List local artifacts on the control host. These listings are purely
local: they read the control host's filesystem and never SSH to the
container host, so they work when the host is unreachable.`,
}

var listBackupsCmd = &cobra.Command{
	Use:   "backups [stack]",
	Short: "List pulled backups on the control host (local-only, no SSH)",
	Long: `List the pulled backups under backup.dir, one group per container
host and stack, plus sizes and times. Purely local: it reads the control
host's filesystem and never contacts the container host, so it works when
the host is down.

With an optional stack argument the listing is limited to that one stack.
With --host the listing is limited to one container host's directory. The
host filter matches the REMOTE-HOSTNAME directory the backups were pulled
into — the container host's own hostname as reported at pull time, NOT the
config's hosts: entry name (ADR-0012: that mapping runs over ssh, and a
listing never does). An empty listing is not an error — it tells you there
is nothing yet.`,
	Args: cobra.MaximumNArgs(1),
	RunE: func(c *cobra.Command, args []string) error {
		return runListBackups(cfgFile, listHostFilter, argsOrEmpty(args), os.Stdout)
	},
}

// listHostFilter holds `ctmgr list backups --host`. It is a LOCAL flag that
// deliberately shadows the root's persistent --host selector (pflag
// AddFlagSet ignores duplicate registration): the global --host selects a
// hosts: ENTRY for host-touching commands, but a listing is purely local —
// here --host filters by the remote-hostname DIRECTORY under backup.dir,
// not the config's entry name (ADR-0012).
var listHostFilter string

// runListBackups resolves the config, lists the local backups, and renders
// the groups. Thin by design (ADR-0001): the listing logic lives in
// internal/backup; this is wiring, printing, and exit mapping only.
// config.Load only checks local file existence — an unreachable container
// host never blocks a listing.
func runListBackups(flagPath, host, stack string, out io.Writer) error {
	path, err := resolveConfigPath(flagPath)
	if err != nil {
		return err
	}
	cfg, err := config.Load(path)
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}

	groups, err := backup.LocalBackups(cfg, host, stack)
	if err != nil {
		return err
	}
	return renderListBackups(cfg, host, stack, groups, out)
}

// renderListBackups prints the listing result: the zero-groups informative
// messages (exit 0 — an empty listing is not an error) or the groups
// themselves. It takes the already-listed groups as a parameter so tests can
// drive every rendering path without the filesystem; real listing failures
// never reach it (runListBackups returns them first, which main maps to the
// loud `ctmgr: ...` + exit 1). A --host filter dominates the zero-groups
// message: the user asked for one host's directory, so the miss names it
// (the stack filter alone names the stack).
func renderListBackups(cfg config.Config, host, stack string, groups []backup.StackBackups, out io.Writer) error {
	if len(groups) == 0 {
		var err error
		switch {
		case host != "":
			_, err = fmt.Fprintf(out, "no backups for host '%s' (backup.dir: %s)\n", host, cfg.Backup.Dir)
		case stack != "":
			_, err = fmt.Fprintf(out, "no backups for stack '%s'\n", stack)
		default:
			_, err = fmt.Fprintf(out, "no backups yet (backup.dir: %s)\n", cfg.Backup.Dir)
		}
		return err
	}
	return printBackupGroups(out, groups)
}

// printBackupGroups renders one header line per (host, stack) group followed
// by its entries (name, human-readable size, local mod time), name- and
// size-aligned within each group. Groups are host-major
// (<backup.dir>/<hostname>/<stack>/, ADR-0004), so the header names both:
//
//	he-ct01/web: 3 backups, 45.2 MB
//	  host1_web_20261207-0905_UTC.tar.gz   12.1 MB   2026-12-07 09:05
func printBackupGroups(out io.Writer, groups []backup.StackBackups) error {
	for _, g := range groups {
		if _, err := fmt.Fprintf(out, "%s/%s: %d backups, %s\n", g.Host, g.Stack, len(g.Entries), humanSize(g.TotalSize)); err != nil {
			return err
		}
		// Align the size (and time) columns on the widest name/size cell.
		nameW, sizeW := 0, 0
		sizeStrs := make([]string, len(g.Entries))
		for i, e := range g.Entries {
			sizeStrs[i] = humanSize(e.Size)
			if len(e.Name) > nameW {
				nameW = len(e.Name)
			}
			if len(sizeStrs[i]) > sizeW {
				sizeW = len(sizeStrs[i])
			}
		}
		for i, e := range g.Entries {
			if _, err := fmt.Fprintf(out, "  %-*s   %*s   %s\n",
				nameW, e.Name, sizeW, sizeStrs[i], e.ModTime.Format("2006-01-02 15:04")); err != nil {
				return err
			}
		}
	}
	return nil
}

// humanSize renders a byte count for humans: B for bytes, one decimal for
// KB/MB/GB (1024-based). It is intentionally small — no new dependency for
// one formatting rule (ADR-0001's allowlist holds).
func humanSize(n int64) string {
	const unit = 1024
	switch {
	case n < unit:
		return fmt.Sprintf("%d B", n)
	case n < unit*unit:
		return fmt.Sprintf("%.1f KB", float64(n)/(unit))
	case n < unit*unit*unit:
		return fmt.Sprintf("%.1f MB", float64(n)/(unit*unit))
	default:
		return fmt.Sprintf("%.1f GB", float64(n)/(unit*unit*unit))
	}
}
