package store

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// openTemp opens a fresh database file in a per-test temp directory.
func openTemp(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "ctmgr.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestMigrationsAppliedOnOpen(t *testing.T) {
	s := openTemp(t)
	v, err := s.migrationsApplied(context.Background())
	if err != nil {
		t.Fatalf("migrationsApplied: %v", err)
	}
	if v != schemaVersion {
		t.Errorf("schema version = %d, want %d", v, schemaVersion)
	}
}

func TestMigrationIdempotence(t *testing.T) {
	// Opening the same file twice must leave the schema at exactly one
	// applied migration set — not duplicate tables, not a version bump.
	path := filepath.Join(t.TempDir(), "ctmgr.db")
	s1, err := Open(path)
	if err != nil {
		t.Fatalf("Open (first): %v", err)
	}
	if _, err := s1.CreateUser(context.Background(), "admin", "longenough", true); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	if err := s1.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	s2, err := Open(path)
	if err != nil {
		t.Fatalf("Open (second): %v", err)
	}
	defer func() { _ = s2.Close() }()

	ctx := context.Background()
	v, err := s2.migrationsApplied(ctx)
	if err != nil {
		t.Fatalf("migrationsApplied: %v", err)
	}
	if v != schemaVersion {
		t.Errorf("schema version after reopen = %d, want %d", v, schemaVersion)
	}
	// The data survived, and the tables exist exactly once (a second CREATE
	// TABLE would have failed the migration inside the transaction).
	n, err := s2.CountUsers(ctx)
	if err != nil {
		t.Fatalf("CountUsers: %v", err)
	}
	if n != 1 {
		t.Errorf("CountUsers after reopen = %d, want 1", n)
	}
}

func TestUserLifecycle(t *testing.T) {
	ctx := context.Background()
	s := openTemp(t)

	u, err := s.CreateUser(ctx, "Alice", "longenough", true)
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	if u.Username != "alice" {
		t.Errorf("username = %q, want case-normalized %q", u.Username, "alice")
	}
	if !u.IsAdmin {
		t.Error("IsAdmin = false, want true")
	}
	if u.CreatedAt.Location() != time.UTC {
		t.Errorf("CreatedAt location = %v, want UTC", u.CreatedAt.Location())
	}
	if !strings.HasPrefix(u.PasswordHash, "argon2id$v=19$") {
		t.Errorf("PasswordHash = %q, want an argon2id PHC string", u.PasswordHash)
	}

	// The hash verifies, and a wrong password does not.
	ok, err := VerifyPasswordHash(u.PasswordHash, "longenough")
	if err != nil || !ok {
		t.Errorf("VerifyPasswordHash(correct) = %v, %v; want true, nil", ok, err)
	}
	ok, err = VerifyPasswordHash(u.PasswordHash, "wrongpass")
	if err != nil {
		t.Fatalf("VerifyPasswordHash(wrong): %v", err)
	}
	if ok {
		t.Error("VerifyPasswordHash(wrong) = true, want false")
	}

	// GetUserByUsername is case-insensitive.
	got, err := s.GetUserByUsername(ctx, "ALICE")
	if err != nil {
		t.Fatalf("GetUserByUsername: %v", err)
	}
	if got.ID != u.ID || got.Username != "alice" {
		t.Errorf("GetUserByUsername = %+v, want the stored user", got)
	}

	// ListUsers shows the user.
	users, err := s.ListUsers(ctx)
	if err != nil {
		t.Fatalf("ListUsers: %v", err)
	}
	if len(users) != 1 || users[0].Username != "alice" {
		t.Errorf("ListUsers = %+v, want [alice]", users)
	}

	// RemoveUser removes them, and then every read agrees they are gone.
	// alice is admin, so a second admin is created first — the last-admin
	// protection (covered on its own below) must not be what stops this.
	if _, err := s.CreateUser(ctx, "helper", "longenough", true); err != nil {
		t.Fatalf("CreateUser(helper): %v", err)
	}
	if err := s.RemoveUser(ctx, "Alice"); err != nil {
		t.Fatalf("RemoveUser: %v", err)
	}
	if _, err := s.GetUserByUsername(ctx, "alice"); !errors.Is(err, ErrUserNotFound) {
		t.Errorf("GetUserByUsername after remove: %v, want ErrUserNotFound", err)
	}
	n, err := s.CountUsers(ctx)
	if err != nil {
		t.Fatalf("CountUsers: %v", err)
	}
	if n != 1 {
		t.Errorf("CountUsers = %d, want 1 (helper remains)", n)
	}
}

func TestCreateUserMultipleAndOrdering(t *testing.T) {
	ctx := context.Background()
	s := openTemp(t)
	for _, name := range []string{"zeta", "alpha", "mid"} {
		if _, err := s.CreateUser(ctx, name, "longenough", false); err != nil {
			t.Fatalf("CreateUser(%s): %v", name, err)
		}
	}
	users, err := s.ListUsers(ctx)
	if err != nil {
		t.Fatalf("ListUsers: %v", err)
	}
	var names []string
	for _, u := range users {
		names = append(names, u.Username)
	}
	want := "alpha mid zeta"
	if got := strings.Join(names, " "); got != want {
		t.Errorf("ListUsers order = %q, want %q (ordered by username)", got, want)
	}
}

func TestRemoveLastAdminRefused(t *testing.T) {
	ctx := context.Background()
	s := openTemp(t)
	if _, err := s.CreateUser(ctx, "boss", "longenough", true); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	err := s.RemoveUser(ctx, "boss")
	if err == nil {
		t.Fatal("RemoveUser(last admin): want an error, got none")
	}
	if !strings.Contains(err.Error(), "last admin") {
		t.Errorf("RemoveUser(last admin) error = %v, want it to mention the last admin", err)
	}
	// The refusal actually kept the user.
	if _, err := s.GetUserByUsername(ctx, "boss"); err != nil {
		t.Errorf("GetUserByUsername after refused remove: %v, want the user to remain", err)
	}
}

func TestRemoveNonLastAdminAllowed(t *testing.T) {
	ctx := context.Background()
	s := openTemp(t)
	if _, err := s.CreateUser(ctx, "boss", "longenough", true); err != nil {
		t.Fatalf("CreateUser(boss): %v", err)
	}
	if _, err := s.CreateUser(ctx, "deputy", "longenough", true); err != nil {
		t.Fatalf("CreateUser(deputy): %v", err)
	}
	if err := s.RemoveUser(ctx, "boss"); err != nil {
		t.Fatalf("RemoveUser(one of two admins): %v", err)
	}
	n, err := s.CountAdmins(ctx)
	if err != nil {
		t.Fatalf("CountAdmins: %v", err)
	}
	if n != 1 {
		t.Errorf("CountAdmins = %d, want 1", n)
	}
}

func TestRemoveUnknownUser(t *testing.T) {
	s := openTemp(t)
	err := s.RemoveUser(context.Background(), "nobody")
	if !errors.Is(err, ErrUserNotFound) {
		t.Errorf("RemoveUser(unknown) = %v, want ErrUserNotFound", err)
	}
}

func TestCreateUserDuplicate(t *testing.T) {
	ctx := context.Background()
	s := openTemp(t)
	if _, err := s.CreateUser(ctx, "dup", "longenough", false); err != nil {
		t.Fatalf("CreateUser(first): %v", err)
	}
	// Same name, different case: normalization makes it a duplicate.
	_, err := s.CreateUser(ctx, "DUP", "longenough", false)
	if err == nil {
		t.Fatal("CreateUser(duplicate): want an error, got none")
	}
	if !strings.Contains(err.Error(), "already taken") {
		t.Errorf("CreateUser(duplicate) error = %v, want it to name the conflict", err)
	}
}

func TestCreateUserCharsetRejected(t *testing.T) {
	for _, name := range []string{
		"",          // empty
		"1abc",      // must start with a letter
		"-abc",      // must start with a letter
		"has space", // space
		"UPPEROK",   // becomes uppercase again? no: normalized — covered by the lifecycle test; this one stays uppercase-invalid? see below
		"dot.name",  // dot
		"aVeryLongUsernameThatIsWayOverThirtyTwoChars", // too long
	} {
		if strings.ToLower(name) == "upperok" {
			continue // normalization makes this valid — asserted separately below
		}
		s := openTemp(t)
		_, err := s.CreateUser(context.Background(), name, "longenough", false)
		if err == nil {
			t.Errorf("CreateUser(%q): want a rejection, got none", name)
		}
	}
	// Case folding can rescue an otherwise-uppercase name.
	s := openTemp(t)
	if _, err := s.CreateUser(context.Background(), "UpperOK", "longenough", false); err != nil {
		t.Errorf("CreateUser(%q): %v; want the normalized name accepted", "UpperOK", err)
	}
}

func TestCreateUserShortPasswordRejected(t *testing.T) {
	s := openTemp(t)
	for _, pw := range []string{"", "short", "1234567"} {
		_, err := s.CreateUser(context.Background(), "someone", pw, false)
		if err == nil {
			t.Errorf("CreateUser(password %q): want a rejection, got none", pw)
		}
	}
}

func TestPasswordHashUniquePerUser(t *testing.T) {
	// Two identical passwords must hash differently (random salts) — the
	// salt is per-user.
	ctx := context.Background()
	s := openTemp(t)
	u1, err := s.CreateUser(ctx, "one", "samepassword", false)
	if err != nil {
		t.Fatalf("CreateUser(one): %v", err)
	}
	u2, err := s.CreateUser(ctx, "two", "samepassword", false)
	if err != nil {
		t.Fatalf("CreateUser(two): %v", err)
	}
	if u1.PasswordHash == u2.PasswordHash {
		t.Error("identical passwords produced identical hashes; want per-user salts")
	}
}

func TestVerifyPasswordHashMalformed(t *testing.T) {
	for _, hash := range []string{"", "plaintext", "argon2id$v=19$nope", "bcrypt$xyz"} {
		if _, err := VerifyPasswordHash(hash, "whatever"); err == nil {
			t.Errorf("VerifyPasswordHash(%q): want an error, got none", hash)
		}
	}
}

func TestDummyPasswordHash(t *testing.T) {
	// The dummy hash (review L2) must be a WELL-FORMED PHC string with the
	// standard parameter set — the same cost profile as a real verify — so
	// the unknown-username login branch pays the same KDF work.
	h1, err := DummyPasswordHash()
	if err != nil {
		t.Fatalf("DummyPasswordHash: %v", err)
	}
	const wantPrefix = "argon2id$v=19$m=65536,t=1,p=1$"
	if !strings.HasPrefix(h1, wantPrefix) {
		t.Fatalf("hash = %q, want the standard-parameter %q… prefix", h1, wantPrefix)
	}
	parts := strings.Split(h1, "$")
	if len(parts) != 5 {
		t.Fatalf("hash has %d $-parts, want the 5-part PHC form", len(parts))
	}

	// A submission can never match (the hashed password is random), and
	// verifying does not error.
	ok, err := VerifyPasswordHash(h1, "an-attacker-guess")
	if err != nil {
		t.Errorf("VerifyPasswordHash(dummy, guess) error = %v, want nil", err)
	}
	if ok {
		t.Error("VerifyPasswordHash(dummy, guess) = true, want false")
	}

	// Two calls carry distinct salts (fresh randomness per call).
	h2, err := DummyPasswordHash()
	if err != nil {
		t.Fatalf("DummyPasswordHash (second): %v", err)
	}
	if h1 == h2 {
		t.Error("two DummyPasswordHash calls produced the identical string")
	}
	if parts[3] == strings.Split(h2, "$")[3] {
		t.Errorf("two calls produced the same salt %q", parts[3])
	}
}

func TestStoreAllTablesExist(t *testing.T) {
	// The v1 schema's non-user tables must be creatable AND insertable —
	// prove the columns are usable end-to-end, not just declared.
	ctx := context.Background()
	s := openTemp(t)
	// sessions.user_id references users, and foreign keys are enforced, so
	// a real user backs the session probe.
	u, err := s.CreateUser(ctx, "someone", "longenough", false)
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}

	now := time.Now().UTC().Format(time.RFC3339)
	type probe struct {
		query string
		args  []any
	}
	probes := []probe{
		{`INSERT INTO sessions (id, user_id, expires_at, created_at) VALUES (?, ?, ?, ?)`, []any{"h", u.ID, now, now}},
		{`INSERT INTO backup_runs (host, stack, tarball_path, outcome, detail, started_at, finished_at) VALUES (?, ?, ?, ?, ?, ?, ?)`, []any{"ct", "web", "/backups/x.tar.gz", "ok", "", now, now}},
		{`INSERT INTO upgrade_runs (host, stack, vars_json, from_json, to_json, outcome, detail, started_at, finished_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`, []any{"ct", "web", "{}", "{}", "{}", "ok", "", now, now}},
		{`INSERT INTO rollback_generations (host, stack, env_content, created_at, consumed_at) VALUES (?, ?, ?, ?, NULL)`, []any{"ct", "web", "IMG_TAG=1", now}},
		{`INSERT INTO schedules (host, stack, cron, run_on_next_start, created_at, enabled) VALUES (?, NULL, ?, 0, ?, 1)`, []any{"ct", "@daily", now}},
	}
	for _, p := range probes {
		if _, err := s.db.ExecContext(ctx, p.query, p.args...); err != nil {
			t.Errorf("probe %q: %v", p.query, err)
		}
	}
	// Foreign keys are on: a session referencing a missing user must fail.
	s2 := openTemp(t)
	if _, err := s2.db.ExecContext(ctx, `INSERT INTO sessions (id, user_id, expires_at, created_at) VALUES (?, ?, ?, ?)`, []any{"h", 99, now, now}); err == nil {
		t.Error("INSERT INTO sessions with missing user_id: want a foreign-key error, got none")
	}
}
