package store

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/crypto/argon2"
)

// ErrUserNotFound is returned when no user with the given username exists.
// Detect it with errors.Is.
var ErrUserNotFound = errors.New("user not found")

// usernameRe is the username allowlist (ADR-0013): lowercase first letter,
// then lowercase letters/digits/underscore/dash, 1–32 characters. Usernames
// are case-insensitively normalized to lowercase BEFORE validation, so
// "Admin" is stored as "admin".
var usernameRe = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)

// MinPasswordLength is the minimum accepted password length (characters).
const MinPasswordLength = 8

// argon2id parameters (PHC string carries them, so historical hashes stay
// verifiable if the defaults ever move): 64 MiB of memory, time cost 1,
// one thread — chosen so a hash/verify costs well under 100 ms on the
// small hosts ctmgr runs on while remaining a real KDF cost.
const (
	argon2Memory  = 64 * 1024 // KiB
	argon2Time    = 1
	argon2Threads = 1
	argon2KeyLen  = 32
	argon2SaltLen = 16
)

// User is one ctmgr dashboard user (ADR-0013).
type User struct {
	ID           int64
	Username     string
	PasswordHash string // argon2id PHC string; never the plaintext
	IsAdmin      bool
	CreatedAt    time.Time
}

// normalizeUsername case-folds a username to its stored form (lowercase).
func normalizeUsername(username string) string {
	return strings.ToLower(username)
}

// validateUsername reports whether username matches the allowlist. The
// caller normalizes case first.
func validateUsername(username string) error {
	if !usernameRe.MatchString(username) {
		return fmt.Errorf("invalid username %q: usernames are 1–32 characters: a lowercase letter first, then lowercase letters, digits, underscore, or dash", username)
	}
	return nil
}

// validatePassword reports whether the password meets the minimum length
// (counted in characters, so multi-byte input is measured fairly).
func validatePassword(password string) error {
	if utf8.RuneCountInString(password) < MinPasswordLength {
		return fmt.Errorf("password is too short: use at least %d characters", MinPasswordLength)
	}
	return nil
}

// hashPassword derives an argon2id hash in the PHC string format
// argon2id$v=19$m=<m>,t=<t>,p=<p>$<salt>$<hash> (base64, unpadded).
func hashPassword(password string) (string, error) {
	salt := make([]byte, argon2SaltLen)
	if _, err := rand.Read(salt); err != nil {
		return "", fmt.Errorf("generate password salt: %w", err)
	}
	return encodeArgon2Hash(password, salt, argon2Memory, argon2Time, argon2Threads), nil
}

// encodeArgon2Hash derives and formats one argon2id hash with the given
// salt and parameters.
func encodeArgon2Hash(password string, salt []byte, memory, timeCost uint32, threads uint8) string {
	key := argon2.IDKey([]byte(password), salt, timeCost, memory, threads, argon2KeyLen)
	b64 := base64.RawStdEncoding
	return fmt.Sprintf("argon2id$v=19$m=%d,t=%d,p=%d$%s$%s",
		memory, timeCost, threads, b64.EncodeToString(salt), b64.EncodeToString(key))
}

// DummyPasswordHash returns a fresh argon2id hash of a cryptographically
// random, never-disclosed password. The daemon's login handlers verify an
// UNKNOWN username's submission against one of these (v0.3.0 review L2,
// CWE-208): paying the same ~64 MiB KDF cost on both login branches keeps
// response timing from confirming which usernames exist. The password is
// random so the hash can never accidentally accept a submission, and the
// parameters are the standard argon2id set (same cost as a real verify).
func DummyPasswordHash() (string, error) {
	pw := make([]byte, 32)
	if _, err := rand.Read(pw); err != nil {
		return "", fmt.Errorf("store: generate dummy password: %w", err)
	}
	return hashPassword(string(pw))
}

// VerifyPasswordHash reports whether password matches hash (an argon2id
// PHC string as produced by CreateUser). The comparison is constant-time.
func VerifyPasswordHash(hash, password string) (bool, error) {
	m, t, p, saltB64, keyB64, err := parseArgon2Hash(hash)
	if err != nil {
		return false, fmt.Errorf("store: %w", err)
	}

	b64 := base64.RawStdEncoding
	salt, err := b64.DecodeString(saltB64)
	if err != nil {
		return false, fmt.Errorf("store: malformed password hash salt: %w", err)
	}
	want, err := b64.DecodeString(keyB64)
	if err != nil {
		return false, fmt.Errorf("store: malformed password hash: %w", err)
	}

	got := argon2.IDKey([]byte(password), salt, t, m, uint8(p), uint32(len(want)))
	return subtle.ConstantTimeCompare(got, want) == 1, nil
}

// parseArgon2Hash splits an argon2id PHC string
// (argon2id$v=19$m=…,t=…,p=…$<salt>$<hash>) into its parameters and parts.
func parseArgon2Hash(hash string) (m, t, p uint32, saltB64, keyB64 string, err error) {
	parts := strings.Split(hash, "$")
	if len(parts) != 5 {
		return 0, 0, 0, "", "", errors.New("malformed password hash (expected the 5-part argon2id PHC format)")
	}
	if parts[0] != "argon2id" || parts[1] != "v=19" {
		return 0, 0, 0, "", "", fmt.Errorf("unsupported password hash %q/%q; expected argon2id v=19", parts[0], parts[1])
	}
	if _, err := fmt.Sscanf(parts[2], "m=%d,t=%d,p=%d", &m, &t, &p); err != nil {
		return 0, 0, 0, "", "", fmt.Errorf("malformed password hash parameters %q: %w", parts[2], err)
	}
	return m, t, p, parts[3], parts[4], nil
}

// CreateUser creates a dashboard user with the given username (case is
// normalized to lowercase) and password (hashed argon2id, never stored
// plaintext). It rejects usernames outside the allowlist, short passwords,
// and duplicate usernames (after normalization).
func (s *Store) CreateUser(ctx context.Context, username, password string, isAdmin bool) (*User, error) {
	username = normalizeUsername(username)
	if err := validateUsername(username); err != nil {
		return nil, fmt.Errorf("store: %w", err)
	}
	if err := validatePassword(password); err != nil {
		return nil, fmt.Errorf("store: %w", err)
	}
	hash, err := hashPassword(password)
	if err != nil {
		return nil, err
	}

	now := time.Now().UTC()
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO users (username, password_hash, is_admin, created_at) VALUES (?, ?, ?, ?)`,
		username, hash, boolInt(isAdmin), now.Format(time.RFC3339))
	if err != nil {
		if isUniqueConstraint(err) {
			return nil, fmt.Errorf("store: username %q is already taken", username)
		}
		return nil, fmt.Errorf("store: create user %q: %w", username, err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return nil, fmt.Errorf("store: create user %q: %w", username, err)
	}
	return &User{ID: id, Username: username, PasswordHash: hash, IsAdmin: isAdmin, CreatedAt: now}, nil
}

// GetUserByUsername returns the user with the (case-insensitively matched)
// username, or an error wrapping ErrUserNotFound.
func (s *Store) GetUserByUsername(ctx context.Context, username string) (*User, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT id, username, password_hash, is_admin, created_at FROM users WHERE username = ?`,
		normalizeUsername(username))
	return scanUser(row)
}

// ListUsers returns every user, ordered by username.
func (s *Store) ListUsers(ctx context.Context) ([]User, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, username, password_hash, is_admin, created_at FROM users ORDER BY username`)
	if err != nil {
		return nil, fmt.Errorf("store: list users: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var users []User
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, err
		}
		users = append(users, *u)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: list users: %w", err)
	}
	return users, nil
}

// CountUsers returns how many users exist.
func (s *Store) CountUsers(ctx context.Context) (int, error) {
	var n int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM users`).Scan(&n); err != nil {
		return 0, fmt.Errorf("store: count users: %w", err)
	}
	return n, nil
}

// CountAdmins returns how many admin users exist. Used by RemoveUser's
// last-admin protection.
func (s *Store) CountAdmins(ctx context.Context) (int, error) {
	var n int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM users WHERE is_admin = 1`).Scan(&n); err != nil {
		return 0, fmt.Errorf("store: count admins: %w", err)
	}
	return n, nil
}

// RemoveUser deletes the user with the given username (case-insensitive).
// The LAST ADMIN can never be removed — the error is actionable. An
// unknown username is an error wrapping ErrUserNotFound.
func (s *Store) RemoveUser(ctx context.Context, username string) error {
	username = normalizeUsername(username)
	u, err := s.GetUserByUsername(ctx, username)
	if err != nil {
		return err
	}
	if u.IsAdmin {
		admins, err := s.CountAdmins(ctx)
		if err != nil {
			return err
		}
		if admins <= 1 {
			return fmt.Errorf("store: cannot remove %q: it is the last admin user; create another admin first (ctmgr user add <username> --admin)", username)
		}
	}
	res, err := s.db.ExecContext(ctx, `DELETE FROM users WHERE id = ?`, u.ID)
	if err != nil {
		return fmt.Errorf("store: remove user %q: %w", username, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("store: remove user %q: %w", username, ErrUserNotFound)
	}
	return nil
}

// scanUser decodes one users row. row can be *sql.Row or *sql.Rows.
func scanUser(row interface{ Scan(...any) error }) (*User, error) {
	var (
		u       User
		isAdmin int
		created string
	)
	err := row.Scan(&u.ID, &u.Username, &u.PasswordHash, &isAdmin, &created)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, fmt.Errorf("store: %w", ErrUserNotFound)
		}
		return nil, fmt.Errorf("store: scan user: %w", err)
	}
	u.IsAdmin = isAdmin == 1
	u.CreatedAt, err = time.Parse(time.RFC3339, created)
	if err != nil {
		return nil, fmt.Errorf("store: scan user: bad created_at %q: %w", created, err)
	}
	return &u, nil
}

// boolInt maps a bool to SQLite's 0/1.
func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// isUniqueConstraint reports whether err is a UNIQUE violation (the error
// text is the portable way across modernc.org/sqlite).
func isUniqueConstraint(err error) bool {
	return err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed")
}
