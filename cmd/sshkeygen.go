package cmd

import (
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/spf13/cobra"

	"github.com/epiclabs-cc/ctmgr/internal/onboard"
)

// sshKeyFlag holds the --key flag of ctmgr ssh-keygen; it overrides the key
// path from the config.
var sshKeyFlag string

var sshkeygenCmd = &cobra.Command{
	Use:   "ssh-keygen",
	Short: "Generate a dedicated ed25519 keypair for ctmgr and print the ssh-copy-id command",
	Long: `Generate a dedicated ed25519 keypair by shelling out to the local ssh-keygen
(no passphrase — ctmgr v1 cannot prompt for one), then print the ready-to-run
ssh-copy-id command and the keyscan reminder.

Defaults come from the config file when it exists (key path, user, address);
with no (or an empty) config file, flags and built-in defaults apply, and the
printed commands carry <user>/<host> placeholders where ctmgr cannot know
them. --key overrides the key path. An existing key is never overwritten.`,
	RunE: func(c *cobra.Command, _ []string) error {
		return runSSHKeygen(cfgFile, sshKeyFlag, c.OutOrStdout())
	},
}

// runSSHKeygen sources the defaults (config when present, flag/default key
// path otherwise) and generates the keypair via internal/onboard. Thin by
// design (ADR-0001): all logic lives in internal/onboard.
func runSSHKeygen(flagPath, flagKey string, stdout io.Writer) error {
	path, err := resolveConfigPath(flagPath)
	if err != nil {
		return err
	}

	key, user, address := flagKey, "", ""
	if cfg, derr := onboard.LoadConfigDefaults(path); derr == nil {
		if key == "" {
			key = cfg.Host.Key
		}
		user, address = cfg.Host.User, cfg.Host.Address
	} else if !errors.Is(derr, os.ErrNotExist) {
		// A config that exists but is broken is a real error: surface it
		// instead of silently ignoring the user's settings.
		return derr
	}
	if key == "" {
		key = "~/.ssh/ctmgr_ed25519"
	}

	msg, err := onboard.GenerateKey(key, user, address, nil)
	if err != nil {
		return err
	}
	_, err = fmt.Fprint(stdout, msg)
	return err
}
