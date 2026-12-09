// Package server implements ctmgr serve's HTTP daemon (ADR-0013): a JSON
// API under /api/v1 and — from Phase 2 pass 3 — a server-rendered HTML
// dashboard, both thin handlers over the same internal/ packages the CLI
// uses (ADR-0001's library boundary; the daemon is a second front end, not
// a fork).
//
// Auth model (ADR-0013): ONE session token authenticates BOTH transports.
// A session is created by POST /api/v1/login (JSON) or POST /login (the
// dashboard's form) and its raw token is returned once; only the token's
// SHA-256 is stored (sessions.token_hash). The dashboard presents the token
// as the ctmgr_session cookie (HttpOnly, SameSite=Lax, Path=/, expiry from
// the session row); the API presents it as an Authorization: Bearer header.
// Everything except the login surfaces and the static stylesheet requires a
// valid session; sessions expire per their expires_at row (default 30 days
// at creation).
//
// In pass 3 the server-rendered dashboard landed (dashboard.go + embedded
// templates): the known dashboard surfaces render real pages over the same
// internal/ library the API and CLI use, anonymous browsers are redirected
// to the login form, and the write surface stays read-only per ADR-0013's
// trust boundary (no browser-triggered upgrades/rollbacks — visibility
// only). Unknown paths are 404, never a dashboard page. There is no login
// rate limiting in v0.3.0 — the default posture binds to 127.0.0.1
// (loopback), and exposure beyond localhost is a reverse-proxy decision the
// deployment guide documents loudly.
package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"path"
	"strings"
	"time"

	htmltemplate "html/template"

	"github.com/epiclabs-cc/ctmgr/internal/config"
	"github.com/epiclabs-cc/ctmgr/internal/relwatch"
	"github.com/epiclabs-cc/ctmgr/internal/ssh"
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

	// tmpl holds the dashboard's parsed templates (one set per page, each
	// including the shared base layout). Parsed once at New from the
	// embedded templates; a parse failure is a build-time bug and refuses
	// to start the daemon.
	tmpl map[string]*htmltemplate.Template

	// connect is the SSH-connection seam (ADR-0008): the dashboard's live
	// views dial hosts through it — ssh.Connect in production, a canned
	// runner in tests (the same seam core's unit tests fake). It is
	// deliberately NOT part of New's signature: New always wires the real
	// thing, tests overwrite the field.
	connect func(ctx context.Context, hc config.HostConfig) (runnerCloser, error)

	// Version is the ctmgr version reported by GET /api/v1/status. New
	// defaults it to "dev"; the cmd layer stamps the ldflags version before
	// serving.
	Version string

	// relwatch is the optional RelWatch read-integration client (ADR-0013
	// pass 5): non-nil only when serve.relwatch.url is configured. Every
	// status view uses it to answer "is a newer image available?"; any
	// failure degrades to absent (relwatch.go), never an error response.
	relwatch *relwatch.Client

	// logf is the daemon log seam: the RelWatch degrade-to-absent reason
	// lands here (the Scheduler keeps its own; the Server's is wired by
	// cmd/serve with SetLogf). Default: quiet — tests capture it via
	// SetLogf when they assert the degrade line.
	logf func(format string, args ...any)

	// verifyPassword is the password-verify seam (v0.3.0 review L2): nil
	// in production (store.VerifyPasswordHash); tests inject a counting
	// fake to pin that the UNKNOWN-username login path runs the verifier
	// against the dummy hash — timing parity is asserted by invocation,
	// not by wall-clock measurement.
	verifyPassword func(hash, password string) (bool, error)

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
	tmpl, err := parseTemplates()
	if err != nil {
		return nil, err
	}
	s := &Server{
		store:     st,
		cfg:       cfg,
		mux:       http.NewServeMux(),
		tmpl:      tmpl,
		connect:   func(ctx context.Context, hc config.HostConfig) (runnerCloser, error) { return ssh.Connect(ctx, hc) },
		Version:   "dev",
		startedAt: time.Now(),
		logf:      func(string, ...any) {},
	}
	// The RelWatch client (ADR-0013 pass 5): built when serve.relwatch.url
	// is configured. config's validation already enforced the http(s) URL
	// form, so a failure here is a build-time bug territory refusal — the
	// daemon never starts with a client it cannot trust.
	if cfg.Serve.RelWatch != nil && cfg.Serve.RelWatch.URL != "" {
		rw, err := relwatch.New(cfg.Serve.RelWatch.URL, cfg.Serve.RelWatch.Token)
		if err != nil {
			return nil, fmt.Errorf("server: relwatch client: %w", err)
		}
		s.relwatch = rw
	}
	s.routes()
	return s, nil
}

// SetLogf wires the daemon log seam (the RelWatch degradation reason and
// future pass logs). cmd/serve calls it with the run's output writer.
func (s *Server) SetLogf(f func(format string, args ...any)) {
	if f != nil {
		s.logf = f
	}
}

// routes wires the v0.3.0 endpoint set (read-only + auth) plus the
// dashboard's pass-3 pages and the unknown-path catch-all. Method-qualified
// ServeMux patterns (Go 1.22+) keep the routing table flat and
// self-documenting.
func (s *Server) routes() {
	// API. Schedule CRUD (POST/PATCH/DELETE) rides the same middleware as
	// the read endpoints: Handler() authenticates everything not listed in
	// isPublicPath, so the schedule mutations are session-gated with no
	// extra wiring — and the handlers add the admin gate themselves
	// (requireAdmin, v0.3.0 review L7): reads are open to every session,
	// writes are admin-only.
	s.mux.HandleFunc("POST /api/v1/login", s.handleLogin)
	s.mux.HandleFunc("POST /api/v1/logout", s.handleLogout)
	s.mux.HandleFunc("GET /api/v1/status", s.handleStatus)
	s.mux.HandleFunc("GET /api/v1/hosts", s.handleHosts)
	s.mux.HandleFunc("GET /api/v1/hosts/{host}/stacks", s.handleHostStacks)
	s.mux.HandleFunc("GET /api/v1/hosts/{host}/stacks/{stack}/status", s.handleStackStatus)
	s.mux.HandleFunc("GET /api/v1/history/backups", s.handleHistoryBackups)
	s.mux.HandleFunc("GET /api/v1/history/upgrades", s.handleHistoryUpgrades)
	s.mux.HandleFunc("GET /api/v1/schedules", s.handleSchedules)
	s.mux.HandleFunc("POST /api/v1/schedules", s.handleScheduleCreate)
	s.mux.HandleFunc("PATCH /api/v1/schedules/{id}", s.handleScheduleUpdate)
	s.mux.HandleFunc("DELETE /api/v1/schedules/{id}", s.handleScheduleDelete)
	// Dashboard (pass 3): the server-rendered pages over the same library,
	// all behind the session (the middleware redirects anonymous browsers
	// to /login). The stylesheet and the login form are the only public
	// surfaces — the login page must style itself before a cookie exists.
	s.mux.HandleFunc("GET /static/style.css", s.handleStaticCSS)
	s.mux.HandleFunc("GET /login", s.handleLoginPage)
	s.mux.HandleFunc("POST /login", s.handleLoginSubmit)
	s.mux.HandleFunc("POST /logout", s.handleLogoutPage)
	s.mux.HandleFunc("GET /{$}", s.handleHome)
	s.mux.HandleFunc("GET /dashboard/hosts/{host}", s.handleHostPage)
	s.mux.HandleFunc("GET /dashboard/history/backups", s.handleHistoryBackupsPage)
	s.mux.HandleFunc("GET /dashboard/history/upgrades", s.handleHistoryUpgradesPage)
	s.mux.HandleFunc("GET /dashboard/schedules", s.handleSchedulesPage)
	// Catch-all: paths that match no pattern. Dashboard surfaces all have
	// their own routes now (pass 3 removed the 501 placeholder), so only a
	// genuinely unknown path reaches here — 404 JSON, so a typo never
	// masquerades as the dashboard, and unknown /api/ routes are 404 too
	// (never dashboard).
	s.mux.HandleFunc("/", s.handleUnknownPath)
}

// Handler returns the fully-authenticated HTTP handler: every request
// except the public surfaces (the JSON login, the dashboard's login form,
// and the static stylesheet) must carry a valid session — cookie or bearer.
// A raw path that needs mux cleaning is 404 before anything else runs; a
// cleaned path that no route matches is 404 JSON.
// Anonymous requests to a dashboard surface are redirected to the login
// form (a 303, the pass-3 rule — pass 2 answered 401 JSON because the login
// page did not exist yet); anonymous requests anywhere else get 401 JSON
// regardless of the path they aimed at.
func (s *Server) Handler() http.Handler {
	return withSecurityHeaders(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Raw paths that need mux cleaning (e.g. /static/../server.go) are
		// rejected with 404 BEFORE any routing, public-surface exemption,
		// or auth: ServeMux would silently redirect them to the cleaned
		// target (a 307 that maps /static/../server.go onto /server.go),
		// which would hand out source files under the /static/ exemption.
		// The cleaned paths the mux serves are the only supported ones.
		if p := r.URL.Path; p != path.Clean(p) {
			writeError(w, http.StatusNotFound, "not found")
			return
		}
		// Host-header allowlist (review H1, CWE-346/350 — DNS rebinding):
		// the daemon's no-login-throttling posture rests on the loopback
		// bind being unreachable from the operator's browser. A rebinding
		// page re-resolves its own domain onto 127.0.0.1 and same-origins
		// its way to the API; the Host header is the only thing that still
		// names the attacker's domain. Fail CLOSED for every surface —
		// including the public login paths — with 421 before anything else
		// runs.
		if !s.allowedHost(r.Host) {
			// v0.3.1: the body is actionable, not opaque — but it never
			// echoes the Host value (the rejected name is attacker
			// controlled and must not land in a response the operator's
			// browser renders).
			writeError(w, http.StatusMisdirectedRequest,
				"host header not allowed — add the address to serve.allowed_hosts or access via localhost")
			return
		}
		p := r.URL.Path
		if isPublicPath(r.Method, p) {
			s.mux.ServeHTTP(w, r)
			return
		}
		sess, ok := s.authenticate(r)
		if !ok {
			if isDashboardSurface(p) {
				http.Redirect(w, r, "/login", http.StatusSeeOther)
				return
			}
			w.Header().Set("Cache-Control", "no-store")
			writeError(w, http.StatusUnauthorized,
				"authentication required: POST /api/v1/login with {\"username\",\"password\"}, then present the returned token as the ctmgr_session cookie or an Authorization: Bearer header")
			return
		}
		r = r.WithContext(context.WithValue(r.Context(), sessionKey{}, sess))
		s.mux.ServeHTTP(w, r)
	}))
}

// isPublicPath reports whether a request is served without a session: the
// JSON login, the dashboard's login form (GET renders it, POST submits the
// credentials), and the stylesheet the login page links (it must style the
// page that issues the first cookie, so it is deliberately public — it
// carries no data, only CSS rules).
func isPublicPath(method, path string) bool {
	if method == http.MethodPost && path == "/api/v1/login" {
		return true
	}
	if path == "/login" {
		return true
	}
	return strings.HasPrefix(path, "/static/")
}

// allowedHostRe-adjacent loopback names: the Host values a direct loopback
// client can carry (the browser on the same machine, curl from the shell).
var loopbackHosts = map[string]bool{
	"127.0.0.1": true,
	"::1":       true,
	"localhost": true,
	"":          true, // HTTP/2 ":authority"-less edge cases: no Host at all
}

// allowedHost reports whether the request's Host header (host:port or bare
// host) names a host the daemon answers. The DEFAULT set, before any
// configuration:
//
//   - the loopback names: 127.0.0.1, ::1, localhost, and the empty Host
//     (some HTTP/2 edge cases carry no :authority);
//   - the host component of serve.listen, when it is NON-loopback AND
//     non-wildcard (a deliberate wider bind — "192.168.1.10:8080" or a
//     named LAN interface — accepts clients addressing the daemon by that
//     address; loopback listen hosts are already covered by the first
//     rule).
//
// A WILDCARD listen ("0.0.0.0:8080", "[::]:8080", "*:8080", or a bare
// ":port") derives NOTHING for the allowlist (v0.3.1, the owner-reported
// 421-everywhere bug): "0.0.0.0" names every interface, no request's Host
// can ever equal it, and the pre-fix allowlist rejected every real Host
// header with 421. The rule is fail closed by construction: a wildcard
// bind exposes the daemon to every interface, so the operator must name
// the hosts that may reach it via serve.allowed_hosts — with no
// allowed_hosts entries, a wildcard listen serves loopback-Host clients
// only (deliberate, not a bug).
//
// Beyond the default set, each serve.allowed_hosts entry is matched
// against the request's host component (or the full host:port, when the
// entry carries a port):
//
//   - A DOMAIN entry ("dash.example.com", bare IP "10.0.0.5") matches by
//     case-insensitive string comparison — DNS names are case-insensitive.
//   - A CIDR entry ("192.168.1.0/24") matches IP-literal Host headers
//     ONLY: when the request's Host component parses as an IP address
//     (netip.ParseAddr), it is compared against every CIDR entry via
//     prefix.Contains — the direct, browse-by-IP posture. A domain Host
//     can never match a CIDR entry: the guard does NO DNS resolution
//     (resolving the Host name and checking it against the prefixes
//     would be exactly the DNS-rebinding hole — a rebinding page always
//     presents its own domain, so the guard matches the Host string,
//     review H1).
//
// This is the reverse-proxy posture (review H1): a proxy that does
// NOT forward the original Host must have its own host name listed in
// allowed_hosts, and a proxy that forwards the original Host requires the
// operator to list the public host name — otherwise every proxied request
// is answered 421 (fail closed: an allowlist that must be deliberately
// opened, never silently wide).
func (s *Server) allowedHost(hostPort string) bool {
	h, _, err := net.SplitHostPort(hostPort)
	if err != nil {
		h = hostPort // a bare host with no port
	}
	h = strings.ToLower(h)
	if loopbackHosts[h] {
		return true
	}
	// The configured listen host (proxy posture): a non-loopback,
	// non-wildcard bind is an explicit exposure decision, so clients
	// addressing the daemon by that name are expected. A wildcard listen
	// derives nothing: its host component names every interface, so no
	// Host header can legitimately match it.
	if listenHost, _, err := net.SplitHostPort(s.cfg.Serve.Listen); err == nil && listenHost != "" {
		if !IsWildcardListenHost(listenHost) && strings.ToLower(listenHost) == h {
			return true
		}
	}
	// CIDR entries only ever match an IP-literal Host: parse the request's
	// host component once (a domain Host fails to parse and skips every
	// CIDR entry below).
	reqIP, parseErr := netip.ParseAddr(h)
	reqIsIP := parseErr == nil
	for _, entry := range s.cfg.Serve.AllowedHosts {
		// A CIDR entry ("192.168.1.0/24"): config validation guarantees
		// netip.ParsePrefix succeeds, but a programmatically-built config
		// may not have been validated — skip a malformed entry rather
		// than open the door (fail closed).
		if strings.Contains(entry, "/") {
			if !reqIsIP {
				continue // a domain Host can never match a CIDR entry
			}
			prefix, err := netip.ParsePrefix(entry)
			if err != nil {
				continue
			}
			if prefix.Contains(reqIP) {
				return true
			}
			continue
		}
		// A domain entry may name a bare host ("dash.example.com") or a
		// host:port ("dash.example.com:8443"); both match the request's
		// host component (a bare-IP entry is an exact string match, which
		// already works — and only ever matches an IP-literal Host).
		entryHost, _, entryErr := net.SplitHostPort(entry)
		if entryErr != nil {
			entryHost = entry
		}
		if strings.EqualFold(entryHost, h) {
			return true
		}
	}
	return false
}

// IsWildcardListenHost reports whether a listen address's host component is
// a wildcard bind: one that accepts on EVERY interface ("0.0.0.0", "[::]",
// "*", or the empty host — the last is rejected by config.ValidateListen,
// but kept here so the guard's posture does not depend on validation).
// Such a host can never appear in a legitimate request's Host header, so
// allowedHost must not derive an allowed host from it, and the serve
// banner must not advertise it as an address clients can use.
func IsWildcardListenHost(host string) bool {
	switch strings.ToLower(host) {
	case "", "*", "0.0.0.0", "::":
		return true
	}
	return false
}

// isDashboardSurface reports whether a path belongs to the browser
// dashboard (anonymous access → redirect to /login instead of 401 JSON):
// the hosts home, the nav's logout POST, and everything under /dashboard/.
// Unknown paths are deliberately NOT dashboard surfaces: anonymous they
// still get the 401 JSON, authenticated the 404 — a typo never becomes a
// page.
func isDashboardSurface(path string) bool {
	return path == "/" || path == "/logout" || path == "/dashboard" || strings.HasPrefix(path, "/dashboard/")
}

// withSecurityHeaders sets the headers every daemon response carries
// (ADR-0013 pass 3): CSP default-src 'self' — the stylesheet is a static
// file served from the same origin, there are no inline styles and no
// scripts at all — plus the cheap hardening trio. JSON API responses carry
// them too: harmless there, and one middleware keeps the posture uniform.
func withSecurityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'self'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "same-origin")
		h.Set("X-Frame-Options", "DENY")
		next.ServeHTTP(w, r)
	})
}

// handleUnknownPath answers every request that matched no route: 404 JSON.
// This is the pass-2 catch-all with the 501 placeholder removed — the
// dashboard's known surfaces are real routes since pass 3, so what reaches
// here is a typo or an undocumented path, and it is NEVER served as a page.
func (s *Server) handleUnknownPath(w http.ResponseWriter, r *http.Request) {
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

// internalError is the 500 body discipline (v0.3.0 review L3, CWE-209):
// the store/argon2/driver failure's DETAIL goes to the daemon log (via the
// logf seam), and the response carries only the generic pointer — error
// strings from the data layer can name database paths and file fragments,
// and a public or authenticated JSON surface must never echo them.
func (s *Server) internalError(w http.ResponseWriter, what string, err error) {
	s.logf("%s: %v", what, err)
	writeError(w, http.StatusInternalServerError, "internal error; see the daemon log")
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
