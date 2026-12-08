package store

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// schemaVersion is the schema version this binary migrates the database TO.
// Migrations are applied in order inside transactions and recorded in
// schema_migrations, so Open is idempotent: an already-migrated database is
// recognized and left alone.
const schemaVersion = 2

// migrations[i] upgrades a schema_version == i database to i+1.
var migrations = []string{
	// v1 (ADR-0013): the daemon's foundational tables. Config and secrets
	// stay file-based; the DB is operational state and history only.
	//
	// Timestamps are RFC3339 strings in UTC. consumed_at on
	// rollback_generations is NULL until the generation is consumed
	// (multi-generation rollback, ADR-0005's sidecar design extended).
	`CREATE TABLE users (
		id            INTEGER PRIMARY KEY AUTOINCREMENT,
		username      TEXT    NOT NULL UNIQUE,
		password_hash TEXT    NOT NULL,
		is_admin      INTEGER NOT NULL DEFAULT 0,
		created_at    TEXT    NOT NULL
	);
	CREATE TABLE sessions (
		id         TEXT    PRIMARY KEY, -- SHA-256 of the session token; the raw token is never stored
		user_id    INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		expires_at TEXT    NOT NULL,
		created_at TEXT    NOT NULL
	);
	CREATE INDEX idx_sessions_user ON sessions(user_id);
	CREATE TABLE backup_runs (
		id           INTEGER PRIMARY KEY AUTOINCREMENT,
		host         TEXT    NOT NULL,
		stack        TEXT    NOT NULL,
		tarball_path TEXT    NOT NULL,
		outcome      TEXT    NOT NULL,
		detail       TEXT    NOT NULL DEFAULT '',
		started_at   TEXT    NOT NULL,
		finished_at  TEXT    NOT NULL
	);
	CREATE INDEX idx_backup_runs_host_stack ON backup_runs(host, stack);
	CREATE TABLE upgrade_runs (
		id          INTEGER PRIMARY KEY AUTOINCREMENT,
		host        TEXT    NOT NULL,
		stack       TEXT    NOT NULL,
		vars_json   TEXT    NOT NULL,
		from_json   TEXT    NOT NULL,
		to_json     TEXT    NOT NULL,
		outcome     TEXT    NOT NULL,
		detail      TEXT    NOT NULL DEFAULT '',
		started_at  TEXT    NOT NULL,
		finished_at TEXT    NOT NULL
	);
	CREATE INDEX idx_upgrade_runs_host_stack ON upgrade_runs(host, stack);
	CREATE TABLE rollback_generations (
		id          INTEGER PRIMARY KEY AUTOINCREMENT,
		host        TEXT    NOT NULL,
		stack       TEXT    NOT NULL,
		env_content TEXT    NOT NULL,
		created_at  TEXT    NOT NULL,
		consumed_at TEXT -- NULL until consumed
	);
	CREATE INDEX idx_rollback_generations_host_stack ON rollback_generations(host, stack);
	CREATE TABLE schedules (
		id                INTEGER PRIMARY KEY AUTOINCREMENT,
		host              TEXT    NOT NULL,
		stack             TEXT, -- NULL = host-wide schedule
		cron              TEXT    NOT NULL,
		run_on_next_start INTEGER NOT NULL DEFAULT 0,
		created_at        TEXT    NOT NULL,
		enabled           INTEGER NOT NULL DEFAULT 1
	);
	CREATE INDEX idx_schedules_host ON schedules(host);`,
	// v2 (ADR-0013, pass 4b): the scheduler's durable last-run anchor. The
	// daemon records when a schedule LAST actually fired, so a daemon that
	// was down at a cron time catches up (or, for an hourly cron, does not
	// re-fire on every tick after a failure) based on persisted state, not
	// on the current process's memory. NULL until the first run; the
	// scheduler treats NULL as "anchor at daemon start".
	`ALTER TABLE schedules ADD COLUMN last_run_at TEXT NULL;`,
}

// migrate creates the schema_migrations bookkeeping table and applies every
// pending migration in a transaction each, recording the version as it
// goes. It is a no-op on an up-to-date database.
func (s *Store) migrate(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version    INTEGER PRIMARY KEY,
		applied_at TEXT NOT NULL
	)`); err != nil {
		return fmt.Errorf("create schema_migrations: %w", err)
	}

	var current int
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(version), 0) FROM schema_migrations`).Scan(&current)
	if err != nil {
		return fmt.Errorf("read schema version: %w", err)
	}

	for v := current; v < schemaVersion; v++ {
		if v < 0 || v >= len(migrations) {
			return fmt.Errorf("no migration for schema version %d (current version %d)", v, current)
		}
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return fmt.Errorf("begin migration %d: %w", v+1, err)
		}
		if _, err := tx.ExecContext(ctx, migrations[v]); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("apply migration to version %d: %w", v+1, err)
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO schema_migrations (version, applied_at) VALUES (?, ?)`,
			v+1, time.Now().UTC().Format(time.RFC3339)); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("record migration version %d: %w", v+1, err)
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("commit migration version %d: %w", v+1, err)
		}
	}
	return nil
}

// migrationsApplied reports the schema version the database currently sits
// at (0 for a fresh database whose bookkeeping table exists but is empty).
// Used by tests to prove migration idempotence.
func (s *Store) migrationsApplied(ctx context.Context) (int, error) {
	var current int
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(version), 0) FROM schema_migrations`).Scan(&current)
	if err != nil {
		if err == sql.ErrNoRows {
			return 0, nil
		}
		return 0, err
	}
	return current, nil
}
