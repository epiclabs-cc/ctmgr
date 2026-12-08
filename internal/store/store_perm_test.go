package store

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// store_perm_test.go pins the file-permission posture (review M2): the
// SQLite database holds password hashes and session tokens, so Open pins
// it to owner-only (0600) regardless of the umask — including a
// pre-existing file in a lax (0755) directory — and best-effort tightens
// the -wal/-shm sidecars while they exist.

// TestOpenPinsFilePermissions opens a database inside a deliberately lax
// directory (created 0755 — Open's MkdirAll must not "fix" it, the file
// mode is what matters), writes through the handle, and asserts every file
// SQLite has on disk at that moment is 0600.
func TestOpenPinsFilePermissions(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "lax")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "ctmgr.db")

	s, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = s.Close() }()

	// A write so the WAL sidecars exist while the handle is open (SQLite
	// creates -wal/-shm lazily, on the first transaction).
	if _, err := s.CreateUser(context.Background(), "admin", "longenough", true); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	fi, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	if got := fi.Mode().Perm(); got != 0o600 {
		t.Errorf("%s mode = %o, want 600 (owner-only, umask-independent)", path, got)
	}
	for _, side := range []string{path + "-wal", path + "-shm"} {
		fi, err := os.Stat(side)
		if err != nil {
			t.Fatalf("stat %s: %v (the sidecars must exist while the store is open)", side, err)
		}
		if got := fi.Mode().Perm(); got != 0o600 {
			t.Errorf("%s mode = %o, want 600 (best-effort chmod applied)", side, got)
		}
	}
}

// TestOpenFreshDirPermissions pins the fresh-directory path unchanged: Open
// still creates a missing parent at 0700 (MkdirAll's own mode — the file
// chmod is the umask-independent backstop, not a replacement for the
// private directory), and the database inside is 0600.
func TestOpenFreshDirPermissions(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "fresh", "nested")
	path := filepath.Join(dir, "ctmgr.db")

	s, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = s.Close() }()

	fi, err := os.Stat(dir)
	if err != nil {
		t.Fatalf("stat %s: %v", dir, err)
	}
	if got := fi.Mode().Perm(); got != 0o700 {
		t.Errorf("created directory mode = %o, want 700 (the 0700 MkdirAll behaviour is unchanged)", got)
	}
	fi, err = os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	if got := fi.Mode().Perm(); got != 0o600 {
		t.Errorf("%s mode = %o, want 600", path, got)
	}
}
