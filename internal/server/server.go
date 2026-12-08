// Package server implements ctmgr serve's HTTP daemon (ADR-0013): a JSON
// API under /api/v1 and — from Phase 2 pass 3 — a server-rendered HTML
// dashboard, both thin handlers over the same internal/ packages the CLI
// uses (ADR-0001's library boundary; the daemon is a second front end, not
// a fork).
//
// Auth model (ADR-0013): ONE session token authenticates BOTH transports.
// A session is created by POST /api/v1/login and its raw token is returned
// once; only the token's SHA-256 is stored (sessions.token_hash). The
// dashboard presents the token as the ctmgr_session cookie (HttpOnly,
// SameSite=Lax, Path=/, expiry from the session row); the API presents it
// as an Authorization: Bearer header. Everything except /api/v1/login
// requires a valid session; sessions expire per their expires_at row
// (default 30 days at creation).
//
// In pass 2 the API is read-only plus auth (the v0.3.0 write surface stays
// limited per ADR-0013's trust boundary: no browser-triggered
// upgrades/rollbacks); dashboard routes answer 501 until the templates land
// in pass 3. There is no login rate limiting in v0.3.0 — the default
// posture binds to 127.0.0.1 (loopback), and exposure beyond localhost is a
// reverse-proxy decision the deployment guide documents loudly.
package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/epiclabs-cc/ctmgr/internal/config"
	"github.com/epiclabs-cc/ctmgr/internal/store"
)

// Server is the ctmgr daemon's HTTP server (ADR-0013). New refuses to
// build a Server over a user-less database: an unauthenticated open API is
// a misconfiguration, not a default — the first admin is created with the
// CLI (`ctmgr user add <username> --admin`), never through the browser.
type Server struct {
	store *store.Store
	cfg   config.Config
	mux   *http.ServeMux

	// Version is the ctmgr version reported by GET /api/v1/status. New
	// defaults it to "dev"; the cmd layer stamps the ldflags version before
	// serving.
	Version string

	// startedAt seeds the status endpoint's uptime.
	startedAt time.Time
}

// New builds the daemon over an open store and a loaded config. It enforces
// the bootstrap rule: zero users is an actionable error (the instruction
// names `ctmgr user add <username> --admin`), never a panic and never a
// running-but-open server.
func New(st *store.Store, cfg config.Config) (*Server, error) {
	n, err := st.CountUsers(context.Background())
	if err != nil {
		return nil, fmt.Errorf("server: bootstrap check: %w", err)
	}
	if n == 0 {
		return nil, errors.New("server: no dashboard users exist; the daemon refuses to start with an unauthenticated open API — create the first admin with: ctmgr user add <username> --admin")
	}
	s := &Server{
		store:     st,
		cfg:       cfg,
		mux:       http.NewServeMux(),
		Version:   "dev",
		startedAt: time.Now(),
	}
	s.routes()
	return s, nil
}

// routes wires the v0.3.0 endpoint set (read-only + auth) plus the
// dashboard catch-all. Method-qualified ServeMux patterns (Go 1.22+) keep
// the routing table flat and self-documenting.
func (s *Server) routes() {
	s.mux.HandleFunc("POST /api/v1/login", s.handleLogin)
	s.mux.HandleFunc("POST /api/v1/logout", s.handleLogout)
	s.mux.HandleFunc("GET /api/v1/status", s.handleStatus)
	s.mux.HandleFunc("GET /api/v1/hosts", s.handleHosts)
	s.mux.HandleFunc("GET /api/v1/hosts/{host}/stacks", s.handleHostStacks)
	s.mux.HandleFunc("GET /api/v1/hosts/{host}/stacks/{stack}/status", s.handleStackStatus)
	s.mux.HandleFunc("GET /api/v1/history/backups", s.handleHistoryBackups)
	s.mux.HandleFunc("GET /api/v1/history/upgrades", s.handleHistoryUpgrades)
	s.mux.HandleFunc("GET /api/v1/schedules", s.handleSchedules)
	// Catch-all: the dashboard's future home (501 in pass 2); paths under
	// /api/ that match no pattern are 404 JSON, not dashboard.
	s.mux.HandleFunc("/", s.handleDashboard)
}

// Handler returns the fully-authenticated HTTP handler: every request
// except POST /api/v1/login must carry a valid session (cookie or bearer);
// anonymous requests get 401 JSON regardless of the path they aimed at.
func (s *Server) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/api/v1/login" {
			s.mux.ServeHTTP(w, r)
			return
		}
		sess, ok := s.authenticate(r)
		if !ok {
			// No redirect in pass 2 (the login page arrives with the pass-3
			// dashboard); a bare 401 JSON is what both transports get.
			w.Header().Set("Cache-Control", "no-store")
			writeError(w, http.StatusUnauthorized,
				"authentication required: POST /api/v1/login with {\"username\",\"password\"}, then present the returned token as the ctmgr_session cookie or an Authorization: Bearer header")
			return
		}
		r = r.WithContext(context.WithValue(r.Context(), sessionKey{}, sess))
		s.mux.ServeHTTP(w, r)
	})
}

// handleDashboard is the pass-2 dashboard placeholder: the dashboard's
// known future surfaces ("/" and "/dashboard/...") answer 501 — a deliberate
// "not implemented yet", the mux wiring is already in place — while any
// other unknown path is 404 JSON, so a typo never masquerades as the
// dashboard, and unknown /api/ routes are 404 too (never dashboard).
func (s *Server) handleDashboard(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Path
	if len(p) >= 5 && p[:5] == "/api/" {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	if p == "/" || p == "/dashboard" || strings.HasPrefix(p, "/dashboard/") {
		writeError(w, http.StatusNotImplemented,
			"the dashboard arrives in Phase 2 pass 3; the JSON API is available under /api/v1")
		return
	}
	writeError(w, http.StatusNotFound, "not found")
}

// JSON response helpers: every response — success and error — is JSON.

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// errResponse is the JSON error envelope.
type errResponse struct {
	Error string `json:"error"`
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, errResponse{Error: msg})
}

// itemsResponse is the envelope for list endpoints.
type itemsResponse[T any] struct {
	Items []T `json:"items"`
}

// itemsOrEmpty marshals a possibly-nil slice as an empty JSON array, never
// null.
func itemsOrEmpty[T any](xs []T) []T {
	if xs == nil {
		return []T{}
	}
	return xs
}
