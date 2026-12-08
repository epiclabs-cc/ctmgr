package server

import (
	"context"
	"fmt"
	"runtime/debug"
	"sync"
	"time"

	"github.com/robfig/cron/v3"

	"github.com/epiclabs-cc/ctmgr/internal/backup"
	"github.com/epiclabs-cc/ctmgr/internal/config"
	"github.com/epiclabs-cc/ctmgr/internal/core"
	"github.com/epiclabs-cc/ctmgr/internal/ssh"
	"github.com/epiclabs-cc/ctmgr/internal/store"
)

// schedulerDefaultTick is the daemon's production tick interval: cron
// granularity is minutes, so a 60 s tick is plenty and keeps every cron time
// hit within one minute of its wall-clock slot.
const schedulerDefaultTick = 60 * time.Second

// hostWideStackLabel is the stack name recorded in backup history for a
// host-wide schedule that failed BEFORE discovering any stacks (connect
// failure, dead stacks dir): the stack column is NOT NULL, and "(host-wide)"
// says "this row is the schedule's whole fire, not one stack".
const hostWideStackLabel = "(host-wide)"

// Scheduler is the daemon's backup tick loop (ADR-0013): every tick it
// evaluates the enabled schedules' cron expressions against their DURABLE
// last-run anchor (schedules.last_run_at, migration v2 — persisted, so a
// daemon restart neither re-fires nor loses a due firing) and runs the due
// ones through the same internal/backup path the CLI uses, recording every
// actual run into backup history.
//
// Due semantics:
//
//   - anchor = schedules.last_run_at when set, else the daemon start time —
//     so a never-run schedule fires as soon as its first cron slot passes
//     after the daemon started, and a schedule that last ran an hour ago
//     fires on its next cron slot after THAT run.
//   - run_on_next_start is a one-shot at the daemon's start (the
//     laptop/desktop pattern): the startup tick fires the flagged enabled
//     schedules once and clears the flag. The durable last_run makes the
//     "missed while down" catch-up automatic — the flag means "force at
//     daemon start", not "the only trigger".
//
// Every fire is SERIALIZED: one backup at a time daemon-wide
// (schedulerDefaultTick granularity plus a single-flight guard — a firing
// that arrives while another backup runs is SKIPPED, and because the durable
// last_run is only stamped on actual runs, a skipped firing naturally
// refires on the next tick).
//
// Runner failures (SSH down) are recorded as failed history rows and DO
// stamp last_run: an hourly schedule must not hammer a dead host every
// 60 s tick; the next cron slot after the failure is the retry.
type Scheduler struct {
	st  *store.Store
	cfg config.Config

	// interval is the tick period; NewScheduler defaults it to
	// schedulerDefaultTick, tests inject something small.
	interval time.Duration
	// start is the daemon-start anchor for never-run schedules; Run stamps
	// it from the clock right before the first tick.
	start time.Time
	// now is the clock seam (ADR-0008): time.Now in production, pinned in
	// tests so the due-detection matrix is deterministic.
	now func() time.Time
	// newRunner is the SSH-connection seam: ssh.Connect in production, a
	// failing stub in tests (the SSH-down path) or a canned runner (the
	// same seam Server.connect uses for the dashboard's probes).
	newRunner func(ctx context.Context, hc config.HostConfig) (runnerCloser, error)
	// runStack is the per-stack backup seam: backup.Run in production. A
	// seam (not a canned Runner) because backup.Run's remote command
	// sequence is far too deep to script credibly in a unit test — the
	// scheduler's OWN logic (due detection, serialization, recording,
	// last-run stamping) is what the tests isolate.
	runStack func(ctx context.Context, r ssh.Runner, view config.Config, stack string) (backup.Result, error)
	// logf is the daemon log: every fire, skip, and failure lands there.
	logf func(format string, args ...any)

	// flight is the single-flight guard: one backup daemon-wide.
	flight sync.Mutex
}

// NewScheduler builds the tick loop over an open store and the daemon's
// FULL config (schedules name config hosts; each fire projects the per-host
// view through cfg.HostView exactly like the CLI does). Everything is wired
// real; tests overwrite the seam fields.
func NewScheduler(st *store.Store, cfg config.Config) *Scheduler {
	return &Scheduler{
		st:       st,
		cfg:      cfg,
		interval: schedulerDefaultTick,
		now:      time.Now,
		newRunner: func(ctx context.Context, hc config.HostConfig) (runnerCloser, error) {
			return ssh.Connect(ctx, hc)
		},
		runStack: backup.Run,
		logf:     func(string, ...any) {},
	}
}

// SetInterval overrides the tick period. Production never calls it (the
// default already matches cron granularity); the cmd layer's tests shrink it
// so the serve smoke test stays bounded.
func (s *Scheduler) SetInterval(d time.Duration) { s.interval = d }

// SetLogf installs the daemon-log sink (the cmd layer wires one writing to
// serve's output). Every fire, skip, and failure lands there.
func (s *Scheduler) SetLogf(f func(format string, args ...any)) { s.logf = f }

// Run drives the tick loop until ctx is done (the serve shutdown signal).
// The FIRST tick is immediate (the startup one-shot: run_on_next_start
// schedules fire here), then every interval.
func (s *Scheduler) Run(ctx context.Context) {
	s.start = s.now()
	ticker := time.NewTicker(s.interval)
	defer ticker.Stop()
	s.tick(ctx, true)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.tick(ctx, false)
		}
	}
}

// tick evaluates every enabled schedule once. startup marks the daemon's
// first tick: flagged schedules fire there (once) and the flag is cleared.
func (s *Scheduler) tick(ctx context.Context, startup bool) {
	now := s.now()
	schedules, err := s.st.ListSchedules(ctx)
	if err != nil {
		s.logf("scheduler: list schedules failed; tick skipped: %v", err)
		return
	}
	for _, sc := range schedules {
		if !sc.Enabled {
			continue // disabled schedules never fire
		}
		if startup && sc.RunOnNextStart {
			s.safeFire(ctx, sc, now)
			s.clearRunOnNextStart(ctx, sc)
			continue
		}
		if s.due(sc, now) {
			s.safeFire(ctx, sc, now)
		}
	}
}

// safeFire is the panic boundary around one fire (review M1): a backup
// panicking — a seam bug, a library defect reaching through runStack —
// must not kill the daemon's tick loop, whose death silently disables
// every schedule with no error surface beyond the process log. The panic
// is logged loudly (with the stack) and the loop moves on. Recovering here
// — around fire, not inside it — also means fire's defer (the single-flight
// unlock) has already run, so the guard is free for the next fire.
//
// A panicked fire does NOT stamp the durable last_run: the stamp happens at
// the END of the run path (runScheduledBackup's tail), which a panic
// unwinds past — so the schedule refires on its next due evaluation instead
// of skipping a period.
func (s *Scheduler) safeFire(ctx context.Context, sc store.Schedule, firedAt time.Time) {
	defer func() {
		if r := recover(); r != nil {
			s.logf("scheduler: schedule %d (host %s) PANICKED during its fire: %v\n%s", sc.ID, sc.Host, r, debug.Stack())
		}
	}()
	s.fire(ctx, sc, firedAt)
}

// due reports whether sc's cron expression has a slot at or before now when
// evaluated from its anchor: the durable last run, or the daemon start for a
// never-run schedule. cron.ParseStandard is the same grammar
// CreateSchedule/UpdateSchedule validated at write time — a parse failure
// here is a defensive branch (a corrupted row), logged loudly and treated as
// never-due until the row is fixed.
func (s *Scheduler) due(sc store.Schedule, now time.Time) bool {
	sched, err := cron.ParseStandard(sc.Cron)
	if err != nil {
		s.logf("scheduler: schedule %d (host %s) has an invalid cron expression %q (%v); fix it with 'ctmgr schedule set' — it will not fire until then", sc.ID, sc.Host, sc.Cron, err)
		return false
	}
	anchor := sc.LastRunAt
	if anchor.IsZero() {
		anchor = s.start
	}
	return !sched.Next(anchor).After(now)
}

// clearRunOnNextStart clears the one-shot flag after a startup fire. The
// flag's meaning stays "force at daemon start"; missing the row (removed
// meanwhile) is only a log line.
func (s *Scheduler) clearRunOnNextStart(ctx context.Context, sc store.Schedule) {
	if err := s.st.UpdateSchedule(ctx, sc.ID, sc.Cron, false, sc.Enabled); err != nil {
		s.logf("scheduler: clear run_on_next_start on schedule %d: %v", sc.ID, err)
	}
}

// fire runs one schedule's backup. The single-flight guard is acquired
// BEFORE anything else: a firing that arrives while another backup runs
// daemon-wide is skipped WITHOUT stamping last_run, so it refires on the
// next tick (or its next cron slot, whichever the anchor then says).
func (s *Scheduler) fire(ctx context.Context, sc store.Schedule, firedAt time.Time) {
	if !s.flight.TryLock() {
		s.logf("scheduler: schedule %d (host %s) skipped: another backup is already running; it refires when next due", sc.ID, sc.Host)
		return
	}
	defer s.flight.Unlock()
	s.runScheduledBackup(ctx, sc, firedAt)
}

// runScheduledBackup executes one schedule: connect through the per-host
// projection, discover the targets when the schedule is host-wide, run each
// stack through the library, record every result into backup history, and —
// only on an ACTUAL fire, including the connect-failure path — stamp the
// durable last_run so the next anchor moves.
func (s *Scheduler) runScheduledBackup(ctx context.Context, sc store.Schedule, firedAt time.Time) {
	view, err := s.cfg.HostView(sc.Host)
	if err != nil {
		// The schedule names a host the loaded config does not define: the
		// operator renamed or removed it. Record it as a failed run and
		// stamp last_run — the row must be fixed by an operator, and
		// logging it every 60 s tick without a history row would bury it.
		s.logf("scheduler: schedule %d (host %s): %v", sc.ID, sc.Host, err)
		s.recordFailure(ctx, sc, fmt.Sprintf("schedule %d: host %q is not in the daemon's config: %v (fix the config or remove the schedule with 'ctmgr schedule remove %d')", sc.ID, sc.Host, err, sc.ID), firedAt)
		s.stampLastRun(ctx, sc.ID, firedAt)
		return
	}

	scope := hostWideStackLabel
	if sc.Stack != nil {
		scope = *sc.Stack
	}
	s.logf("scheduler: firing schedule %d (host %s, %s)", sc.ID, sc.Host, scope)

	rc, err := s.newRunner(ctx, view.Host)
	if err != nil {
		// SSH down: a failed history row (outcome=error) and a stamped
		// last_run — the next cron slot after NOW is the retry, not the
		// next 60 s tick ("don't hammer a dead host").
		s.logf("scheduler: schedule %d (host %s): SSH connection failed: %v", sc.ID, sc.Host, err)
		s.recordFailure(ctx, sc, fmt.Sprintf("backup %s: SSH connection failed: %v (the host is unreachable; the schedule retries at its next cron time)", scope, err), firedAt)
		s.stampLastRun(ctx, sc.ID, firedAt)
		return
	}
	defer func() {
		if cerr := rc.Close(); cerr != nil {
			s.logf("scheduler: closing SSH connection to host %s: %v", sc.Host, cerr)
		}
	}()

	// Targets: the schedule's stack, or every discovered stack for a
	// host-wide schedule — the same discovery the CLI's --all walks.
	var targets []string
	if sc.Stack != nil {
		targets = []string{*sc.Stack}
	} else {
		stacks, err := core.DiscoverStacks(ctx, rc, view.StacksDir)
		if err != nil {
			s.logf("scheduler: schedule %d (host %s): stack discovery failed: %v", sc.ID, sc.Host, err)
			s.recordFailure(ctx, sc, fmt.Sprintf("backup %s: stack discovery failed: %v (run 'ctmgr host check' to diagnose)", scope, err), firedAt)
			s.stampLastRun(ctx, sc.ID, firedAt)
			return
		}
		if len(stacks) == 0 {
			s.logf("scheduler: schedule %d (host %s): no stacks found in %q — nothing to back up", sc.ID, sc.Host, view.StacksDir)
			s.stampLastRun(ctx, sc.ID, firedAt)
			return
		}
		targets = stacks
	}

	for _, t := range targets {
		started := s.now()
		res, err := s.runStack(ctx, rc, view, t)
		finished := s.now()
		if err != nil && res.Detail == "" {
			res.Detail = err.Error()
		}
		if res.Stack == "" {
			res.Stack = t
		}
		if err := store.RecordBackupRun(ctx, s.st, sc.Host, t, res, started, finished); err != nil {
			// History recording is best-effort everywhere (ADR-0013): the
			// run itself already happened; its outcome is still on the log.
			s.logf("scheduler: recording the backup history row for %s/%s failed: %v", sc.Host, t, err)
		}
		switch {
		case err == nil && res.State == backup.StateOK:
			s.logf("scheduler: backup %s/%s ok (%s)", sc.Host, t, res.LocalPath)
		default:
			detail := res.Detail
			if detail == "" {
				detail = res.State.String()
			}
			s.logf("scheduler: backup %s/%s FAILED: %s", sc.Host, t, detail)
		}
	}

	s.stampLastRun(ctx, sc.ID, firedAt)
}

// recordFailure writes ONE failed backup history row for a fire that could
// not run (unconfigured host, SSH down, dead stacks dir): outcome=error, no
// tarball, the actionable message as Detail. Best-effort like every history
// write; the log line above already carries the cause.
func (s *Scheduler) recordFailure(ctx context.Context, sc store.Schedule, detail string, firedAt time.Time) {
	stack := hostWideStackLabel
	if sc.Stack != nil {
		stack = *sc.Stack
	}
	res := backup.Result{Stack: stack, State: backup.StateError, Detail: detail}
	if err := store.RecordBackupRun(ctx, s.st, sc.Host, stack, res, firedAt, firedAt); err != nil {
		s.logf("scheduler: recording the failure history row for schedule %d failed: %v", sc.ID, err)
	}
}

// stampLastRun moves the schedule's durable anchor to the FIRE time (the
// tick's now, not the run's finish — a long backup must not delay the next
// cron slot). A stamp failure is a log line: the run happened; only the
// catch-up anchor lags.
func (s *Scheduler) stampLastRun(ctx context.Context, id int64, when time.Time) {
	if err := s.st.SetScheduleLastRun(ctx, id, when); err != nil {
		s.logf("scheduler: stamp last_run on schedule %d: %v", id, err)
	}
}
