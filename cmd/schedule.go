package cmd

import (
	"context"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/robfig/cron/v3"
	"github.com/spf13/cobra"

	"github.com/epiclabs-cc/ctmgr/internal/store"
)

// scheduleSetHost / scheduleSetStack / scheduleSetCron /
// scheduleSetRunNext are `ctmgr schedule set`'s flags.
var (
	scheduleSetHost   string
	scheduleSetStack  string
	scheduleSetCron   string
	scheduleSetRunNxt bool
)

// scheduleListHost is `ctmgr schedule list`'s --host filter. It shadows the
// root's persistent --host (pflag ignores duplicate registration): here the
// filter is the SCHEDULE's host name, not a config host selector — schedule
// management never dials a host.
var scheduleListHost string

// scheduleCmd is the backup-schedule management group (ADR-0013): the CRUD
// surface the daemon's tick loop later consumes. Like user management,
// schedule management is CLI-first — the dashboard stays read-only this
// pass (schedule forms defer with the write-dashboard era).
var scheduleCmd = &cobra.Command{
	Use:   "schedule",
	Short: "Manage backup schedules (the daemon's tick loop consumes them)",
}

var scheduleSetCmd = &cobra.Command{
	Use:   "set --host <name> [--stack <stack>] --cron \"<expr>\"",
	Short: "Create a backup schedule",
	Long: `Create a backup schedule. The cron expression uses the standard
5-field syntax (minute hour day-of-month month day-of-week, e.g.
"0 3 * * *" for 03:00 every day); it is validated at creation. Without
--stack the schedule covers the host's whole stacks directory. A duplicate
(host, stack) pair is rejected — remove the existing schedule first (ids
are shown by ctmgr schedule list). --run-on-next-start opts the schedule
into running once at the daemon's next start (the laptop/desktop pattern),
not only on cron ticks.`,
	Args: cobra.NoArgs,
	RunE: func(c *cobra.Command, _ []string) error {
		return runScheduleSet(c.Context(), cfgFile, scheduleSetHost, scheduleSetStack, scheduleSetCron, scheduleSetRunNxt, os.Stdout)
	},
}

var scheduleListCmd = &cobra.Command{
	Use:   "list [--host <name>]",
	Short: "List backup schedules (with the computed next run)",
	Args:  cobra.NoArgs,
	RunE: func(c *cobra.Command, _ []string) error {
		return runScheduleList(c.Context(), cfgFile, scheduleListHost, time.Now(), os.Stdout)
	},
}

var scheduleRemoveCmd = &cobra.Command{
	Use:     "remove <id>",
	Aliases: []string{"rm"},
	Short:   "Remove a backup schedule by id (no confirmation; ids are shown by list)",
	Args:    cobra.ExactArgs(1),
	RunE: func(c *cobra.Command, args []string) error {
		return runScheduleRemove(c.Context(), cfgFile, args[0], os.Stdout)
	},
}

// runScheduleSet creates one schedule. Thin by design (ADR-0001): all rules
// live in internal/store (host charset, cron grammar, dedupe).
func runScheduleSet(ctx context.Context, flagPath, host, stack, cronExpr string, runOnNextStart bool, out io.Writer) error {
	if strings.TrimSpace(host) == "" {
		return fmt.Errorf(`schedule set requires --host <name> (the container host whose stacks the schedule backs up)`)
	}
	if strings.TrimSpace(cronExpr) == "" {
		return fmt.Errorf(`schedule set requires --cron "<expr>" (a standard 5-field cron expression, e.g. "0 3 * * *")`)
	}

	s, err := openStore(flagPath)
	if err != nil {
		return err
	}
	defer func() { _ = s.Close() }()

	var stackPtr *string
	if stack != "" {
		stackPtr = &stack
	}
	id, err := s.CreateSchedule(ctx, host, stackPtr, cronExpr, runOnNextStart)
	if err != nil {
		return err
	}
	scope := "(host-wide)"
	if stackPtr != nil {
		scope = "stack " + *stackPtr
	}
	_, err = fmt.Fprintf(out, "✓ schedule %d created: host %s %s --cron %q\n", id, host, scope, cronExpr)
	return err
}

// nextRunFor parses a stored cron expression and returns the first
// matching instant after now, formatted in UTC. The expression was
// validated at write time, so a parse failure here is defensive only.
func nextRunFor(cronExpr string, now time.Time) string {
	sched, err := cron.ParseStandard(cronExpr)
	if err != nil {
		return "?"
	}
	return sched.Next(now).UTC().Format("2006-01-02 15:04")
}

// runScheduleList prints the schedules table (optionally filtered to one
// host's schedules). NEXT RUN is computed from the cron expression so the
// operator can sanity-check the schedule without waiting for a tick.
func runScheduleList(ctx context.Context, flagPath, hostFilter string, now time.Time, out io.Writer) error {
	s, err := openStore(flagPath)
	if err != nil {
		return err
	}
	defer func() { _ = s.Close() }()

	schedules, err := s.ListSchedules(ctx)
	if err != nil {
		return err
	}
	if hostFilter != "" {
		var filtered []store.Schedule
		for _, sc := range schedules {
			if sc.Host == hostFilter {
				filtered = append(filtered, sc)
			}
		}
		schedules = filtered
	}
	if len(schedules) == 0 {
		hint := "no schedules yet — create one with: ctmgr schedule set --host <name> --cron \"<expr>\""
		if hostFilter != "" {
			hint = fmt.Sprintf("no schedules for host %s", hostFilter)
		}
		_, err := fmt.Fprintln(out, hint)
		return err
	}

	_, _ = fmt.Fprintln(out, "ID      HOST      STACK        CRON        ENABLED  NEXT RUN (UTC)")
	for _, sc := range schedules {
		stack := "(host-wide)"
		if sc.Stack != nil {
			stack = *sc.Stack
		}
		enabled := "no"
		if sc.Enabled {
			enabled = "yes"
		}
		if _, err := fmt.Fprintf(out, "%-6d  %-9s  %-12s  %-10s  %-7s  %s\n",
			sc.ID, sc.Host, stack, sc.Cron, enabled, nextRunFor(sc.Cron, now)); err != nil {
			return err
		}
	}
	return nil
}

// runScheduleRemove deletes one schedule by id. Confirm-free by design: the
// id is only obtainable from `ctmgr schedule list`, and a removed schedule
// is re-creatable with one command.
func runScheduleRemove(ctx context.Context, flagPath, idArg string, out io.Writer) error {
	id, err := strconv.ParseInt(strings.TrimSpace(idArg), 10, 64)
	if err != nil {
		return fmt.Errorf("schedule id %q is not a number; run ctmgr schedule list to see the ids", idArg)
	}

	s, err := openStore(flagPath)
	if err != nil {
		return err
	}
	defer func() { _ = s.Close() }()

	// Resolve first: a friendly "no such schedule" beats a silent delete
	// that did nothing.
	if _, err := s.GetSchedule(ctx, id); err != nil {
		return err
	}
	if err := s.RemoveSchedule(ctx, id); err != nil {
		return err
	}
	_, err = fmt.Fprintf(out, "✓ schedule %d removed\n", id)
	return err
}

func init() {
	rootCmd.AddCommand(scheduleCmd)
	scheduleCmd.AddCommand(scheduleSetCmd, scheduleListCmd, scheduleRemoveCmd)
	scheduleSetCmd.Flags().StringVar(&scheduleSetHost, "host", "",
		"container host the schedule backs up (the hosts: entry name)")
	scheduleSetCmd.Flags().StringVar(&scheduleSetStack, "stack", "",
		"stack the schedule covers (omit for a host-wide schedule)")
	scheduleSetCmd.Flags().StringVar(&scheduleSetCron, "cron", "",
		`cron expression for the schedule (standard 5-field syntax, e.g. "0 3 * * *")`)
	scheduleSetCmd.Flags().BoolVar(&scheduleSetRunNxt, "run-on-next-start", false,
		"run this backup once at the daemon's next start (for hosts that are off at the scheduled time)")
	// Local --host filter shadowing the root's persistent --host (see the
	// comment on the variable): the filter is the schedule's host name.
	scheduleListCmd.Flags().StringVar(&scheduleListHost, "host", "",
		"limit the listing to one host's schedules (by schedule host name)")
}
