package server

import (
	"context"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/epiclabs-cc/ctmgr/internal/backup"
	"github.com/epiclabs-cc/ctmgr/internal/config"
	"github.com/epiclabs-cc/ctmgr/internal/ssh"
	"github.com/epiclabs-cc/ctmgr/internal/store"
)

// scheduler_test.go isolates the tick loop's OWN logic — due detection,
// serialization, history recording, last-run stamping, the one-shot flag —
// through the scheduler's seams. The per-stack backup itself is a seam (NOT
// a scripted Runner): backup.Run's remote command sequence is far too deep
// to fake credibly, and it is already covered by internal/backup's tests.

// fakeClock is the pinned clock the due-detection matrix runs against.
type fakeClock struct {
	t time.Time
}

func (c *fakeClock) Now() time.Time      { return c.t }
func (c *fakeClock) Add(d time.Duration) { c.t = c.t.Add(d) }

// stubRunner answers only what stack DISCOVERY needs (a host-wide
// schedule's `ls` plus the compose-file probes); everything else is a loud
// failure so a routing bug can never silently fake a pass.
type stubRunner struct {
	stacks []string // the `ls -1` listing
	ran    []string
}

func (r *stubRunner) Run(_ context.Context, cmd string) (ssh.Result, error) {
	r.ran = append(r.ran, cmd)
	if strings.HasPrefix(cmd, "ls -1 ") {
		return ssh.Result{Stdout: strings.Join(r.stacks, "\n") + "\n"}, nil
	}
	if strings.Contains(cmd, "if [ -f ") {
		return ssh.Result{Stdout: "compose.yml\n"}, nil
	}
	return ssh.Result{}, fmt.Errorf("stubRunner: unexpected command: %s", cmd)
}

func (r *stubRunner) Stream(_ context.Context, cmd string, _ io.Writer) (ssh.Result, error) {
	return ssh.Result{}, fmt.Errorf("stubRunner: unexpected Stream call: %s", cmd)
}

func (r *stubRunner) Close() error { return nil }

// stackRecorder records what the runStack seam was asked to back up, one
// entry per stack, and answers with a canned OK result.
type stackRecorder struct {
	calls []string
}

func (rec *stackRecorder) run(_ context.Context, _ ssh.Runner, _ config.Config, stack string) (backup.Result, error) {
	rec.calls = append(rec.calls, stack)
	return backup.Result{Stack: stack, State: backup.StateOK, LocalPath: "/b/" + stack + ".tar.gz", Detail: "ok"}, nil
}

// schedulerHarness bundles a scheduler with every seam stubbed, plus the
// store so tests can assert rows and the durable anchor.
type schedulerHarness struct {
	s     *Scheduler
	st    *store.Store
	clk   *fakeClock
	stack *stackRecorder
}

// newSchedulerHarness builds a scheduler over a temp store and the test
// config (a legacy "default" host), with the runner seam handing back a
// stub that discovers the given stacks.
func newSchedulerHarness(t *testing.T, cfg config.Config, lsStacks ...string) *schedulerHarness {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "ctmgr.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	h := &schedulerHarness{
		s:     nil,
		st:    st,
		clk:   &fakeClock{t: time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)},
		stack: &stackRecorder{},
	}
	h.s = NewScheduler(st, cfg)
	h.s.now = h.clk.Now
	runner := &stubRunner{stacks: lsStacks}
	h.s.newRunner = func(context.Context, config.HostConfig) (runnerCloser, error) { return runner, nil }
	h.s.runStack = h.stack.run
	return h
}

// mustSchedule creates a schedule row and returns it (the way the tick loop
// reads it back).
func (h *schedulerHarness) mustSchedule(t *testing.T, host string, stack *string, cronExpr string, flag bool) store.Schedule {
	t.Helper()
	id, err := h.st.CreateSchedule(context.Background(), host, stack, cronExpr, flag)
	if err != nil {
		t.Fatalf("CreateSchedule: %v", err)
	}
	sc, err := h.st.GetSchedule(context.Background(), id)
	if err != nil {
		t.Fatalf("GetSchedule: %v", err)
	}
	return *sc
}

func ptr(s string) *string { return &s }

// TestSchedulerDueMatrix is the due/catch-up semantics, pinned one case at a
// time against the durable anchor:
//
//   - never-run + not-flagged: the anchor is the DAEMON START, so the first
//     cron slot that passes after start fires (the never-run schedule does
//     not wait a full cron period from the epoch — only from start).
//   - last_run in the future: not due (a clock skew cannot double-fire).
//   - last_run in the past: due exactly when a cron slot has passed since
//     that run — a daemon that was down at a cron time catches up.
func TestSchedulerDueMatrix(t *testing.T) {
	start := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	tests := []struct {
		name    string
		cron    string
		lastRun time.Time // zero = never fired
		now     time.Time
		want    bool
	}{
		{
			name: "every-minute cron, slot not yet passed after start",
			cron: "* * * * *", now: start.Add(30 * time.Second), want: false,
		},
		{
			name: "every-minute cron, first slot passed after start",
			cron: "* * * * *", now: start.Add(60 * time.Second), want: true,
		},
		{
			name: "hourly cron, less than a slot since the last run",
			cron: "0 * * * *", lastRun: start.Add(5 * time.Minute),
			now: start.Add(30 * time.Minute), want: false,
		},
		{
			name: "hourly cron, a slot passed since the last run (catch-up)",
			cron: "0 * * * *", lastRun: start.Add(-90 * time.Minute),
			now: start.Add(time.Minute), want: true,
		},
		{
			name: "last_run in the future is never due",
			cron: "* * * * *", lastRun: start.Add(2 * time.Hour),
			now: start.Add(time.Hour), want: false,
		},
		{
			name: "last_run exactly on a cron slot: the NEXT slot is due",
			cron: "0 * * * *", lastRun: start.Add(-2 * time.Hour),
			now: start.Add(-time.Hour), want: true,
		},
	}
	h := newSchedulerHarness(t, testConfig(t))
	h.s.start = start
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sc := store.Schedule{ID: 1, Host: "default", Cron: tt.cron, LastRunAt: tt.lastRun, Enabled: true}
			if got := h.s.due(sc, tt.now); got != tt.want {
				t.Errorf("due(%q, last_run=%v, now=%v) = %v, want %v", tt.cron, tt.lastRun, tt.now, got, tt.want)
			}
		})
	}
}

func TestSchedulerDueInvalidCronNeverDue(t *testing.T) {
	// A corrupted row (CreateSchedule validates, so this is defensive):
	// never due, loudly logged, not a panic.
	h := newSchedulerHarness(t, testConfig(t))
	h.s.start = time.Now()
	var logged strings.Builder
	h.s.logf = func(format string, args ...any) { fmt.Fprintf(&logged, format, args...) }

	sc := store.Schedule{ID: 1, Host: "default", Cron: "not a cron", Enabled: true}
	if h.s.due(sc, time.Now()) {
		t.Fatal("an invalid cron expression must never be due")
	}
	if !strings.Contains(logged.String(), "invalid cron expression") {
		t.Errorf("log = %q, want a loud invalid-cron line", logged.String())
	}
}

func TestSchedulerTickFiresDueAndStampsLastRun(t *testing.T) {
	h := newSchedulerHarness(t, testConfig(t))
	sc := h.mustSchedule(t, "default", ptr("web"), "*/5 * * * *", false)

	// start 10:00, now 10:05:30: the first 5-minute slot after start has
	// passed.
	h.clk.Add(5*time.Minute + 30*time.Second)
	ctx := context.Background()
	h.s.tick(ctx, false)

	if got := len(h.stack.calls); got != 1 || h.stack.calls[0] != "web" {
		t.Fatalf("runStack calls = %v, want exactly one for web", h.stack.calls)
	}
	// One history row, the stack's own.
	runs, err := h.st.ListBackupRuns(ctx)
	if err != nil || len(runs) != 1 {
		t.Fatalf("ListBackupRuns = %v (%d rows)", err, len(runs))
	}
	if runs[0].Host != "default" || runs[0].Stack != "web" || runs[0].Outcome != "ok" || runs[0].TarballPath != "/b/web.tar.gz" {
		t.Errorf("history row = %+v, want default/web/ok with the canned tarball", runs[0])
	}
	// The durable anchor moved to the FIRE time.
	got, err := h.st.GetSchedule(ctx, sc.ID)
	if err != nil {
		t.Fatalf("GetSchedule: %v", err)
	}
	if want := h.clk.Now(); !got.LastRunAt.Equal(want) {
		t.Errorf("LastRunAt = %v, want the fire time %v", got.LastRunAt, want)
	}

	// A second tick at the SAME now must not re-fire: the anchor is the
	// durable last run, and the next slot after it has not arrived.
	before := len(h.stack.calls)
	h.s.tick(ctx, false)
	if len(h.stack.calls) != before {
		t.Errorf("second tick fired again at the same instant; calls = %v", h.stack.calls)
	}

	// A slot later, it fires again.
	h.clk.Add(5 * time.Minute)
	h.s.tick(ctx, false)
	if got := len(h.stack.calls); got != 2 {
		t.Errorf("calls after the next slot = %d, want 2", got)
	}
}

// TestSchedulerPanicRecovers pins the panic boundary (review M1): a backup
// that panics is logged loudly, does NOT stamp last_run (the stamp sits at
// the end of the run path, which the panic unwinds past), leaves the
// single-flight guard free, and the tick loop survives — the next due
// evaluation fires normally.
func TestSchedulerPanicRecovers(t *testing.T) {
	h := newSchedulerHarness(t, testConfig(t))
	sc := h.mustSchedule(t, "default", ptr("web"), "*/5 * * * *", false)
	h.clk.Add(5*time.Minute + 30*time.Second)
	ctx := context.Background()

	var logged strings.Builder
	h.s.logf = func(format string, args ...any) { fmt.Fprintf(&logged, format, args...) }
	h.s.runStack = func(context.Context, ssh.Runner, config.Config, string) (backup.Result, error) {
		panic("boom")
	}

	// The panicking fire: tick returns normally (the loop survives), the
	// panic is logged with its cause and stack.
	h.s.tick(ctx, false)
	log := logged.String()
	if !strings.Contains(log, "PANICKED") || !strings.Contains(log, "boom") {
		t.Errorf("log after the panicking fire = %q, want a loud PANICKED line carrying the cause", log)
	}
	if !strings.Contains(log, "goroutine") {
		t.Errorf("log after the panicking fire = %q, want the panic's stack trace", log)
	}

	// No history row for the run that panicked, and NO last_run stamp: the
	// schedule must refire on its next due evaluation, not skip a period.
	runs, err := h.st.ListBackupRuns(ctx)
	if err != nil || len(runs) != 0 {
		t.Errorf("ListBackupRuns = %v (%d rows), want 0 (a panicked fire records nothing)", err, len(runs))
	}
	got, err := h.st.GetSchedule(ctx, sc.ID)
	if err != nil {
		t.Fatalf("GetSchedule: %v", err)
	}
	if !got.LastRunAt.IsZero() {
		t.Errorf("LastRunAt after the panicking fire = %v, want zero (never stamped)", got.LastRunAt)
	}

	// The single-flight guard is free: the recovery sat AROUND fire, whose
	// defer already unlocked it.
	if !h.s.flight.TryLock() {
		t.Fatal("flight.TryLock after the panicking fire = false; the guard was left held")
	}
	h.s.flight.Unlock()

	// The loop survives: the real runStack seam restored, the next due
	// evaluation fires normally and stamps last_run.
	h.s.runStack = h.stack.run
	h.clk.Add(5 * time.Minute)
	h.s.tick(ctx, false)
	if gotCalls := len(h.stack.calls); gotCalls != 1 || h.stack.calls[0] != "web" {
		t.Fatalf("runStack calls after recovery = %v, want exactly one for web", h.stack.calls)
	}
	got, err = h.st.GetSchedule(ctx, sc.ID)
	if err != nil {
		t.Fatalf("GetSchedule(after recovery): %v", err)
	}
	if got.LastRunAt.IsZero() {
		t.Error("LastRunAt not stamped on the post-recovery fire")
	}
}

func TestSchedulerStartupFlagFiresThenClears(t *testing.T) {
	h := newSchedulerHarness(t, testConfig(t))
	sc := h.mustSchedule(t, "default", ptr("web"), "0 3 * * *", true)
	ctx := context.Background()

	// The startup tick fires the flagged schedule ONCE even though its cron
	// slot (03:00) is nowhere near now.
	h.s.tick(ctx, true)
	if got := len(h.stack.calls); got != 1 || h.stack.calls[0] != "web" {
		t.Fatalf("startup tick calls = %v, want exactly one for web", h.stack.calls)
	}
	got, err := h.st.GetSchedule(ctx, sc.ID)
	if err != nil {
		t.Fatalf("GetSchedule: %v", err)
	}
	if got.RunOnNextStart {
		t.Error("RunOnNextStart still set after the startup fire; the flag must clear")
	}
	if got.LastRunAt.IsZero() {
		t.Error("LastRunAt not stamped on the startup fire")
	}
	// And the flag stays cleared: a second startup tick (a restart) does
	// not re-fire — the flag means "force at daemon start", once.
	before := len(h.stack.calls)
	h.s.tick(ctx, true)
	if len(h.stack.calls) != before {
		t.Errorf("second startup tick re-fired the cleared flag; calls = %v", h.stack.calls)
	}
}

func TestSchedulerDisabledNeverFires(t *testing.T) {
	h := newSchedulerHarness(t, testConfig(t))
	id, err := h.st.CreateSchedule(context.Background(), "default", ptr("web"), "*/5 * * * *", false)
	if err != nil {
		t.Fatalf("CreateSchedule: %v", err)
	}
	if err := h.st.UpdateSchedule(context.Background(), id, "*/5 * * * *", false, false); err != nil {
		t.Fatalf("disable: %v", err)
	}

	h.clk.Add(5*time.Minute + 30*time.Second)
	h.s.tick(context.Background(), false)
	if got := len(h.stack.calls); got != 0 {
		t.Errorf("a disabled schedule fired: calls = %v", h.stack.calls)
	}
	runs, _ := h.st.ListBackupRuns(context.Background())
	if len(runs) != 0 {
		t.Errorf("a disabled schedule recorded rows: %+v", runs)
	}
}

func TestSchedulerSingleFlightSkipsAndRefires(t *testing.T) {
	h := newSchedulerHarness(t, testConfig(t))
	sc := h.mustSchedule(t, "default", ptr("web"), "*/5 * * * *", false)
	h.clk.Add(5*time.Minute + 30*time.Second)
	ctx := context.Background()

	// Another backup is running daemon-wide: the firing is SKIPPED without
	// stamping last_run, so it naturally refires when next due.
	h.s.flight.Lock()
	h.s.tick(ctx, false)
	if got := len(h.stack.calls); got != 0 {
		t.Errorf("a firing ran while the flight was held: calls = %v", h.stack.calls)
	}
	runs, _ := h.st.ListBackupRuns(ctx)
	if len(runs) != 0 {
		t.Errorf("a skipped firing recorded history: %+v", runs)
	}
	got, err := h.st.GetSchedule(ctx, sc.ID)
	if err != nil {
		t.Fatalf("GetSchedule: %v", err)
	}
	if !got.LastRunAt.IsZero() {
		t.Errorf("a skipped firing stamped last_run (%v); it must not", got.LastRunAt)
	}

	// The flight frees: the next tick fires it.
	h.s.flight.Unlock()
	h.s.tick(ctx, false)
	if got := len(h.stack.calls); got != 1 {
		t.Errorf("calls after the flight freed = %d, want 1", got)
	}
}

func TestSchedulerHostWideRecordsPerStack(t *testing.T) {
	// A host-wide (NULL stack) schedule discovers every stack and records
	// one row per stack; the run's results keep their own stack names.
	h := newSchedulerHarness(t, testConfig(t), "web", "api", "draft")
	h.mustSchedule(t, "default", nil, "*/5 * * * *", false)
	h.clk.Add(5*time.Minute + 30*time.Second)
	ctx := context.Background()

	h.s.tick(ctx, false)
	if got := strings.Join(h.stack.calls, ","); got != "web,api,draft" {
		t.Fatalf("runStack calls = %q, want one per discovered stack", got)
	}
	runs, err := h.st.ListBackupRuns(ctx)
	if err != nil {
		t.Fatalf("ListBackupRuns: %v", err)
	}
	if len(runs) != 3 {
		t.Fatalf("history rows = %d, want one per stack", len(runs))
	}
	seen := map[string]string{}
	for _, r := range runs {
		seen[r.Stack] = r.Outcome
	}
	for _, want := range []string{"web", "api", "draft"} {
		if seen[want] != "ok" {
			t.Errorf("row for %s = outcome %q, want ok", want, seen[want])
		}
	}
}

func TestSchedulerSSHDownRecordsErrorAndStamps(t *testing.T) {
	// The SSH-down path: ONE failed row (outcome=error), no run, and —
	// deliberately — a STAMPED last_run, so an hourly schedule retries at
	// its next cron slot instead of hammering a dead host every tick.
	h := newSchedulerHarness(t, testConfig(t))
	sc := h.mustSchedule(t, "default", nil, "*/5 * * * *", false)
	h.s.newRunner = func(context.Context, config.HostConfig) (runnerCloser, error) {
		return nil, fmt.Errorf("dial tcp 127.0.0.1:1: connect: connection refused")
	}
	h.clk.Add(5*time.Minute + 30*time.Second)
	ctx := context.Background()

	h.s.tick(ctx, false)
	if got := len(h.stack.calls); got != 0 {
		t.Errorf("a connect failure reached the backup: calls = %v", h.stack.calls)
	}
	runs, err := h.st.ListBackupRuns(ctx)
	if err != nil || len(runs) != 1 {
		t.Fatalf("ListBackupRuns = %v (%d rows), want exactly the failure row", err, len(runs))
	}
	r := runs[0]
	if r.Outcome != "error" || r.Stack != hostWideStackLabel {
		t.Errorf("failure row = %q/%q, want error/(host-wide)", r.Outcome, r.Stack)
	}
	if r.TarballPath != "" {
		t.Errorf("failure row tarball = %q, want empty", r.TarballPath)
	}
	if !strings.Contains(r.Detail, "SSH connection failed") {
		t.Errorf("failure detail = %q, want the SSH-down cause", r.Detail)
	}
	got, err := h.st.GetSchedule(ctx, sc.ID)
	if err != nil {
		t.Fatalf("GetSchedule: %v", err)
	}
	if want := h.clk.Now(); !got.LastRunAt.Equal(want) {
		t.Errorf("LastRunAt after the failure = %v, want stamped at the fire time %v", got.LastRunAt, want)
	}
}

func TestSchedulerUnknownHostRecordsErrorAndStamps(t *testing.T) {
	// A schedule naming a host the config no longer defines: recorded as a
	// failed run and stamped (an operator must fix the row; logging alone
	// would bury it).
	h := newSchedulerHarness(t, testConfig(t))
	sc := h.mustSchedule(t, "ghost", ptr("web"), "*/5 * * * *", false)
	h.clk.Add(5*time.Minute + 30*time.Second)
	ctx := context.Background()

	h.s.tick(ctx, false)
	if got := len(h.stack.calls); got != 0 {
		t.Errorf("an unknown-host fire reached the backup: calls = %v", h.stack.calls)
	}
	runs, err := h.st.ListBackupRuns(ctx)
	if err != nil || len(runs) != 1 {
		t.Fatalf("ListBackupRuns = %v (%d rows), want the failure row", err, len(runs))
	}
	if runs[0].Outcome != "error" || runs[0].Host != "ghost" || runs[0].Stack != "web" {
		t.Errorf("failure row = %q/%q/%q, want error/ghost/web", runs[0].Outcome, runs[0].Host, runs[0].Stack)
	}
	if !strings.Contains(runs[0].Detail, "not in the daemon's config") {
		t.Errorf("failure detail = %q, want the actionable host hint", runs[0].Detail)
	}
	got, err := h.st.GetSchedule(ctx, sc.ID)
	if err != nil {
		t.Fatalf("GetSchedule: %v", err)
	}
	if got.LastRunAt.IsZero() {
		t.Error("LastRunAt not stamped on the unknown-host failure")
	}
}
