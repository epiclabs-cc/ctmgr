package store

import (
	"context"
	"fmt"
	"time"
)

// historyReadLimit caps how many rows the read-only history/schedule lists
// return: v0.3.0 has no pagination, and an unbounded SELECT would grow with
// every scheduled backup once history writes land. Newest first.
const historyReadLimit = 200

// BackupRun is one row of backup history (ADR-0013): a finished backup run
// recorded by the daemon's scheduler (the write wiring lands with
// scheduling; the CLI path records nothing yet).
type BackupRun struct {
	ID          int64
	Host        string
	Stack       string
	TarballPath string
	Outcome     string
	Detail      string
	StartedAt   time.Time
	FinishedAt  time.Time
}

// UpgradeRun is one row of upgrade history (ADR-0013): a finished upgrade
// with the variable snapshot before (from_json) and after (to_json) it.
type UpgradeRun struct {
	ID         int64
	Host       string
	Stack      string
	VarsJSON   string
	FromJSON   string
	ToJSON     string
	Outcome    string
	Detail     string
	StartedAt  time.Time
	FinishedAt time.Time
}

// Schedule is one backup schedule row (ADR-0013). Stack is nil for a
// host-wide schedule (the schema's NULL stack); Cron is the validated cron
// expression. LastRunAt is the durable anchor the daemon's scheduler
// evaluates the cron expression against (v2 migration): zero means the
// schedule has never fired, and the scheduler anchors at daemon start
// instead.
type Schedule struct {
	ID             int64
	Host           string
	Stack          *string // nil = host-wide schedule
	Cron           string
	RunOnNextStart bool
	Enabled        bool
	CreatedAt      time.Time
	LastRunAt      time.Time // zero = never fired
}

// ListBackupRuns returns the newest backup_runs rows (newest first, capped
// at historyReadLimit).
func (s *Store) ListBackupRuns(ctx context.Context) ([]BackupRun, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, host, stack, tarball_path, outcome, detail, started_at, finished_at
		 FROM backup_runs ORDER BY started_at DESC, id DESC LIMIT ?`, historyReadLimit)
	if err != nil {
		return nil, fmt.Errorf("store: list backup runs: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var runs []BackupRun
	for rows.Next() {
		var r BackupRun
		var started, finished string
		if err := rows.Scan(&r.ID, &r.Host, &r.Stack, &r.TarballPath, &r.Outcome, &r.Detail, &started, &finished); err != nil {
			return nil, fmt.Errorf("store: scan backup run: %w", err)
		}
		if r.StartedAt, err = time.Parse(time.RFC3339, started); err != nil {
			return nil, fmt.Errorf("store: scan backup run: bad started_at %q: %w", started, err)
		}
		if r.FinishedAt, err = time.Parse(time.RFC3339, finished); err != nil {
			return nil, fmt.Errorf("store: scan backup run: bad finished_at %q: %w", finished, err)
		}
		runs = append(runs, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: list backup runs: %w", err)
	}
	return runs, nil
}

// ListUpgradeRuns returns the newest upgrade_runs rows (newest first,
// capped at historyReadLimit).
func (s *Store) ListUpgradeRuns(ctx context.Context) ([]UpgradeRun, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, host, stack, vars_json, from_json, to_json, outcome, detail, started_at, finished_at
		 FROM upgrade_runs ORDER BY started_at DESC, id DESC LIMIT ?`, historyReadLimit)
	if err != nil {
		return nil, fmt.Errorf("store: list upgrade runs: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var runs []UpgradeRun
	for rows.Next() {
		var r UpgradeRun
		var started, finished string
		if err := rows.Scan(&r.ID, &r.Host, &r.Stack, &r.VarsJSON, &r.FromJSON, &r.ToJSON, &r.Outcome, &r.Detail, &started, &finished); err != nil {
			return nil, fmt.Errorf("store: scan upgrade run: %w", err)
		}
		if r.StartedAt, err = time.Parse(time.RFC3339, started); err != nil {
			return nil, fmt.Errorf("store: scan upgrade run: bad started_at %q: %w", started, err)
		}
		if r.FinishedAt, err = time.Parse(time.RFC3339, finished); err != nil {
			return nil, fmt.Errorf("store: scan upgrade run: bad finished_at %q: %w", finished, err)
		}
		runs = append(runs, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: list upgrade runs: %w", err)
	}
	return runs, nil
}

// ListSchedules returns every schedule row (ascending by id, so list
// output and the CLI's remove-by-id stay stable). The schema's NULL stack
// (host-wide schedule) becomes a nil Stack pointer. Individual schedule
// reads share the same scanner (scanSchedule in schedules.go).
func (s *Store) ListSchedules(ctx context.Context) ([]Schedule, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, host, stack, cron, run_on_next_start, enabled, created_at, last_run_at
		 FROM schedules ORDER BY id ASC`)
	if err != nil {
		return nil, fmt.Errorf("store: list schedules: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var schedules []Schedule
	for rows.Next() {
		sc, err := scanSchedule(rows)
		if err != nil {
			return nil, fmt.Errorf("store: list schedules: %w", err)
		}
		schedules = append(schedules, *sc)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: list schedules: %w", err)
	}
	return schedules, nil
}
