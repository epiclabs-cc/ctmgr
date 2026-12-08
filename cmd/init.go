package cmd

import (
	"bufio"
	"fmt"
	"io"
	"os"

	"github.com/spf13/cobra"

	"github.com/epiclabs-cc/ctmgr/internal/config"
	"github.com/epiclabs-cc/ctmgr/internal/onboard"
)

// init flags: --config (persistent, selects WHERE init writes) plus one flag
// per config field — including init's own --host-name, the hosts: map key the
// scaffolded config carries (ADR-0012; distinct from the global --host
// selector, which names an existing entry at run time). All given →
// non-interactive.
var (
	initHostName   string
	initAddress    string
	initUser       string
	initKey        string
	initKnownHosts string
	initStacksDir  string
)

var initCmd = &cobra.Command{
	Use:   "init",
	Short: "Scaffold the ctmgr config file (never overwrites an existing one)",
	Long: `Scaffold the ctmgr config file.

The file is written to --config, $CTMGR_CONFIG, or ~/.config/ctmgr/config.yaml
in the multi-host format (ADR-0012): a hosts: map with exactly one entry,
named by --host-name (default "default"). An existing file is never
overwritten.

Interactive by default: every empty field is prompted for on stderr (an empty
answer selects the shown default). Pass all flags (--host-name --address
--user --key --known-hosts --stacks-dir) for non-interactive use. The
scaffolded config is validated with the same rules ctmgr applies at load
time, except that key and known_hosts files are allowed to not exist yet.`,
	RunE: func(c *cobra.Command, _ []string) error {
		return runInit(cfgFile, initHostName, initAddress, initUser, initKey, initKnownHosts, initStacksDir,
			os.Stdin, c.OutOrStdout(), os.Stderr)
	},
}

// runInit resolves the config path, scaffolds the file via internal/onboard,
// and prints next steps. Thin by design (ADR-0001): all logic lives in
// internal/onboard; this is flag assembly, prompting, and printing only.
func runInit(flagPath, hostName, address, user, key, knownHosts, stacksDir string,
	stdin io.Reader, stdout, stderr io.Writer,
) error {
	path, err := resolveConfigPath(flagPath)
	if err != nil {
		return err
	}
	cfg := config.Config{
		Host:      config.HostConfig{Address: address, User: user, Key: key, KnownHosts: knownHosts},
		StacksDir: stacksDir,
	}
	var prompt func(label, def string) (string, error)
	if !initFlagsGiven(cfg) {
		prompt = stdinPrompt(stdin, stderr)
	}

	written, err := onboard.InitConfig(path, hostName, cfg, prompt)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(stdout, "wrote %s\n", written); err != nil {
		return err
	}

	// Next steps are sourced from the freshly written config so ~ paths are
	// expanded; this cannot fail — the file was just written and validated.
	final, err := onboard.LoadConfigDefaults(written)
	if err != nil {
		return fmt.Errorf("read back %s: %w", written, err)
	}
	// The scaffolded config is hosts-form (ADR-0012): init writes exactly ONE
	// host, so the next-steps block reads the entry from final.Hosts — the
	// legacy final.Host block is empty there.
	host := final.Host
	if len(final.Hosts) == 1 {
		for _, hc := range final.Hosts {
			host = hc
		}
	}

	if _, serr := os.Stat(host.Key); serr != nil {
		if _, err := fmt.Fprintf(stdout,
			"\nnext steps:\n  - the private key %s does not exist yet — run 'ctmgr ssh-keygen' to generate a dedicated ed25519 keypair (no passphrase) and get the ready-to-run ssh-copy-id command\n",
			host.Key); err != nil {
			return err
		}
	}
	_, err = fmt.Fprintf(stdout,
		"  - ctmgr verifies host keys strictly — record the host key in your known_hosts before the first ctmgr run (ctmgr refuses unknown hosts by design; verify the host key out-of-band first):\n      %s\n",
		config.KeyscanHint(host.Address, host.KnownHosts))
	if err != nil {
		return err
	}
	_, err = fmt.Fprint(stdout,
		"  - run 'ctmgr host check'\n"+
			"  - the full walkthrough, including every config field, is in docs/deployment.md\n")
	return err
}

// initFlagsGiven reports whether every config field came from a flag; with
// all flags given, init runs non-interactive (no prompts).
func initFlagsGiven(cfg config.Config) bool {
	return cfg.Host.Address != "" && cfg.Host.User != "" && cfg.Host.Key != "" &&
		cfg.Host.KnownHosts != "" && cfg.StacksDir != ""
}

// stdinPrompt is the interactive prompt: the label (and, when set, the
// default in brackets) goes to stderr, the answer is read from stdin. An
// empty answer or EOF yields "", which internal/onboard resolves to the
// field's default.
func stdinPrompt(stdin io.Reader, stderr io.Writer) func(label, def string) (string, error) {
	sc := bufio.NewScanner(stdin)
	return func(label, def string) (string, error) {
		if def != "" {
			_, err := fmt.Fprintf(stderr, "%s [%s]: ", label, def)
			if err != nil {
				return "", err
			}
		} else if _, err := fmt.Fprintf(stderr, "%s: ", label); err != nil {
			return "", err
		}
		if !sc.Scan() {
			if err := sc.Err(); err != nil {
				return "", fmt.Errorf("read answer: %w", err)
			}
			return "", nil // EOF: empty answer selects the default
		}
		return sc.Text(), nil
	}
}
