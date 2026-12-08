package cmd

import (
	"context"
	"fmt"
	"io"
	"os"

	"github.com/spf13/cobra"

	"github.com/epiclabs-cc/ctmgr/internal/config"
	"github.com/epiclabs-cc/ctmgr/internal/core"
	"github.com/epiclabs-cc/ctmgr/internal/ssh"
)

// envConfigPath is the environment variable that can point at the config
// file when --config is not given (ADR-0006 documents env overrides).
const envConfigPath = "CTMGR_CONFIG"

var hostCmd = &cobra.Command{
	Use:   "host",
	Short: "Probe the configured container host",
}

var hostCheckCmd = &cobra.Command{
	Use:   "check",
	Short: "Check SSH connectivity, user, and docker/compose availability",
	RunE: func(c *cobra.Command, _ []string) error {
		return runHostCheck(c.Context(), cfgFile, hostFlag)
	},
}

// runHostCheck resolves the config (and the --host selection, ADR-0012),
// connects, runs the checks, prints one line per check, and returns the
// mapped exit code as an ExitError (main turns it into os.Exit — the cmd
// layer never exits the process itself).
func runHostCheck(ctx context.Context, flagPath, hostName string) error {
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
			fmt.Fprintf(os.Stderr, "ctmgr: warning: closing SSH connection: %v\n", cerr)
		}
	}()

	return runChecks(ctx, view, client, os.Stdout)
}

// runChecks prints one ✓/✗ line per probe and returns an ExitError when any
// non-warn check failed. It takes the Runner as a parameter so the cmd layer
// is testable end-to-end with a fake runner; all business logic stays in
// internal/core (ADR-0001) — this is presentation and exit mapping only.
func runChecks(ctx context.Context, cfg config.Config, r ssh.Runner, out io.Writer) error {
	checks := core.HostCheck(ctx, r, cfg)
	for _, c := range checks {
		if c.OK {
			_, _ = fmt.Fprintf(out, "✓ %s\n", c.Name)
			continue
		}
		_, _ = fmt.Fprintf(out, "✗ %s: %s\n", c.Name, c.Detail)
	}
	if code := core.ExitCode(checks); code != 0 {
		return ExitError{Code: code}
	}
	return nil
}

// resolveConfigPath picks the config path: --config flag, then CTMGR_CONFIG,
// then the default location. Flag and env paths go through config.ExpandPath
// so a literal ~ (e.g. CTMGR_CONFIG=~/x.yaml) resolves against the home dir.
func resolveConfigPath(flagPath string) (string, error) {
	p := flagPath
	if p == "" {
		if v := os.Getenv(envConfigPath); v != "" {
			p = v
		} else {
			return config.DefaultPath()
		}
	}
	return config.ExpandPath(p)
}
