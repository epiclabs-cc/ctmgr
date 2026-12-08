// Package store is ctmgr's persistent state (ADR-0013): an embedded
// SQLite database holding the daemon's tables — users, sessions, backup
// and upgrade history, rollback generations, and schedules. The driver is
// modernc.org/sqlite, the pure-Go SQLite (no CGO), so the CGO_ENABLED=0
// static builds and the musl/Alpine container compatibility are preserved
// (mattn/go-sqlite3 would break both — see ADR-0013's storage decision).
//
// All times are UTC; every call takes a context.
package store

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"

	_ "modernc.org/sqlite" // registers the "sqlite" database/sql driver
)

// Store is an open handle to ctmgr's SQLite database. Safe for concurrent
// use through database/sql's pool (the busy-timeout pragma serializes
// writers).
type Store struct {
	db *sql.DB
}

// Open opens (creating if absent) the SQLite database at path, applies the
// connection pragmas, and runs any pending schema migrations. The parent
// directory is created if missing (mode 0700 — the DB holds password
// hashes, so it must not be group/world-readable).
func Open(path string) (*Store, error) {
	if dir := filepath.Dir(path); dir != "" {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return nil, fmt.Errorf("store: create %s: %w", dir, err)
		}
	}
	// busy_timeout: concurrent writers (CLI + daemon) wait instead of
	// failing immediately. journal_mode WAL: readers do not block the
	// writer. foreign_keys: sessions/rows keep their referential integrity.
	// All are per-connection, so they belong in the DSN.
	db, err := sql.Open("sqlite", fmt.Sprintf("file:%s?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)", path))
	if err != nil {
		return nil, fmt.Errorf("store: open %s: %w", path, err)
	}
	s := &Store{db: db}
	if err := s.migrate(context.Background()); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("store: migrate %s: %w", path, err)
	}
	return s, nil
}

// Close closes the database.
func (s *Store) Close() error {
	return s.db.Close()
}
