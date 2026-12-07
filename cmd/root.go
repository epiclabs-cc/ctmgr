// Package cmd implements the ctmgr CLI commands. This layer stays thin:
// flag parsing and printing only; all logic lives in internal/ (ADR-0001).
package cmd

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/spf13/cobra"
)

// cfgFile holds the value of the persistent --config flag.
var cfgFile string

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
