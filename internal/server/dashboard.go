package server

// dashboard.go is Phase 2 pass 3 (ADR-0013): the server-rendered HTML
// dashboard co-hosted with the JSON API. RelWatch's model — html/template
// over an embedded FS, no SPA toolchain, no node, single binary preserved.
// Every view is a thin handler over the SAME internal/ library the CLI and
// the API use (ADR-0001): stack status comes from core.StackStatuses, stack
// discovery from core.DiscoverStacks, history and schedules from the store.
//
// The trust boundary stands (ADR-0013): the dashboard is VISIBILITY ONLY —
// hosts, stacks, status (including drift and STOPPED), history, and
// read-only schedules. There are deliberately no upgrade/rollback buttons
// and no write endpoints: state-changing stack flows keep requiring the CLI
// and therefore a shell on the control host.
//
// Live status is per-request SSH, kept lazy like the API's handlers: nothing
// dials until a page is opened (the home page counts stacks, the host page
// renders statuses on load). An SSH failure never becomes a 500 — it
// renders an error panel on the page, because the daemon cannot answer for
// a host it cannot reach but the page itself is not a server bug.

import (
	"bytes"
	"context"
	"embed"
	"fmt"
	htmltemplate "html/template"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/epiclabs-cc/ctmgr/internal/config"
	"github.com/epiclabs-cc/ctmgr/internal/core"
	"github.com/epiclabs-cc/ctmgr/internal/ssh"
	"github.com/epiclabs-cc/ctmgr/internal/store"
)

//go:embed templates/*.html
var templateFS embed.FS

//go:embed static/style.css
var styleCSS []byte

// dashboardPages is the page set: every page template is parsed together
// with the shared base layout into its own template set (each defines the
// "content" block the "base" layout template executes).
var dashboardPages = []string{
	"login.html",
	"home.html",
	"host.html",
	"history.html",
	"schedules.html",
}

// parseTemplates builds one template set per page from the embedded FS. A
// parse failure is a build-time bug (templates ship inside the binary), so
// New refuses to start rather than serve half a dashboard.
func parseTemplates() (map[string]*htmltemplate.Template, error) {
	set := make(map[string]*htmltemplate.Template, len(dashboardPages))
	for _, name := range dashboardPages {
		t, err := htmltemplate.New("base").ParseFS(templateFS,
			"templates/base.html", "templates/"+name)
		if err != nil {
			return nil, fmt.Errorf("server: parse template %s: %w", name, err)
		}
		set[name] = t
	}
	return set, nil
}

// runnerCloser is what the connect seam hands back: the Runner the status
// probes run through plus Close (the real SSH client must be closed; test
// fakes no-op it).
type runnerCloser interface {
	ssh.Runner
	io.Closer
}

// dial opens one host's SSH session through the seam. A nil seam (a
// hand-built Server) falls back to the real ssh.Connect so the field can
// never nil-panic.
func (s *Server) dial(ctx context.Context, hc config.HostConfig) (runnerCloser, error) {
	if s.connect == nil {
		return ssh.Connect(ctx, hc)
	}
	return s.connect(ctx, hc)
}

// Template payloads. page is the common spine every page embeds; the
// per-page structs add their view data.

type page struct {
	// Title is the <title> text (base layout appends the product name).
	Title string
	// Authed gates the nav links and the logout form: true on every
	// session-authenticated page, false on the login page.
	Authed bool
	// Flash is a one-shot message shown in the flash area (the login
	// error). Empty most of the time.
	Flash string
}

// hostCard is one card of the home page.
type hostCard struct {
	Name      string
	Address   string
	StacksDir string
	// Stacks is the discovered stack count (a live SSH probe, kept lazy:
	// it happens on home load, never at daemon start).
	Stacks int
	// Reachable is false when the SSH probe failed; Err then carries the
	// actionable message and the card renders the failure, never a 500.
	Reachable bool
	Err       string
}

type homeData struct {
	page
	Hosts []hostCard
	// RelWatch is the availability placeholder (ADR-0013): the
	// configured/not-configured flag only, never the token.
	RelWatch bool
	Version  string
}

// stackRow is one row of the host page's status table. It reuses the CLI
// status semantics (cmd/status.go's table is the reference): STACK /
// CONFIGURED / RUNNING / STATE with the ↳ detail lines beneath a row —
// the state Detail, the informational Note lines, and the per-variable
// status lines of a multi-var stack.
type stackRow struct {
	Stack      string
	Configured string // "-" when unconfigured, else the tag or VAR=value pairs
	Running    string // comma-joined running tags
	State      string // the human state ("OK", "DRIFT", "STOPPED", ...)
	Class      string // CSS class: ok | drift | stopped | unconfigured | error
	Details    []string
	// RelWatch carries the availability "updates" lines (pass 5, ADR-0013)
	// — "available: 2.1" when a matched repo's latest is newer, empty when
	// RelWatch is unconfigured, unreachable, or matched nothing (degrade
	// to absent: never an error panel, never a 500).
	RelWatch []string
}

type hostData struct {
	page
	Host      string
	Address   string
	StacksDir string
	// Statuses is nil when the host could not be probed; Err then carries
	// the error-panel message. A live SSH failure renders the panel with
	// HTTP 200 — the page works, the host is the problem.
	Statuses []stackRow
	Err      string
}

// runRow is one history table row (backup or upgrade).
type runRow struct {
	ID       int64
	Host     string
	Stack    string
	Outcome  string
	Detail   string
	Started  string
	Finished string
}

type historyData struct {
	page
	Kind     string // "backups" | "upgrades"
	Backups  []runRow
	Upgrades []runRow
}

// scheduleRow is one read-only schedules table row.
type scheduleRow struct {
	ID             int64
	Host           string
	Stack          string // "" = host-wide schedule
	Cron           string
	RunOnNextStart bool
	Enabled        bool
	Created        string
}

type schedulesData struct {
	page
	Schedules []scheduleRow
}

// loginData is the login form's payload.
type loginData struct {
	page
}

// render executes one page template into a buffer first, so a template
// execution error is a clean 500 JSON response instead of a half-written
// page. (Execution errors are build-time-bug territory — the templates are
// fixed, the data is plain strings/ints — but the discipline is cheap.)
func (s *Server) render(w http.ResponseWriter, status int, name string, data any) {
	t, ok := s.tmpl[name]
	if !ok {
		writeError(w, http.StatusInternalServerError, "server: template "+name+" is not registered")
		return
	}
	var buf bytes.Buffer
	if err := t.ExecuteTemplate(&buf, "base", data); err != nil {
		writeError(w, http.StatusInternalServerError, "server: render "+name+": "+err.Error())
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = w.Write(buf.Bytes())
}

// handleStaticCSS serves the embedded stylesheet. It is public (the
// middleware exempts /static/): the login page links it before any cookie
// exists, and it carries no data.
func (s *Server) handleStaticCSS(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/css; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(styleCSS)
}

// handleLoginPage renders the login form. An already-authed browser is
// redirected to the hosts home — the form is only for signing in.
func (s *Server) handleLoginPage(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.authenticate(r); ok {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	s.render(w, http.StatusOK, "login.html", loginData{page: page{Title: "Sign in"}})
}

// handleLoginSubmit processes the login form (form-encoded, like every
// browser form — no JavaScript). Credentials verify against the same store
// the JSON login uses; a session is created and its token presented as the
// ctmgr_session cookie, then the browser is redirected to the hosts home.
// The failure message is the same generic one the JSON login uses, so the
// form never confirms which usernames exist.
func (s *Server) handleLoginSubmit(w http.ResponseWriter, r *http.Request) {
	// Login bodies are tiny; cap them so an oversized body is an error,
	// not a memory game (same cap as the JSON login).
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	// Every browser form post carries the urlencoded Content-Type; a body
	// that arrives without the header is still a form post (plain clients
	// omit it), so default it — ParseForm only reads a POST body when the
	// type says urlencoded, and an undeclared body would otherwise look
	// like an empty form.
	if r.Header.Get("Content-Type") == "" {
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if err := r.ParseForm(); err != nil {
		writeError(w, http.StatusBadRequest, "invalid form body")
		return
	}
	username := r.PostFormValue("username")
	password := r.PostFormValue("password")
	if username == "" || password == "" {
		// A parsed body with no credentials is malformed, not a failed
		// login — the same 400-on-malformed-body rule the JSON login
		// applies to an undecodable body.
		writeError(w, http.StatusBadRequest, "invalid form body")
		return
	}

	fail := func() {
		s.render(w, http.StatusUnauthorized, "login.html", loginData{page: page{
			Title: "Sign in",
			Flash: "invalid username or password",
		}})
	}

	u, err := s.store.GetUserByUsername(r.Context(), username)
	if err != nil {
		// Unknown username — or an unreadable store, same answer either
		// way. Pay the SAME argon2id cost a known user's verification pays,
		// against the per-process dummy hash (review L2, CWE-208): the
		// form must leak usernames no more through timing than through its
		// (already generic) flash message.
		if hash, derr := dummyPasswordHash(); derr == nil {
			_, _ = s.verifyLogin(hash, password)
		}
		fail() // unknown username and wrong password are indistinguishable
		return
	}
	ok, err := s.verifyLogin(u.PasswordHash, password)
	if err != nil {
		// A malformed stored hash is a data problem, not a login failure —
		// the detail goes to the daemon log, never to the form (review L3).
		s.internalError(w, "dashboard login: verify password for user "+u.Username, err)
		return
	}
	if !ok {
		fail()
		return
	}

	token, sess, err := s.store.NewSession(r.Context(), u.ID, store.DefaultSessionTTL)
	if err != nil {
		s.internalError(w, "dashboard login: create session for user "+u.Username, err)
		return
	}
	http.SetCookie(w, sessionCookie(token, sess.ExpiresAt))
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// handleLogoutPage processes the nav's logout button (a POST form). It
// deletes the presented session and expires the cookie, then lands the
// browser back on the login form.
func (s *Server) handleLogoutPage(w http.ResponseWriter, r *http.Request) {
	if token := cookieToken(r); token != "" {
		// Idempotent like the JSON logout; the middleware already proved
		// the session was valid for authenticated callers. A data-layer
		// failure is logged, never echoed (review L3).
		if err := s.store.DeleteSession(r.Context(), token); err != nil {
			s.internalError(w, "dashboard logout: delete session", err)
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
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

// handleHome renders the hosts home: one card per configured host (ADR-0012:
// the daemon serves EVERY host), sorted by name, each with a live stack
// count. A host that cannot be reached renders as an unreachable card — the
// home page never 500s over one dead host.
func (s *Server) handleHome(w http.ResponseWriter, r *http.Request) {
	data := homeData{
		page:     page{Title: "Hosts", Authed: true},
		RelWatch: s.cfg.Serve.RelWatch != nil && s.cfg.Serve.RelWatch.URL != "",
		Version:  s.Version,
	}
	for _, name := range slices.Sorted(maps.Keys(s.cfg.Hosts)) {
		hc := s.cfg.Hosts[name]
		card := hostCard{Name: name, Address: hc.Address, StacksDir: hc.StacksDir}
		run, err := s.dial(r.Context(), hc)
		if err == nil {
			var stacks []string
			stacks, err = core.DiscoverStacks(r.Context(), run, hc.StacksDir)
			_ = run.Close()
			if err == nil {
				card.Stacks = len(stacks)
				card.Reachable = true
			}
		}
		if !card.Reachable {
			card.Err = fmt.Sprintf("cannot reach host %q: %v", name, err)
		}
		data.Hosts = append(data.Hosts, card)
	}
	s.render(w, http.StatusOK, "home.html", data)
}

// handleHostPage renders one host's stack status table. Same library path
// as the API's per-host status views: cfg.HostView selects the host (an
// unknown name is a 404, consistent with the API), the SSH connection is
// made per request through the seam, and core.StackStatuses produces the
// rows the table renders. An SSH failure renders the error panel with HTTP
// 200 — never a 500.
func (s *Server) handleHostPage(w http.ResponseWriter, r *http.Request) {
	host := r.PathValue("host")
	view, err := s.cfg.HostView(host)
	if err != nil {
		writeError(w, http.StatusNotFound, err.Error())
		return
	}
	data := hostData{
		page:      page{Title: host, Authed: true},
		Host:      host,
		Address:   view.Host.Address,
		StacksDir: view.Host.StacksDir,
	}
	run, err := s.dial(r.Context(), view.Host)
	if err != nil {
		data.Err = fmt.Sprintf("cannot reach host %q: %v", host, err)
		s.render(w, http.StatusOK, "host.html", data)
		return
	}
	statuses, err := core.StackStatuses(r.Context(), run, view, "")
	_ = run.Close()
	if err != nil {
		data.Err = fmt.Sprintf("host %q: %v", host, err)
		s.render(w, http.StatusOK, "host.html", data)
		return
	}
	// RelWatch availability (pass 5, ADR-0013): ONE fetch for the whole
	// page, degrading to absent on any failure — the page renders the same
	// either way.
	rw := s.relwatchByStack(r.Context(), statuses)
	data.Statuses = toStackRows(statuses, rw)
	s.render(w, http.StatusOK, "host.html", data)
}

// toStackRows converts core statuses to the table rows. CONFIGURED and the
// ↳ details reuse cmd/status.go's cell semantics (that table is the
// reference; the logic is a dozen lines — duplicated with a pointer, not
// shared through cmd, which is the thin CLI layer). rw is the per-stack
// RelWatch projection (nil map = no availability anywhere: unconfigured,
// unreachable, or matched nothing).
func toStackRows(statuses []core.StackStatus, rw map[string]relwatchStack) []stackRow {
	rows := make([]stackRow, 0, len(statuses))
	for _, st := range statuses {
		details := make([]string, 0, 2+len(st.VarDetails))
		if st.Detail != "" {
			details = append(details, st.Detail)
		}
		if st.Note != "" {
			// The Note may carry several informational lines; each gets
			// its own ↳, exactly like the CLI table.
			details = append(details, strings.Split(st.Note, "\n")...)
		}
		details = append(details, st.VarDetails...)
		row := stackRow{
			Stack:      st.Stack,
			Configured: configuredCell(st),
			Running:    strings.Join(st.RunningTags(), ","),
			State:      st.State.String(),
			Class:      stateClass(st.State),
			Details:    details,
		}
		if rws, ok := rw[st.Stack]; ok {
			row.RelWatch = rws.Lines
		}
		rows = append(rows, row)
	}
	return rows
}

// configuredCell renders the CONFIGURED column: the IMG_TAG value when
// IMG_TAG is tracked (the v0.1.x form), otherwise every tracked variable as
// VAR=value (comma-separated, sorted order); "-" when unconfigured. Mirrors
// cmd/status.go's configuredCell byte-for-byte.
func configuredCell(st core.StackStatus) string {
	if !st.Configured {
		return "-"
	}
	for _, name := range st.TrackedVars {
		if name == "IMG_TAG" {
			return st.ConfiguredTag
		}
	}
	parts := make([]string, 0, len(st.TrackedVars))
	for _, name := range st.TrackedVars {
		parts = append(parts, name+"="+st.VarValues[name])
	}
	return strings.Join(parts, ", ")
}

// stateClass maps a core state to its CSS class.
func stateClass(st core.State) string {
	switch st {
	case core.StateOK:
		return "ok"
	case core.StateDrift:
		return "drift"
	case core.StateStopped:
		return "stopped"
	case core.StateUnconfigured:
		return "unconfigured"
	default:
		return "error"
	}
}

// handleHistoryBackupsPage renders the backup-run history from the store
// (read-only; rows stay empty until the scheduler's history-write wiring
// lands).
func (s *Server) handleHistoryBackupsPage(w http.ResponseWriter, r *http.Request) {
	runs, err := s.store.ListBackupRuns(r.Context())
	if err != nil {
		s.internalError(w, "dashboard: list backup runs", err)
		return
	}
	data := historyData{page: page{Title: "Backup history", Authed: true}, Kind: "backups"}
	for _, run := range runs {
		data.Backups = append(data.Backups, runRow{
			ID:       run.ID,
			Host:     run.Host,
			Stack:    run.Stack,
			Outcome:  run.Outcome,
			Detail:   run.Detail,
			Started:  fmtTime(run.StartedAt),
			Finished: fmtTime(run.FinishedAt),
		})
	}
	s.render(w, http.StatusOK, "history.html", data)
}

// handleHistoryUpgradesPage renders the upgrade-run history from the store
// (read-only; rows stay empty until the write wiring lands).
func (s *Server) handleHistoryUpgradesPage(w http.ResponseWriter, r *http.Request) {
	runs, err := s.store.ListUpgradeRuns(r.Context())
	if err != nil {
		s.internalError(w, "dashboard: list upgrade runs", err)
		return
	}
	data := historyData{page: page{Title: "Upgrade history", Authed: true}, Kind: "upgrades"}
	for _, run := range runs {
		data.Upgrades = append(data.Upgrades, runRow{
			ID:       run.ID,
			Host:     run.Host,
			Stack:    run.Stack,
			Outcome:  run.Outcome,
			Detail:   run.Detail,
			Started:  fmtTime(run.StartedAt),
			Finished: fmtTime(run.FinishedAt),
		})
	}
	s.render(w, http.StatusOK, "history.html", data)
}

// handleSchedulesPage renders the backup schedules read-only (ADR-0013's
// trust boundary: schedule CRUD arrives with the scheduler; the dashboard
// only lists).
func (s *Server) handleSchedulesPage(w http.ResponseWriter, r *http.Request) {
	schedules, err := s.store.ListSchedules(r.Context())
	if err != nil {
		s.internalError(w, "dashboard: list schedules", err)
		return
	}
	data := schedulesData{page: page{Title: "Schedules", Authed: true}}
	for _, sc := range schedules {
		row := scheduleRow{
			ID:             sc.ID,
			Host:           sc.Host,
			Cron:           sc.Cron,
			RunOnNextStart: sc.RunOnNextStart,
			Enabled:        sc.Enabled,
			Created:        fmtTime(sc.CreatedAt),
		}
		if sc.Stack != nil {
			row.Stack = *sc.Stack
		}
		data.Schedules = append(data.Schedules, row)
	}
	s.render(w, http.StatusOK, "schedules.html", data)
}

// fmtTime renders a store timestamp for the tables: local time, seconds
// precision (the tables are for humans; the API keeps RFC3339).
func fmtTime(t time.Time) string {
	return t.Local().Format("2006-01-02 15:04:05")
}
