// Package cmd implements the ctmgr CLI commands. This layer stays thin:
// flag parsing and printing only; all logic lives in internal/ (ADR-0001).
package cmd

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/signal"
	"slices"
	"strings"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/epiclabs-cc/ctmgr/internal/config"
)

// cfgFile holds the value of the persistent --config flag.
var cfgFile string

// hostFlag holds the value of the persistent --host flag (ADR-0012 pass 2):
// the host to operate on, required when the config defines multiple hosts.
// Empty means implicit selection — fine on legacy and single-host configs.
var hostFlag string

var rootCmd = &cobra.Command{
	Use:           "ctmgr",
	Short:         "ctmgr manages container stacks on a remote Docker host over SSH",
	SilenceUsage:  true,
	SilenceErrors: true, // main prints the error, prefixed and once
}

// versionCmd implements `ctmgr version`. The root's --version flag (wired up
// by cobra once rootCmd.Version is set) covers `ctmgr --version`.
var versionCmd = &cobra.Command{
	Use:   "version",
	Short: "Print the ctmgr version",
	RunE: func(c *cobra.Command, _ []string) error {
		_, err := fmt.Fprintf(c.OutOrStdout(), "ctmgr version %s\n", rootCmd.Version)
		return err
	},
}

// Execute sets the version (cobra then provides --version on the root and
// includes it in help output) and runs the root command under a context that
// is canceled on SIGINT/SIGTERM, so in-flight SSH work unwinds cleanly.
// It returns the cobra error, if any, for main to print and turn into an
// exit code.
func Execute(version string) error {
	rootCmd.Version = version
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return rootCmd.ExecuteContext(ctx)
}

func init() {
	rootCmd.PersistentFlags().StringVar(&cfgFile, "config", "",
		"config file path (default: $CTMGR_CONFIG or ~/.config/ctmgr/config.yaml)")
	rootCmd.PersistentFlags().StringVar(&hostFlag, "host", "",
		"container host to operate on (required when the config defines multiple hosts)")
	rootCmd.AddCommand(hostCmd, statusCmd, initCmd, sshkeygenCmd, backupCmd, upgradeCmd, rollbackCmd, listCmd, selfupdateCmd, versionCmd)
	listCmd.AddCommand(listBackupsCmd)
	hostCmd.AddCommand(hostCheckCmd)
	statusCmd.Flags().StringVar(&statusStack, "stack", "",
		"limit the report to a single stack (by directory name)")
	backupCmd.Flags().BoolVar(&backupAll, "all", false,
		"back up every stack discovered under stacks_dir")
	backupCmd.Flags().StringVar(&backupMode, "mode", "",
		`backup mode to force: "live" or "stop-start" (overrides backup.mode and every stacks.<name>.backup.mode in the config for this run)`)
}

// selectHostView resolves the --host flag against a loaded config (ADR-0012
// pass 2): it projects cfg to the single-host view every downstream consumer
// (ssh.Connect, core.*, backup.*, upgrade.*) reads. Errors come from
// config.HostView; the one mapping this layer adds is the ambiguous-host
// case, which is restated in the --host a|b form with the configured names.
// The error still wraps config.ErrAmbiguousHost, so callers can detect it
// with errors.Is.
func selectHostView(cfg config.Config, hostName string) (config.Config, error) {
	view, err := cfg.HostView(hostName)
	if err != nil {
		if errors.Is(err, config.ErrAmbiguousHost) {
			return config.Config{}, fmt.Errorf("%w; specify one with --host, e.g. --host %s",
				config.ErrAmbiguousHost, strings.Join(slices.Sorted(maps.Keys(cfg.Hosts)), "|"))
		}
		return config.Config{}, err
	}
	return view, nil
}
