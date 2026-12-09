package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/epiclabs-cc/ctmgr/internal/backup"
	"github.com/epiclabs-cc/ctmgr/internal/upgrade"
)

// recorder_test.go covers the history WRITE side (recorder.go): the
// backup.Result / upgrade.Result → row adapters, including the JSON
// renderings and the closed-store failure path. The read side (the same
// rows scanned back) is exercised through ListBackupRuns/ListUpgradeRuns so
// every asserted field is the one a reader actually sees.

func TestRecordBackupRunRowFields(t *testing.T) {
	s := openTemp(t)
	ctx := context.Background()

	started := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	finished := started.Add(90 * time.Second)
	res := backup.Result{
		Stack:     "web",
		State:     backup.StateOK,
		Detail:    "pulled web-20261208-1000.tar.gz (1.2 MiB)",
		LocalPath: "/backups/web-20261208-1000.tar.gz",
	}
	if err := RecordBackupRun(ctx, s, "ct01", "web", res, started, finished); err != nil {
		t.Fatalf("RecordBackupRun: %v", err)
	}

	runs, err := s.ListBackupRuns(ctx)
	if err != nil {
		t.Fatalf("ListBackupRuns: %v", err)
	}
	if len(runs) != 1 {
		t.Fatalf("rows = %d, want 1", len(runs))
	}
	r := runs[0]
	if r.Host != "ct01" || r.Stack != "web" {
		t.Errorf("host/stack = %q/%q, want ct01/web", r.Host, r.Stack)
	}
	if r.TarballPath != res.LocalPath {
		t.Errorf("TarballPath = %q, want %q", r.TarballPath, res.LocalPath)
	}
	if r.Outcome != "ok" {
		t.Errorf("Outcome = %q, want ok (StateOK's word)", r.Outcome)
	}
	if r.Detail != res.Detail {
		t.Errorf("Detail = %q, want the library's summary verbatim", r.Detail)
	}
	if !r.StartedAt.Equal(started) {
		t.Errorf("StartedAt = %v, want %v", r.StartedAt, started)
	}
	if !r.FinishedAt.Equal(finished) {
		t.Errorf("FinishedAt = %v, want %v", r.FinishedAt, finished)
	}
}

func TestRecordBackupRunOutcomeAndDetailDefaults(t *testing.T) {
	s := openTemp(t)
	ctx := context.Background()
	now := time.Now()

	// stackDown: its own outcome word; the caller may pass an empty stack
	// (the row falls back to the Result's own).
	err := RecordBackupRun(ctx, s, "ct01", "", backup.Result{
		Stack: "web", State: backup.StateStackDown, Detail: "STACK MAY BE DOWN",
	}, now, now)
	if err != nil {
		t.Fatalf("RecordBackupRun(stack-down): %v", err)
	}
	// error with NO detail: the row keeps at least the outcome's own word.
	err = RecordBackupRun(ctx, s, "ct01", "api", backup.Result{
		Stack: "api", State: backup.StateError,
	}, now, now)
	if err != nil {
		t.Fatalf("RecordBackupRun(error): %v", err)
	}

	runs, err := s.ListBackupRuns(ctx)
	if err != nil {
		t.Fatalf("ListBackupRuns: %v", err)
	}
	if len(runs) != 2 {
		t.Fatalf("rows = %d, want 2", len(runs))
	}
	if runs[0].Outcome != "error" || runs[0].Detail != "error" {
		t.Errorf("error row = outcome %q detail %q, want error/error (the state's own word)", runs[0].Outcome, runs[0].Detail)
	}
	if runs[1].Outcome != "stack-down" || runs[1].Stack != "web" || runs[1].Detail != "STACK MAY BE DOWN" {
		t.Errorf("stack-down row = %+v, want outcome stack-down, stack from the Result, detail verbatim", runs[1])
	}
}

func TestRecordBackupRunClosedStore(t *testing.T) {
	s := openTemp(t)
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	err := RecordBackupRun(context.Background(), s, "ct01", "web",
		backup.Result{Stack: "web", State: backup.StateOK}, time.Now(), time.Now())
	if err == nil {
		t.Fatal("RecordBackupRun on a closed store = nil error, want an error")
	}
	if !strings.Contains(err.Error(), "record backup run") {
		t.Errorf("err = %v, want the store-prefixed record error", err)
	}
}

func TestRecordUpgradeRunRowFields(t *testing.T) {
	s := openTemp(t)
	ctx := context.Background()

	started := time.Date(2026, 12, 8, 11, 0, 0, 0, time.UTC)
	finished := started.Add(45 * time.Second)

	// Single variable (the bare-tag compat form): From/To render bare, the
	// JSON objects key with the requested variable's name.
	res := upgrade.Result{
		Stack: "web", State: upgrade.StateOK,
		From: "1.2.3", To: "1.3.0",
		Detail: "drift advisory...\naffected images: nginx:1.3.0",
	}
	err := RecordUpgradeRun(ctx, s, "ct01", "web", res,
		map[string]string{"IMG_TAG": "1.3.0"}, started, finished)
	if err != nil {
		t.Fatalf("RecordUpgradeRun(single): %v", err)
	}

	// Multi-variable: From/To render "VAR=value" pairs, decoded back into
	// objects keyed by variable name.
	resMulti := upgrade.Result{
		Stack: "api", State: upgrade.StateError,
		From: "IMG_TAG_DB=16.4, IMG_TAG=1.2.3", To: "IMG_TAG_DB=16.4, IMG_TAG=1.3.0",
		Detail: "tag 1.3.0 is not pullable",
	}
	err = RecordUpgradeRun(ctx, s, "ct01", "api", resMulti,
		map[string]string{"IMG_TAG": "1.3.0", "IMG_TAG_DB": "16.4"}, started, finished)
	if err != nil {
		t.Fatalf("RecordUpgradeRun(multi): %v", err)
	}

	// Empty From/To (the flow stopped before the variable existed): {}.
	resEmpty := upgrade.Result{Stack: "worker", State: upgrade.StateError, Detail: "compose file missing"}
	err = RecordUpgradeRun(ctx, s, "ct01", "worker", resEmpty,
		map[string]string{"IMG_TAG": "2.0"}, started, finished)
	if err != nil {
		t.Fatalf("RecordUpgradeRun(empty): %v", err)
	}

	runs, err := s.ListUpgradeRuns(ctx)
	if err != nil {
		t.Fatalf("ListUpgradeRuns: %v", err)
	}
	if len(runs) != 3 {
		t.Fatalf("rows = %d, want 3", len(runs))
	}
	// Newest first: worker, api, web.
	worker, api, web := runs[0], runs[1], runs[2]

	if web.Stack != "web" || web.Outcome != "ok" || web.Host != "ct01" {
		t.Errorf("web row = %q/%q/%q, want ct01/web/ok", web.Host, web.Stack, web.Outcome)
	}
	if web.VarsJSON != `{"IMG_TAG":"1.3.0"}` {
		t.Errorf("web vars_json = %s, want the requested variable→tag", web.VarsJSON)
	}
	if web.FromJSON != `{"IMG_TAG":"1.2.3"}` || web.ToJSON != `{"IMG_TAG":"1.3.0"}` {
		t.Errorf("web from/to = %s / %s, want bare values keyed by the variable", web.FromJSON, web.ToJSON)
	}
	if !web.StartedAt.Equal(started) || !web.FinishedAt.Equal(finished) {
		t.Errorf("web times = %v..%v, want the bracket the caller passed", web.StartedAt, web.FinishedAt)
	}

	if api.FromJSON != `{"IMG_TAG":"1.2.3","IMG_TAG_DB":"16.4"}` || api.ToJSON != `{"IMG_TAG":"1.3.0","IMG_TAG_DB":"16.4"}` {
		t.Errorf("api from/to = %s / %s, want the pairs decoded back by variable", api.FromJSON, api.ToJSON)
	}
	if api.Outcome != "error" {
		t.Errorf("api outcome = %q, want error", api.Outcome)
	}

	if worker.FromJSON != "{}" || worker.ToJSON != "{}" {
		t.Errorf("worker from/to = %s / %s, want {} on both sides", worker.FromJSON, worker.ToJSON)
	}
	if worker.VarsJSON != `{"IMG_TAG":"2.0"}` {
		t.Errorf("worker vars_json = %s, want the requested set even when unused", worker.VarsJSON)
	}
}

func TestRecordUpgradeRunNilVars(t *testing.T) {
	// A nil vars map (a caller bug, but tolerated) encodes {} rather than
	// panicking, and a bare From value keys defensively.
	s := openTemp(t)
	ctx := context.Background()
	err := RecordUpgradeRun(ctx, s, "ct01", "web",
		upgrade.Result{Stack: "web", State: upgrade.StateOK, From: "1.2.3", To: "1.3.0"},
		nil, time.Now(), time.Now())
	if err != nil {
		t.Fatalf("RecordUpgradeRun(nil vars): %v", err)
	}
	runs, err := s.ListUpgradeRuns(ctx)
	if err != nil || len(runs) != 1 {
		t.Fatalf("ListUpgradeRuns = %v (%d rows)", err, len(runs))
	}
	if runs[0].VarsJSON != "{}" {
		t.Errorf("vars_json = %s, want {}", runs[0].VarsJSON)
	}
	if runs[0].FromJSON != `{"value":"1.2.3"}` {
		t.Errorf("from_json = %s, want the defensive \"value\" key", runs[0].FromJSON)
	}
}

func TestRecordUpgradeRunClosedStore(t *testing.T) {
	s := openTemp(t)
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	err := RecordUpgradeRun(context.Background(), s, "ct01", "web",
		upgrade.Result{Stack: "web", State: upgrade.StateOK}, map[string]string{"IMG_TAG": "2.0"},
		time.Now(), time.Now())
	if err == nil {
		t.Fatal("RecordUpgradeRun on a closed store = nil error, want an error")
	}
	if !strings.Contains(err.Error(), "record upgrade run") {
		t.Errorf("err = %v, want the store-prefixed record error", err)
	}
}

// TestMigrationV2FromV1 pins the upgrade path from a v1 database (the
// pre-scheduler schema): Open must apply the v2 ALTER (last_run_at, NULL
// until the first fire) without disturbing the existing rows, and the
// scheduler's SetScheduleLastRun must then work on the migrated row.
func TestMigrationV2FromV1(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "ctmgr.db")

	// Build a genuine v1 database: run the v1 migration by hand and stamp
	// the bookkeeping table at version 1.
	raw, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatalf("open raw v1 database: %v", err)
	}
	if _, err := raw.Exec(migrations[0]); err != nil {
		t.Fatalf("apply v1 schema: %v", err)
	}
	// The bookkeeping table is created by migrate() outside the migration
	// scripts themselves — the test reproduces that step by hand.
	if _, err := raw.Exec(`CREATE TABLE IF NOT EXISTS schema_migrations (
		version    INTEGER PRIMARY KEY,
		applied_at TEXT NOT NULL
	)`); err != nil {
		t.Fatalf("create schema_migrations: %v", err)
	}
	if _, err := raw.Exec(`INSERT INTO schema_migrations (version, applied_at) VALUES (1, '2026-01-01T00:00:00Z')`); err != nil {
		t.Fatalf("stamp v1: %v", err)
	}
	if _, err := raw.Exec(`INSERT INTO schedules (host, stack, cron, run_on_next_start, created_at, enabled)
		VALUES ('ct01', NULL, '0 3 * * *', 1, '2026-01-02T03:04:05Z', 1)`); err != nil {
		t.Fatalf("seed v1 schedule row: %v", err)
	}
	if err := raw.Close(); err != nil {
		t.Fatalf("close raw v1 database: %v", err)
	}

	// Open through the store: v1 → v2.
	s, err := Open(path)
	if err != nil {
		t.Fatalf("Open(v1 database): %v", err)
	}
	defer func() { _ = s.Close() }()

	v, err := s.migrationsApplied(context.Background())
	if err != nil {
		t.Fatalf("migrationsApplied: %v", err)
	}
	if v != 2 {
		t.Fatalf("schema version after Open = %d, want 2", v)
	}

	// The pre-existing row survives with its data intact and a NULL
	// last_run_at (a zero LastRunAt: "never fired").
	scs, err := s.ListSchedules(context.Background())
	if err != nil {
		t.Fatalf("ListSchedules: %v", err)
	}
	if len(scs) != 1 {
		t.Fatalf("schedules after migration = %d, want the pre-existing row only", len(scs))
	}
	sc := scs[0]
	if sc.Host != "ct01" || sc.Stack != nil || sc.Cron != "0 3 * * *" || !sc.RunOnNextStart || !sc.Enabled {
		t.Errorf("migrated schedule = %+v, want the v1 row's fields carried over", sc)
	}
	if !sc.LastRunAt.IsZero() {
		t.Errorf("LastRunAt = %v, want zero (the v2 column starts NULL)", sc.LastRunAt)
	}

	// The scheduler's anchor write works on the migrated row and is durable
	// across a close/reopen.
	when := time.Date(2026, 12, 8, 9, 30, 0, 0, time.UTC)
	if err := s.SetScheduleLastRun(context.Background(), sc.ID, when); err != nil {
		t.Fatalf("SetScheduleLastRun: %v", err)
	}
	_ = s.Close()
	s2, err := Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = s2.Close() }()
	got, err := s2.GetSchedule(context.Background(), sc.ID)
	if err != nil {
		t.Fatalf("GetSchedule after reopen: %v", err)
	}
	if !got.LastRunAt.Equal(when) {
		t.Errorf("LastRunAt after reopen = %v, want %v (durable anchor)", got.LastRunAt, when)
	}
}

// TestSetScheduleLastRunRoundTrip covers the durable anchor write: the
// value round-trips (stored RFC3339 UTC, read back equal), an unknown id is
// the established not-found error, and UpdateSchedule's column list never
// touches last_run_at (an update after a stamp keeps the anchor).
func TestSetScheduleLastRunRoundTrip(t *testing.T) {
	s := openTemp(t)
	ctx := context.Background()

	id, err := s.CreateSchedule(ctx, "ct01", ptrString("web"), "*/5 * * * *", false)
	if err != nil {
		t.Fatalf("CreateSchedule: %v", err)
	}

	when := time.Date(2026, 12, 8, 14, 5, 0, 0, time.UTC)
	if err := s.SetScheduleLastRun(ctx, id, when); err != nil {
		t.Fatalf("SetScheduleLastRun: %v", err)
	}
	sc, err := s.GetSchedule(ctx, id)
	if err != nil {
		t.Fatalf("GetSchedule: %v", err)
	}
	if !sc.LastRunAt.Equal(when) {
		t.Errorf("LastRunAt = %v, want %v", sc.LastRunAt, when)
	}

	// Non-UTC input is normalized to UTC like every other timestamp.
	if err := s.SetScheduleLastRun(ctx, id, time.Date(2026, 12, 8, 16, 0, 0, 0, time.FixedZone("X", 2*3600))); err != nil {
		t.Fatalf("SetScheduleLastRun(non-UTC): %v", err)
	}
	sc, err = s.GetSchedule(ctx, id)
	if err != nil {
		t.Fatalf("GetSchedule: %v", err)
	}
	if want := time.Date(2026, 12, 8, 14, 0, 0, 0, time.UTC); !sc.LastRunAt.Equal(want) {
		t.Errorf("LastRunAt = %v, want %v (normalized to UTC)", sc.LastRunAt, want)
	}

	// An unknown id is the not-found error, detectable with errors.Is.
	err = s.SetScheduleLastRun(ctx, 9999, when)
	if !errors.Is(err, ErrScheduleNotFound) {
		t.Errorf("SetScheduleLastRun(unknown id) = %v, want an error wrapping ErrScheduleNotFound", err)
	}

	// UpdateSchedule rewrites cron/flag/enabled but must leave last_run_at.
	if err := s.UpdateSchedule(ctx, id, "0 4 * * *", false, false); err != nil {
		t.Fatalf("UpdateSchedule: %v", err)
	}
	sc, err = s.GetSchedule(ctx, id)
	if err != nil {
		t.Fatalf("GetSchedule: %v", err)
	}
	if sc.Cron != "0 4 * * *" || sc.Enabled {
		t.Errorf("UpdateSchedule did not apply: %+v", sc)
	}
	if want := time.Date(2026, 12, 8, 14, 0, 0, 0, time.UTC); !sc.LastRunAt.Equal(want) {
		t.Errorf("LastRunAt after UpdateSchedule = %v, want %v (untouched)", sc.LastRunAt, want)
	}
}
