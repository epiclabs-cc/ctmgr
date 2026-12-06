package cmd

import (
	"context"
	"fmt"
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
	RunE: func(cmd *cobra.Command, _ []string) error {
		return runHostCheck(cmd.Context(), cfgFile)
	},
}

// runHostCheck resolves the config, connects, runs the checks, prints one
// line per check, and exits non-zero if any non-warn check failed.
func runHostCheck(ctx context.Context, flagPath string) error {
	path, err := resolveConfigPath(flagPath)
	if err != nil {
		return err
	}
	cfg, err := config.Load(path)
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}

	client, err := ssh.Connect(ctx, cfg.Host)
	if err != nil {
		return err
	}
	checks := core.HostCheck(ctx, client, cfg)
	if err := client.Close(); err != nil {
		fmt.Fprintf(os.Stderr, "ctmgr: warning: closing SSH connection: %v\n", err)
	}

	for _, c := range checks {
		if c.OK {
			fmt.Printf("✓ %s\n", c.Name)
			continue
		}
		fmt.Printf("✗ %s: %s\n", c.Name, c.Detail)
	}
	if code := core.ExitCode(checks); code != 0 {
		os.Exit(code)
	}
	return nil
}

// resolveConfigPath picks the config path: --config flag, then
// CTMGR_CONFIG, then the default location.
func resolveConfigPath(flagPath string) (string, error) {
	if flagPath != "" {
		return flagPath, nil
	}
	if v := os.Getenv(envConfigPath); v != "" {
		return v, nil
	}
	return config.DefaultPath()
}
