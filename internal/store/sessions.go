package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"time"
)

// DefaultSessionTTL is how long a newly created session lives (ADR-0013:
// default 30 days at creation). The expiry is stamped on the row at
// creation time; later changes to this constant do not move existing
// sessions' expires_at.
const DefaultSessionTTL = 30 * 24 * time.Hour

// Session errors. Detect them with errors.Is:
//
//   - ErrSessionNotFound: no session with the given token exists (never
//     existed, or deleted — e.g. logged out).
//   - ErrSessionExpired: the session existed but its expires_at has passed.
var (
	ErrSessionNotFound = errors.New("session not found")
	ErrSessionExpired  = errors.New("session expired")
)

// Session is one authenticated browser/API session (ADR-0013). ID is the
// SHA-256 of the raw session token — the raw token is NEVER stored; it is
// shown once at creation and kept by the client (cookie or bearer header).
// IsAdmin is the owning user's admin flag, joined at resolution time so
// admin-gated handlers (schedule management, v0.3.0 review L7) never need
// a second user lookup per request.
type Session struct {
	ID        string
	UserID    int64
	IsAdmin   bool
	ExpiresAt time.Time
	CreatedAt time.Time
}

// HashToken maps a raw session token to its stored form: the SHA-256 hex
// digest. Lookups always go through the hash, so a database dump never
// yields usable tokens. Exported because the server derives the same hash
// when it deletes a session by token (logout) without reading the row first.
func HashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// NewSession creates a session for userID with the given TTL and returns
// the RAW token (base64url of 32 random bytes — shown once at creation,
// never stored) together with the stored session row. The stored ID is the
// token's SHA-256. A non-positive ttl is permitted: it produces an
// already-expired session (how tests backdate rows). Previously expired
// sessions of any user are swept opportunistically (best effort — login is
// not the place to surface cleanup errors).
func (s *Store) NewSession(ctx context.Context, userID int64, ttl time.Duration) (string, *Session, error) {
	// Opportunistic sweep of expired sessions: they are otherwise dead rows
	// until the user logs in again.
	_, _ = s.db.ExecContext(ctx, `DELETE FROM sessions WHERE expires_at < ?`,
		time.Now().UTC().Format(time.RFC3339))

	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", nil, fmt.Errorf("store: generate session token: %w", err)
	}
	token := base64.RawURLEncoding.EncodeToString(raw)

	now := time.Now().UTC()
	sess := &Session{
		ID:        HashToken(token),
		UserID:    userID,
		ExpiresAt: now.Add(ttl),
		CreatedAt: now,
	}
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO sessions (id, user_id, expires_at, created_at) VALUES (?, ?, ?, ?)`,
		sess.ID, sess.UserID, sess.ExpiresAt.Format(time.RFC3339), sess.CreatedAt.Format(time.RFC3339)); err != nil {
		return "", nil, fmt.Errorf("store: create session for user %d: %w", userID, err)
	}
	return token, sess, nil
}

// SessionFromToken resolves a raw session token to its session row. An
// unknown token is ErrSessionNotFound; a known-but-expired one is
// ErrSessionExpired (and the dead row is deleted, best effort, so expired
// tokens stop matching immediately on every later lookup). The users join
// carries the owner's admin flag onto the resolved session; a user deleted
// between session creation and resolution cascades the sessions row away
// (the schema's ON DELETE CASCADE), so the join never resolves an orphan.
func (s *Store) SessionFromToken(ctx context.Context, token string) (*Session, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT s.id, s.user_id, s.expires_at, s.created_at, u.is_admin
		 FROM sessions s JOIN users u ON u.id = s.user_id
		 WHERE s.id = ?`,
		HashToken(token))
	sess, err := scanSession(row)
	if err != nil {
		return nil, err
	}
	if time.Now().UTC().After(sess.ExpiresAt) {
		_, _ = s.db.ExecContext(ctx, `DELETE FROM sessions WHERE id = ?`, sess.ID)
		return nil, fmt.Errorf("store: %w", ErrSessionExpired)
	}
	return sess, nil
}

// DeleteSession removes the session for the given raw token. Deleting an
// unknown token is a no-op (idempotent logout), not an error.
func (s *Store) DeleteSession(ctx context.Context, token string) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE id = ?`, HashToken(token)); err != nil {
		return fmt.Errorf("store: delete session: %w", err)
	}
	return nil
}

// scanSession decodes one sessions row. row can be *sql.Row or *sql.Rows.
func scanSession(row interface{ Scan(...any) error }) (*Session, error) {
	var (
		sess      Session
		expiresAt string
		createdAt string
		isAdmin   int
	)
	err := row.Scan(&sess.ID, &sess.UserID, &expiresAt, &createdAt, &isAdmin)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, fmt.Errorf("store: %w", ErrSessionNotFound)
		}
		return nil, fmt.Errorf("store: scan session: %w", err)
	}
	sess.IsAdmin = isAdmin == 1
	if sess.ExpiresAt, err = time.Parse(time.RFC3339, expiresAt); err != nil {
		return nil, fmt.Errorf("store: scan session: bad expires_at %q: %w", expiresAt, err)
	}
	if sess.CreatedAt, err = time.Parse(time.RFC3339, createdAt); err != nil {
		return nil, fmt.Errorf("store: scan session: bad created_at %q: %w", createdAt, err)
	}
	return &sess, nil
}
