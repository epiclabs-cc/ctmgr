package store

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// newTestUser creates a throwaway user for session tests.
func newTestUser(t *testing.T, s *Store, username string) *User {
	t.Helper()
	u, err := s.CreateUser(context.Background(), username, "longenough", true)
	if err != nil {
		t.Fatalf("CreateUser(%s): %v", username, err)
	}
	return u
}

func TestNewSessionRoundTrip(t *testing.T) {
	s := openTemp(t)
	ctx := context.Background()
	u := newTestUser(t, s, "admin")

	token, sess, err := s.NewSession(ctx, u.ID, time.Hour)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	if token == "" {
		t.Fatal("NewSession returned an empty raw token")
	}
	if sess.UserID != u.ID {
		t.Errorf("session user_id = %d, want %d", sess.UserID, u.ID)
	}
	// The raw token is never stored: only its SHA-256 is.
	if sess.ID != HashToken(token) {
		t.Errorf("stored ID is not the token's hash: %q vs hash %q", sess.ID, HashToken(token))
	}
	if strings.Contains(someSessionID(s, t), token) {
		t.Error("raw token found in the sessions table (it must never be stored)")
	}
	if want := sess.CreatedAt.Add(time.Hour); !sess.ExpiresAt.Equal(want) {
		t.Errorf("expires_at = %v, want created_at+1h (%v)", sess.ExpiresAt, want)
	}

	got, err := s.SessionFromToken(ctx, token)
	if err != nil {
		t.Fatalf("SessionFromToken: %v", err)
	}
	if got.ID != sess.ID || got.UserID != sess.UserID {
		t.Errorf("SessionFromToken = %+v, want %+v", got, sess)
	}
}

// someSessionID returns any stored session ID (empty when none).
func someSessionID(s *Store, t *testing.T) string {
	t.Helper()
	var id string
	if err := s.db.QueryRow(`SELECT id FROM sessions LIMIT 1`).Scan(&id); err != nil {
		return ""
	}
	return id
}

func TestSessionFromTokenUnknownToken(t *testing.T) {
	s := openTemp(t)
	_, err := s.SessionFromToken(context.Background(), "not-a-real-token")
	if !errors.Is(err, ErrSessionNotFound) {
		t.Errorf("SessionFromToken(unknown) = %v, want ErrSessionNotFound", err)
	}
}

func TestSessionFromTokenExpiredSwept(t *testing.T) {
	s := openTemp(t)
	ctx := context.Background()
	u := newTestUser(t, s, "admin")

	// Backdating: a negative TTL produces an already-expired row.
	token, sess, err := s.NewSession(ctx, u.ID, -time.Hour)
	if err != nil {
		t.Fatalf("NewSession (negative ttl): %v", err)
	}
	if !sess.ExpiresAt.Before(time.Now()) {
		t.Fatalf("expires_at %v is not in the past", sess.ExpiresAt)
	}

	_, err = s.SessionFromToken(ctx, token)
	if !errors.Is(err, ErrSessionExpired) {
		t.Errorf("SessionFromToken(expired) = %v, want ErrSessionExpired", err)
	}

	// The dead row is swept on the failed lookup: a second attempt reports
	// not-found, not expired.
	_, err = s.SessionFromToken(ctx, token)
	if !errors.Is(err, ErrSessionNotFound) {
		t.Errorf("second SessionFromToken = %v, want ErrSessionNotFound (row swept)", err)
	}
}

func TestSessionFromTokenCarriesIsAdmin(t *testing.T) {
	// The users JOIN must carry the owner's admin flag onto the resolved
	// session (the admin gate, review L7, reads sess.IsAdmin — it must
	// never need a second user lookup).
	s := openTemp(t)
	ctx := context.Background()
	admin, err := s.CreateUser(ctx, "admin", "longenough", true)
	if err != nil {
		t.Fatalf("CreateUser(admin): %v", err)
	}
	viewer, err := s.CreateUser(ctx, "viewer", "longenough", false)
	if err != nil {
		t.Fatalf("CreateUser(viewer): %v", err)
	}

	tokA, _, err := s.NewSession(ctx, admin.ID, time.Hour)
	if err != nil {
		t.Fatalf("NewSession(admin): %v", err)
	}
	tokV, _, err := s.NewSession(ctx, viewer.ID, time.Hour)
	if err != nil {
		t.Fatalf("NewSession(viewer): %v", err)
	}

	sessA, err := s.SessionFromToken(ctx, tokA)
	if err != nil {
		t.Fatalf("SessionFromToken(admin): %v", err)
	}
	if !sessA.IsAdmin {
		t.Errorf("admin's session IsAdmin = false, want true")
	}
	if sessA.UserID != admin.ID {
		t.Errorf("session UserID = %d, want %d", sessA.UserID, admin.ID)
	}

	sessV, err := s.SessionFromToken(ctx, tokV)
	if err != nil {
		t.Fatalf("SessionFromToken(viewer): %v", err)
	}
	if sessV.IsAdmin {
		t.Errorf("viewer's session IsAdmin = true, want false")
	}
	if sessV.UserID != viewer.ID {
		t.Errorf("session UserID = %d, want %d", sessV.UserID, viewer.ID)
	}
}

func TestDeleteSession(t *testing.T) {
	s := openTemp(t)
	ctx := context.Background()
	u := newTestUser(t, s, "admin")

	token, _, err := s.NewSession(ctx, u.ID, time.Hour)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	if err := s.DeleteSession(ctx, token); err != nil {
		t.Fatalf("DeleteSession: %v", err)
	}
	if _, err := s.SessionFromToken(ctx, token); !errors.Is(err, ErrSessionNotFound) {
		t.Errorf("SessionFromToken after delete = %v, want ErrSessionNotFound", err)
	}
	// Idempotent: deleting an unknown token is a no-op, not an error.
	if err := s.DeleteSession(ctx, token); err != nil {
		t.Errorf("DeleteSession(unknown) = %v, want nil (idempotent logout)", err)
	}
}

func TestNewSessionSweepsOtherExpiredRows(t *testing.T) {
	s := openTemp(t)
	ctx := context.Background()
	u := newTestUser(t, s, "admin")

	stale, _, err := s.NewSession(ctx, u.ID, -time.Minute)
	if err != nil {
		t.Fatalf("NewSession (stale): %v", err)
	}
	if _, _, err = s.NewSession(ctx, u.ID, time.Hour); err != nil {
		t.Fatalf("NewSession (fresh): %v", err)
	}
	// The stale row is gone (swept by the fresh creation); a direct lookup
	// of its hash finds nothing.
	if err := s.db.QueryRow(`SELECT id FROM sessions WHERE id = ?`, HashToken(stale)).Scan(new(any)); err == nil {
		t.Error("expired session row survived a later NewSession sweep")
	}
}

func TestSessionsCascadeOnUserDelete(t *testing.T) {
	s := openTemp(t)
	ctx := context.Background()
	u := newTestUser(t, s, "admin")
	if _, _, err := s.NewSession(ctx, u.ID, time.Hour); err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	// RemoveUser on the last admin is refused, so create a second admin to
	// make the delete legal.
	second := newTestUser(t, s, "second")
	if err := s.RemoveUser(ctx, "admin"); err != nil {
		t.Fatalf("RemoveUser: %v", err)
	}
	var n int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM sessions`).Scan(&n); err != nil {
		t.Fatalf("count sessions: %v", err)
	}
	_ = second
	if n != 0 {
		t.Errorf("sessions for the removed user survived the ON DELETE CASCADE (n=%d)", n)
	}
}

func TestHistoryListsEmpty(t *testing.T) {
	s := openTemp(t)
	ctx := context.Background()
	// Fresh database: every history/schedule list is an empty slice, not an
	// error — the API surfaces [] not null.
	if runs, err := s.ListBackupRuns(ctx); err != nil || len(runs) != 0 {
		t.Errorf("ListBackupRuns = %v, %v; want empty, nil", runs, err)
	}
	if runs, err := s.ListUpgradeRuns(ctx); err != nil || len(runs) != 0 {
		t.Errorf("ListUpgradeRuns = %v, %v; want empty, nil", runs, err)
	}
	if scs, err := s.ListSchedules(ctx); err != nil || len(scs) != 0 {
		t.Errorf("ListSchedules = %v, %v; want empty, nil", scs, err)
	}
}

func TestHistoryRoundTrip(t *testing.T) {
	// The read paths must read what a future writer will write: a raw-row
	// insert (the write wiring lands with scheduling) round-trips through
	// the list methods with types and NULL-stack semantics intact.
	s := openTemp(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second).Format(time.RFC3339)
	if _, err := s.db.Exec(`INSERT INTO backup_runs (host, stack, tarball_path, outcome, detail, started_at, finished_at)
		VALUES ('h', 'web', '/tmp/web.tar.gz', 'ok', '', ?, ?)`, now, now); err != nil {
		t.Fatalf("seed backup_runs: %v", err)
	}
	if _, err := s.db.Exec(`INSERT INTO upgrade_runs (host, stack, vars_json, from_json, to_json, outcome, detail, started_at, finished_at)
		VALUES ('h', 'web', '{}', '{}', '{}', 'ok', '', ?, ?)`, now, now); err != nil {
		t.Fatalf("seed upgrade_runs: %v", err)
	}
	if _, err := s.db.Exec(`INSERT INTO schedules (host, stack, cron, run_on_next_start, created_at, enabled)
		VALUES ('h', NULL, '0 3 * * *', 1, ?, 0)`, now); err != nil {
		t.Fatalf("seed schedules: %v", err)
	}

	backups, err := s.ListBackupRuns(ctx)
	if err != nil || len(backups) != 1 {
		t.Fatalf("ListBackupRuns = %v, %v; want 1 row", backups, err)
	}
	if backups[0].Host != "h" || backups[0].Stack != "web" || backups[0].Outcome != "ok" {
		t.Errorf("backup run row = %+v", backups[0])
	}
	upgrades, err := s.ListUpgradeRuns(ctx)
	if err != nil || len(upgrades) != 1 {
		t.Fatalf("ListUpgradeRuns = %v, %v; want 1 row", upgrades, err)
	}
	if upgrades[0].ToJSON != "{}" || upgrades[0].Outcome != "ok" {
		t.Errorf("upgrade run row = %+v", upgrades[0])
	}
	scheds, err := s.ListSchedules(ctx)
	if err != nil || len(scheds) != 1 {
		t.Fatalf("ListSchedules = %v, %v; want 1 row", scheds, err)
	}
	sc := scheds[0]
	if sc.Stack != nil {
		t.Errorf("host-wide schedule stack = %v, want nil (NULL)", *sc.Stack)
	}
	if sc.Cron != "0 3 * * *" || !sc.RunOnNextStart || sc.Enabled {
		t.Errorf("schedule row = %+v", sc)
	}
}
