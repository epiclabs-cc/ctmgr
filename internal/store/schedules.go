package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/robfig/cron/v3"

	"github.com/epiclabs-cc/ctmgr/internal/config"
)

// ErrScheduleNotFound is returned when no schedule with the given id
// exists. Detect it with errors.Is.
var ErrScheduleNotFound = errors.New("schedule not found")

// ErrScheduleDuplicate is returned when a schedule for the same
// (host, stack-or-null) pair already exists. Detect it with errors.Is.
var ErrScheduleDuplicate = errors.New("schedule already exists")

// validateCronExpr checks a schedule's cron expression against the standard
// 5-field cron grammar (cron.ParseStandard: minute hour day-of-month month
// day-of-week, with @descriptors). The error is actionable: it repeats the
// expression, the parser's own complaint, and an example.
func validateCronExpr(cronExpr string) error {
	if _, err := cron.ParseStandard(cronExpr); err != nil {
		return fmt.Errorf("invalid cron expression %q: %v (use the standard 5-field cron syntax, e.g. \"0 3 * * *\" for 03:00 every day)", cronExpr, err)
	}
	return nil
}

// ValidateCronExpr checks a cron expression against the standard 5-field
// grammar (cron.ParseStandard) and returns an actionable error. Exported so
// the daemon's schedule handlers reject a bad expression BEFORE touching the
// store — the cron rule has one home (this package), exactly like
// config.ValidateHostName for host names (ADR-0012).
func ValidateCronExpr(cronExpr string) error {
	return validateCronExpr(cronExpr)
}

// stackArg converts the schedule's optional stack pointer into the value
// database/sql binds: nil stays SQL NULL (host-wide schedule), non-nil is
// the stack name.
func stackArg(stack *string) any {
	if stack == nil {
		return nil
	}
	return *stack
}

// findScheduleID returns the id of the schedule covering exactly the
// (host, stack-or-null) pair. The explicit IS NULL match is required
// because SQL's UNIQUE treats NULL as never-equal, so a plain unique index
// could not dedupe host-wide schedules.
func (s *Store) findScheduleID(ctx context.Context, host string, stack *string) (int64, bool, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT id FROM schedules
		 WHERE host = ? AND ((stack IS NULL AND ? IS NULL) OR stack = ?)`,
		host, stackArg(stack), stackArg(stack))
	var id int64
	switch err := row.Scan(&id); {
	case err == sql.ErrNoRows:
		return 0, false, nil
	case err != nil:
		return 0, false, fmt.Errorf("store: find schedule: %w", err)
	default:
		return id, true, nil
	}
}

// CreateSchedule inserts one backup schedule row and returns its id. The
// host name is validated against the config's host-name allowlist
// (config.ValidateHostName — one home for the rule, ADR-0012), the cron
// expression is validated with cron.ParseStandard, and a duplicate
// (host, stack-or-null) pair is rejected with an actionable error: a NULL
// stack (host-wide schedule) collides with another NULL stack, a named
// stack with the same stack on the same host. stack == nil is host-wide.
func (s *Store) CreateSchedule(ctx context.Context, host string, stack *string, cronExpr string, runOnNextStart bool) (int64, error) {
	if err := config.ValidateHostName(host); err != nil {
		return 0, fmt.Errorf("store: create schedule: %w", err)
	}
	if stack != nil && *stack == "" {
		return 0, errors.New(`store: create schedule: stack name is empty; omit the stack for a host-wide schedule, or name a stack`)
	}
	if err := validateCronExpr(cronExpr); err != nil {
		return 0, fmt.Errorf("store: create schedule: %w", err)
	}

	if dupID, dup, err := s.findScheduleID(ctx, host, stack); err != nil {
		return 0, err
	} else if dup {
		return 0, fmt.Errorf("store: %w: host %q already has a schedule covering that stack (id %d); remove it first (ctmgr schedule remove %d) or change the pair", ErrScheduleDuplicate, host, dupID, dupID)
	}

	res, err := s.db.ExecContext(ctx,
		`INSERT INTO schedules (host, stack, cron, run_on_next_start, created_at, enabled)
		 VALUES (?, ?, ?, ?, ?, 1)`,
		host, stackArg(stack), cronExpr, boolInt(runOnNextStart), time.Now().UTC().Format(time.RFC3339))
	if err != nil {
		return 0, fmt.Errorf("store: create schedule for host %q: %w", host, err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("store: create schedule for host %q: %w", host, err)
	}
	return id, nil
}

// UpdateSchedule replaces one schedule's cron expression,
// run-on-next-start flag, and enabled flag (matched by id). The new cron
// expression is validated exactly like at creation. An unknown id is an
// error wrapping ErrScheduleNotFound.
func (s *Store) UpdateSchedule(ctx context.Context, id int64, cronExpr string, runOnNextStart, enabled bool) error {
	if err := validateCronExpr(cronExpr); err != nil {
		return fmt.Errorf("store: update schedule %d: %w", id, err)
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE schedules SET cron = ?, run_on_next_start = ?, enabled = ? WHERE id = ?`,
		cronExpr, boolInt(runOnNextStart), boolInt(enabled), id)
	if err != nil {
		return fmt.Errorf("store: update schedule %d: %w", id, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("store: update schedule %d: %w", id, ErrScheduleNotFound)
	}
	return nil
}

// RemoveSchedule deletes one schedule (matched by id). An unknown id is an
// error wrapping ErrScheduleNotFound.
func (s *Store) RemoveSchedule(ctx context.Context, id int64) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM schedules WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("store: remove schedule %d: %w", id, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("store: remove schedule %d: %w", id, ErrScheduleNotFound)
	}
	return nil
}

// GetSchedule returns one schedule by id, or an error wrapping
// ErrScheduleNotFound.
func (s *Store) GetSchedule(ctx context.Context, id int64) (*Schedule, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT id, host, stack, cron, run_on_next_start, enabled, created_at, last_run_at
		 FROM schedules WHERE id = ?`, id)
	return scanSchedule(row)
}

// scanSchedule decodes one schedules row. row can be *sql.Row or
// *sql.Rows. The schema's NULL stack (host-wide schedule) becomes a nil
// Stack pointer.
func scanSchedule(row interface{ Scan(...any) error }) (*Schedule, error) {
	var (
		sc             Schedule
		stack          sql.NullString
		runNextEnabled int
		enabled        int
		created        string
		lastRun        sql.NullString
	)
	err := row.Scan(&sc.ID, &sc.Host, &stack, &sc.Cron, &runNextEnabled, &enabled, &created, &lastRun)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, fmt.Errorf("store: %w", ErrScheduleNotFound)
		}
		return nil, fmt.Errorf("store: scan schedule: %w", err)
	}
	if stack.Valid {
		v := stack.String
		sc.Stack = &v
	}
	sc.RunOnNextStart = runNextEnabled == 1
	sc.Enabled = enabled == 1
	if sc.CreatedAt, err = time.Parse(time.RFC3339, created); err != nil {
		return nil, fmt.Errorf("store: scan schedule: bad created_at %q: %w", created, err)
	}
	if lastRun.Valid {
		if sc.LastRunAt, err = time.Parse(time.RFC3339, lastRun.String); err != nil {
			return nil, fmt.Errorf("store: scan schedule: bad last_run_at %q: %w", lastRun.String, err)
		}
	}
	return &sc, nil
}

// SetScheduleLastRun stamps a schedule's durable last-run anchor (the v2
// schema's last_run_at column): the scheduler writes it after every ACTUAL
// fire — actual runs only, never a skipped firing — so a daemon that was
// down at a cron time, or a host that stayed unreachable, catches up based
// on persisted state. when is stored as RFC3339 UTC like every other
// timestamp. An unknown id is an error wrapping ErrScheduleNotFound.
func (s *Store) SetScheduleLastRun(ctx context.Context, id int64, when time.Time) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE schedules SET last_run_at = ? WHERE id = ?`,
		when.UTC().Format(time.RFC3339), id)
	if err != nil {
		return fmt.Errorf("store: set schedule %d last run: %w", id, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("store: set schedule %d last run: %w", id, ErrScheduleNotFound)
	}
	return nil
}
