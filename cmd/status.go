package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/epiclabs-cc/ctmgr/internal/config"
	"github.com/epiclabs-cc/ctmgr/internal/core"
	"github.com/epiclabs-cc/ctmgr/internal/ssh"
)

// statusStack holds the value of the --stack flag.
var statusStack string

var statusCmd = &cobra.Command{
	Use:   "status",
	Short: "Show configured vs. running image tags for every stack",
	RunE: func(c *cobra.Command, _ []string) error {
		return runStatus(c.Context(), cfgFile, statusStack, hostFlag)
	},
}

// runStatus resolves the config (and the --host selection, ADR-0012),
// connects, and prints the status table.
// Thin by design (ADR-0001): all probing and state classification lives in
// internal/core; this is presentation and exit mapping only.
func runStatus(ctx context.Context, flagPath, filter, hostName string) error {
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

	return runStatusTable(ctx, view, client, filter, os.Stdout)
}

// runStatusTable prints the STACK / CONFIGURED / RUNNING / STATE table and
// returns an ExitError with core.StatusExitCode's mapping. It takes the
// Runner as a parameter so the cmd layer is testable end-to-end with a fake
// runner (same seam as runChecks).
func runStatusTable(ctx context.Context, cfg config.Config, r ssh.Runner, filter string, out io.Writer) error {
	statuses, err := core.StackStatuses(ctx, r, cfg, filter)
	if errors.Is(err, core.ErrStacksDirMissing) {
		_, _ = fmt.Fprintf(out, "ctmgr: stacks dir %q not found on the remote host — run 'ctmgr host check' to diagnose\n", cfg.StacksDir)
		return ExitError{Code: 1}
	}
	if err != nil {
		return err
	}
	if err := printStatusTable(out, statuses); err != nil {
		return err
	}
	if code := core.StatusExitCode(statuses, nil); code != 0 {
		return ExitError{Code: code}
	}
	return nil
}

// printStatusTable renders the status rows: a fixed-width 4-column table
// with, under any non-OK row, an indented detail line. The RUNNING column
// joins the running image tags (comma-separated; digest forms as-is).
func printStatusTable(out io.Writer, statuses []core.StackStatus) error {
	const sep = "  "
	header := []string{"STACK", "CONFIGURED", "RUNNING", "STATE"}
	rows := make([][]string, 0, len(statuses))
	for _, s := range statuses {
		configured := s.ConfiguredTag
		if !s.Configured {
			configured = "-"
		}
		rows = append(rows, []string{
			s.Stack,
			configured,
			strings.Join(s.RunningTags(), ","),
			s.State.String(),
		})
	}

	widths := make([]int, len(header))
	for i, h := range header {
		widths[i] = len(h)
	}
	for _, row := range rows {
		for i, cell := range row {
			if len(cell) > widths[i] {
				widths[i] = len(cell)
			}
		}
	}

	write := func(cells []string) error {
		var b strings.Builder
		for i, cell := range cells {
			b.WriteString(cell)
			if i < len(cells)-1 {
				b.WriteString(strings.Repeat(" ", widths[i]-len(cell)+len(sep)))
			}
		}
		_, err := fmt.Fprintln(out, strings.TrimRight(b.String(), " "))
		return err
	}
	if err := write(header); err != nil {
		return err
	}
	for i, row := range rows {
		if err := write(row); err != nil {
			return err
		}
		// A non-OK row's explanation goes right beneath it, indented.
		if d := statuses[i].Detail; d != "" {
			if _, err := fmt.Fprintf(out, "  ↳ %s\n", d); err != nil {
				return err
			}
		}
	}
	return nil
}
