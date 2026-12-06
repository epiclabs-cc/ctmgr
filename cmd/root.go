// Package cmd implements the ctmgr CLI commands. This layer stays thin:
// flag parsing and printing only; all logic lives in internal/ (ADR-0001).
package cmd

import (
	"context"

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

// Execute runs the root command; it returns the cobra error, if any, for
// main to print and turn into an exit code.
func Execute() error {
	return rootCmd.ExecuteContext(context.Background())
}

func init() {
	rootCmd.PersistentFlags().StringVar(&cfgFile, "config", "",
		"config file path (default: $CTMGR_CONFIG or ~/.config/ctmgr/config.yaml)")
	rootCmd.AddCommand(hostCmd)
	hostCmd.AddCommand(hostCheckCmd)
}
