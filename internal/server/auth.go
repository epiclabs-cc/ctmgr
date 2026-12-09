package server

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/epiclabs-cc/ctmgr/internal/store"
)

// cookieName is the dashboard's session cookie (ADR-0013). The SAME token
// also works as an API bearer credential — one token, two transports.
const cookieName = "ctmgr_session"

// sessionKey is the context key the middleware uses to hand the resolved
// session to the authenticated handlers.
type sessionKey struct{}

// dummyPasswordHash is the per-process argon2id hash the UNKNOWN-username
// login path verifies against (v0.3.0 review L2, CWE-208): both login
// branches pay the same ~64 MiB KDF cost, so response timing never
// confirms which usernames exist. The hashed password is cryptographically
// random and never disclosed, so no submission can ever match; the hash is
// derived lazily once per process (a real hash costs one KDF pass —
// deriving it per failed login would double the cost it exists to equal).
var dummyPasswordHash = sync.OnceValues(store.DummyPasswordHash)

// bearerToken extracts the Authorization: Bearer credential ("" when
// absent or malformed).
func bearerToken(r *http.Request) string {
	const prefix = "Bearer "
	h := r.Header.Get("Authorization")
	if !strings.HasPrefix(h, prefix) {
		return ""
	}
	return strings.TrimSpace(h[len(prefix):])
}

// cookieToken extracts the dashboard's session cookie value ("" when
// absent).
func cookieToken(r *http.Request) string {
	c, err := r.Cookie(cookieName)
	if err != nil || c.Value == "" {
		return ""
	}
	return c.Value
}

// authenticate resolves the request's session: the API bearer credential
// first, then the dashboard cookie. Only the SHA-256 of the token is
// looked up in the sessions table; expired rows fail (and are swept).
// Callers treat a false second return as "401", never as a reason to
// distinguish the failure cause in the response — a bad credential gets
// exactly the same 401 whether the token is unknown, expired, or absent.
func (s *Server) authenticate(r *http.Request) (*store.Session, bool) {
	token := bearerToken(r)
	if token == "" {
		token = cookieToken(r)
	}
	if token == "" {
		return nil, false
	}
	sess, err := s.store.SessionFromToken(r.Context(), token)
	if err != nil {
		return nil, false
	}
	return sess, true
}

// sessionFrom returns the authenticated session the middleware resolved
// and stashed in the request context (Handler). It is nil only for
// public-surface requests — the admin-gated handlers never see those.
func sessionFrom(r *http.Request) *store.Session {
	sess, _ := r.Context().Value(sessionKey{}).(*store.Session)
	return sess
}

// requireAdmin enforces the schedule-management admin gate (v0.3.0 review
// L7): schedule CRUD writes who gets backed up WHEN, so any authenticated
// session may READ the schedules, but only an admin session may create,
// patch, or delete one. A non-admin gets 403 with the fixed message; the
// gate is checked BEFORE body decoding, so an unauthorized request is
// refused before any of its bytes are read.
func (s *Server) requireAdmin(w http.ResponseWriter, r *http.Request) bool {
	if sess := sessionFrom(r); sess != nil && sess.IsAdmin {
		return true
	}
	writeError(w, http.StatusForbidden, "admin required for schedule management")
	return false
}

// loginRequest is the POST /api/v1/login body.
type loginRequest struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

// loginResponse is the POST /api/v1/login result: the RAW token (shown
// once — only its SHA-256 is stored) and the session's RFC3339 expiry.
type loginResponse struct {
	Token     string `json:"token"`
	ExpiresAt string `json:"expires_at"`
}

// handleLogin verifies the credentials against the store and creates a
// session, handing the token to BOTH transports at once: the ctmgr_session
// cookie is set for the dashboard, and the JSON body returns the token for
// API clients.
//
// No rate limiting in v0.3.0 (ADR-0013): the default bind is 127.0.0.1, and
// exposure beyond localhost is a reverse-proxy decision (where rate
// limiting also belongs). The failure message is deliberately identical for
// an unknown username and a wrong password, so the endpoint never confirms
// which usernames exist — and since the v0.3.0 review (L2, CWE-208) the
// unknown-username branch ALSO pays the argon2id verify cost, so timing
// gives the answer away no more than the message does. Data-layer failures
// are logged and answered with the generic 500 (L3, CWE-209): the detail
// never reaches the client.
func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	// Login bodies are tiny; cap them so an oversized body is an error, not
	// a memory game.
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	var req loginRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body: expected JSON {\"username\",\"password\"}")
		return
	}

	u, err := s.store.GetUserByUsername(r.Context(), req.Username)
	if err != nil {
		// Unknown username — or an unreadable store, which gets the same
		// answer either way (the logf seam carries a real store failure's
		// detail for the operator). Pay the SAME argon2id cost a known
		// user's verification would pay, against the per-process dummy
		// hash (review L2): a hash of a random password can never accept,
		// but the KDF work keeps both branches' timing equal.
		if hash, derr := dummyPasswordHash(); derr == nil {
			_, _ = s.verifyLogin(hash, req.Password)
		}
		writeError(w, http.StatusUnauthorized, "invalid username or password")
		return
	}
	ok, err := s.verifyLogin(u.PasswordHash, req.Password)
	if err != nil {
		// A malformed stored hash is a data problem, not a login failure —
		// log the detail, never echo it (review L3).
		s.internalError(w, "login: verify password for user "+u.Username, err)
		return
	}
	if !ok {
		writeError(w, http.StatusUnauthorized, "invalid username or password")
		return
	}

	token, sess, err := s.store.NewSession(r.Context(), u.ID, store.DefaultSessionTTL)
	if err != nil {
		s.internalError(w, "login: create session for user "+u.Username, err)
		return
	}
	http.SetCookie(w, sessionCookie(token, sess.ExpiresAt))
	writeJSON(w, http.StatusOK, loginResponse{
		Token:     token,
		ExpiresAt: sess.ExpiresAt.Format(time.RFC3339),
	})
}

// sessionCookie builds the dashboard's session cookie: HttpOnly (no
// JavaScript access), SameSite=Lax, Path=/, expiry from the session row.
// Secure is intentionally NOT set: the daemon never speaks TLS in v0.3.0
// (the reverse proxy does), and the default loopback bind is plain HTTP.
func sessionCookie(token string, expires time.Time) *http.Cookie {
	return &http.Cookie{
		Name:     cookieName,
		Value:    token,
		Path:     "/",
		Expires:  expires,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	}
}

// verifyLogin verifies one password against one argon2id PHC hash. The nil
// seam (production) is store.VerifyPasswordHash; tests inject a counting
// fake so the unknown-username path's KDF invocation is pinned (review L2).
func (s *Server) verifyLogin(hash, password string) (bool, error) {
	if s.verifyPassword != nil {
		return s.verifyPassword(hash, password)
	}
	return store.VerifyPasswordHash(hash, password)
}

// logoutResponse is the POST /api/v1/logout result.
type logoutResponse struct {
	Status string `json:"status"`
}

// handleLogout deletes the presented session (cookie or bearer — whichever
// the middleware authenticated with). The cookie is expired on the way out
// so a browser stops replaying the dead token.
func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	token := bearerToken(r)
	if token == "" {
		token = cookieToken(r)
	}
	if token != "" {
		// DeleteSession is idempotent; the middleware already proved the
		// session was valid, so an error here is a data-layer failure, not
		// a bad request — log the detail, never echo it (review L3).
		if err := s.store.DeleteSession(r.Context(), token); err != nil {
			s.internalError(w, "logout: delete session", err)
			return
		}
	}
	http.SetCookie(w, &http.Cookie{
		Name:     cookieName,
		Value:    "",
		Path:     "/",
		Expires:  time.Unix(0, 0),
		MaxAge:   -1,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	})
	writeJSON(w, http.StatusOK, logoutResponse{Status: "logged out"})
}
