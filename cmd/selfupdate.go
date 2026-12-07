package cmd

import (
	"github.com/spf13/cobra"

	"github.com/epiclabs-cc/ctmgr/internal/selfupdate"
)

// selfupdateCheck holds the value of the --check flag.
var selfupdateCheck bool

var selfupdateCmd = &cobra.Command{
	Use:   "self-update",
	Short: "Check for a newer ctmgr release and optionally install it",
	Long: `Check GitHub (epiclabs-cc/ctmgr) for a newer published release.

By default, a newer release is downloaded, verified against the release's
checksums.txt, and installed in place: the running ctmgr binary is atomically
replaced with the new one. Use --check to only report what is available
without touching anything.

Running inside a container? self-update replaces only the container-local
binary — update the image instead (see docs/deployment.md).`,
	Args: cobra.NoArgs,
	RunE: func(c *cobra.Command, _ []string) error {
		return selfupdate.Run(c.Context(), rootCmd.Version, selfupdate.Options{CheckOnly: selfupdateCheck}, c.OutOrStdout())
	},
}

func init() {
	selfupdateCmd.Flags().BoolVar(&selfupdateCheck, "check", false,
		"dry-run: only report whether a newer release is available")
}
