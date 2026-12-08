package server

// dashboard_test.go covers the pass-3 server-rendered dashboard (ADR-0013).
//
// RULE CHANGE vs pass 2, pinned here deliberately: the dashboard's known
// surfaces ("/", /dashboard/...) used to answer 501 with a "pass 3" note —
// pass 3 landed them, so they now answer 200 with a real HTML page (the
// 501-pinning test was removed from server_test.go). The REST of the rule
// is unchanged: unknown paths are still 404 (TestUnknownPathsStill404
// below), and anonymous browsers are now REDIRECTED to the login form
// (303) instead of getting the bare 401 JSON both transports shared in
// pass 2 (the JSON API keeps its 401 JSON — TestUnauthenticated401JSON in
// auth_test.go pins that).
//
// SSH discipline: the cannedRunner injected through the Server's connect
// seam (the ADR-0008 fake-runner pattern, same as core's unit tests) makes
// the live views render from fixture data without any SSH; the failure
// tests reuse the established injected-failing-endpoint pattern (the test
// config's host is a dial-to-nowhere 127.0.0.1:1, so ssh.Connect fails
// fast) plus a canned runner with a failing probe.

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/epiclabs-cc/ctmgr/internal/config"
	"github.com/epiclabs-cc/ctmgr/internal/ssh"
)

// stackFixture is one stack's canned probe answers: the .env content, the
// compose-variable grep output, and the `docker compose ps -a --format
// json` output.
type stackFixture struct {
	env      string
	usedVars string
	ps       string
}

// cannedRunner is the canned ssh.Runner the dashboard tests inject through
// the Server's connect seam. It routes each remote command by its probe
// marker (ls / compose-file probe / grep / cat / docker compose) and the
// stack directory the command touches — the same idea as core's
// exact-match fakeRunner, keyed by stack so one fixture serves a whole
// host. An unexpected command is an error, so a routing bug in the fixture
// can never silently fake a pass.
type cannedRunner struct {
	stacks map[string]stackFixture
	// failLs non-empty: the stacks-dir probe fails with that stderr (the
	// discovery-error path).
	failLs string
}

func newCannedRunner() *cannedRunner {
	return &cannedRunner{stacks: map[string]stackFixture{}}
}

func (c *cannedRunner) add(name string, fx stackFixture) *cannedRunner {
	c.stacks[name] = fx
	return c
}

func (c *cannedRunner) Run(_ context.Context, cmd string) (ssh.Result, error) {
	switch {
	case strings.HasPrefix(cmd, "ls -1 "):
		if c.failLs != "" {
			return ssh.Result{ExitCode: 1, Stderr: c.failLs}, nil
		}
		var b strings.Builder
		for name := range c.stacks {
			b.WriteString(name + "\n")
		}
		return ssh.Result{ExitCode: 0, Stdout: b.String()}, nil
	case strings.Contains(cmd, "if [ -f "):
		// The compose-file probe: every known stack answers "compose.yml";
		// an unknown directory answers nothing (skipped candidate).
		if _, ok := c.byStack(cmd); ok {
			return ssh.Result{ExitCode: 0, Stdout: "compose.yml\n"}, nil
		}
		return ssh.Result{ExitCode: 0}, nil
	case strings.Contains(cmd, "grep -oE "):
		fx, _ := c.byStack(cmd)
		return ssh.Result{ExitCode: 0, Stdout: fx.usedVars}, nil
	case strings.Contains(cmd, "cat "):
		fx, _ := c.byStack(cmd)
		return ssh.Result{ExitCode: 0, Stdout: fx.env}, nil
	case strings.Contains(cmd, "docker compose "):
		fx, _ := c.byStack(cmd)
		return ssh.Result{ExitCode: 0, Stdout: fx.ps}, nil
	default:
		return ssh.Result{}, fmt.Errorf("cannedRunner: unexpected command: %s", cmd)
	}
}

func (c *cannedRunner) Stream(_ context.Context, cmd string, _ io.Writer) (ssh.Result, error) {
	return ssh.Result{}, fmt.Errorf("cannedRunner: unexpected Stream call: %s", cmd)
}

func (c *cannedRunner) Close() error { return nil }

// byStack finds the fixture whose stack name the command mentions (the
// remote commands always embed the stack's directory path). The path is
// matched two ways: `name+"/"` covers the commands that append something
// after the directory (the compose-file probe, the grep, the .env cat),
// and `name+"'"` covers the probes that end the quoted directory itself —
// core's docker-compose command cds into the quoted dir and passes the
// RELATIVE compose file, so the ps output shows only `containers/web'`,
// never `web/`.
func (c *cannedRunner) byStack(cmd string) (stackFixture, bool) {
	for name, fx := range c.stacks {
		if strings.Contains(cmd, name+"/") || strings.Contains(cmd, name+"'") {
			return fx, true
		}
	}
	return stackFixture{}, false
}

// statusFixture builds the four-stack canned host the host-page tests
// render: web runs the configured tag (OK), api runs an older tag (DRIFT),
// app is a multi-var stack with an unsatisfied IMG_TAG_DB (per-var ↳
// details), cache is stopped (STOPPED with the last-run image shown).
func statusFixture() *cannedRunner {
	return newCannedRunner().
		add("web", stackFixture{
			env:      "IMG_TAG=1.0\n",
			usedVars: "${IMG_TAG}\n",
			ps:       `[{"Service":"app","Image":"web:1.0","State":"running"}]`,
		}).
		add("api", stackFixture{
			env:      "IMG_TAG=2.0\n",
			usedVars: "${IMG_TAG}\n",
			ps:       `[{"Service":"app","Image":"api:1.9","State":"running"}]`,
		}).
		add("app", stackFixture{
			env:      "IMG_TAG=3.0\nIMG_TAG_DB=16.4\n",
			usedVars: "${IMG_TAG}\n${IMG_TAG_DB}\n",
			ps:       `[{"Service":"app","Image":"app:3.0","State":"running"},{"Service":"db","Image":"postgres:15.2","State":"running"}]`,
		}).
		add("cache", stackFixture{
			env:      "IMG_TAG=1.2\n",
			usedVars: "${IMG_TAG}\n",
			ps:       `[{"Service":"cache","Image":"redis:1.1","State":"exited"}]`,
		})
}

// withCannedRunner builds a test server whose connect seam injects cr —
// the dashboard's live views then render from fixture data, no SSH.
func withCannedRunner(t *testing.T, cr *cannedRunner) *testServer {
	t.Helper()
	ts := newTestServer(t, testConfig(t))
	ts.sv.connect = func(_ context.Context, _ config.HostConfig) (runnerCloser, error) {
		return cr, nil
	}
	return ts
}

// loginCookie logs in and returns just the session cookie.
func loginCookie(t *testing.T, ts *testServer) *http.Cookie {
	t.Helper()
	_, _, cookie := ts.login(t, "admin", "password123")
	if cookie == nil {
		t.Fatal("login did not set the ctmgr_session cookie")
	}
	return cookie
}

// assertHTML checks the common dashboard-page shape: 200, HTML content
// type, the CSP posture, and the base layout markers.
func assertHTML(t *testing.T, w *httptest.ResponseRecorder) {
	t.Helper()
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %q)", w.Code, w.Body.String())
	}
	if ct := w.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
		t.Errorf("Content-Type = %q, want text/html", ct)
	}
	if csp := w.Header().Get("Content-Security-Policy"); csp != "default-src 'self'" {
		t.Errorf("Content-Security-Policy = %q, want %q", csp, "default-src 'self'")
	}
	if w.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Error("X-Content-Type-Options not set")
	}
}

// --- login form ---------------------------------------------------------

func TestLoginFormRenders(t *testing.T) {
	ts := newTestServer(t, testConfig(t))
	w := ts.do(t, http.MethodGet, "/login", nil, "")
	assertHTML(t, w)
	body := w.Body.String()
	if !strings.Contains(body, `action="/login"`) {
		t.Errorf("login page has no form posting to /login: %s", body)
	}
	if !strings.Contains(body, `href="/static/style.css"`) {
		t.Error("login page does not link the static stylesheet")
	}
	if strings.Contains(body, `action="/logout"`) {
		t.Error("the anonymous login page shows the logout form (nav must be gated)")
	}
	// The nav's links are gated too — an anonymous visitor gets the form,
	// not links that would bounce straight back here.
	if strings.Contains(body, `href="/dashboard/schedules"`) {
		t.Error("the anonymous login page shows the authed nav links")
	}
}

func TestLoginPageRedirectsAuthed(t *testing.T) {
	ts := newTestServer(t, testConfig(t))
	cookie := loginCookie(t, ts)
	w := ts.do(t, http.MethodGet, "/login", cookieHeader(cookie), "")
	if w.Code != http.StatusSeeOther {
		t.Errorf("GET /login authed = %d, want 303", w.Code)
	}
	if loc := w.Header().Get("Location"); loc != "/" {
		t.Errorf("redirect Location = %q, want /", loc)
	}
}

func TestLoginFormLoginFlow(t *testing.T) {
	ts := newTestServer(t, testConfig(t))

	// Good credentials: 303 to the hosts home, cookie set, and the cookie
	// then opens the dashboard.
	w := ts.do(t, http.MethodPost, "/login", nil, "username=admin&password=password123")
	if w.Code != http.StatusSeeOther {
		t.Fatalf("POST /login = %d, want 303 (body %q)", w.Code, w.Body.String())
	}
	if loc := w.Header().Get("Location"); loc != "/" {
		t.Errorf("redirect Location = %q, want /", loc)
	}
	var cookie *http.Cookie
	for _, c := range w.Result().Cookies() {
		if c.Name == cookieName {
			cookie = c
		}
	}
	if cookie == nil || cookie.Value == "" {
		t.Fatal("the form login did not set the ctmgr_session cookie")
	}
	if !cookie.HttpOnly || cookie.SameSite != http.SameSiteLaxMode {
		t.Errorf("form-login cookie flags wrong: %+v", cookie)
	}
	hw := ts.do(t, http.MethodGet, "/", cookieHeader(cookie), "")
	assertHTML(t, hw)
	if !strings.Contains(hw.Body.String(), "default") {
		t.Error("the cookie from the form login did not open the hosts home")
	}

	// Wrong password: the form re-renders with the generic flash (the same
	// message the JSON login uses — the form never confirms usernames) and
	// NO cookie is set.
	w = ts.do(t, http.MethodPost, "/login", nil, "username=admin&password=wrong")
	if w.Code != http.StatusUnauthorized {
		t.Errorf("bad-credentials POST /login = %d, want 401", w.Code)
	}
	if !strings.Contains(w.Body.String(), "invalid username or password") {
		t.Error("bad-credentials page does not carry the generic flash")
	}
	for _, c := range w.Result().Cookies() {
		if c.Name == cookieName && c.Value != "" {
			t.Errorf("bad-credentials login set a session cookie: %+v", c)
		}
	}

	// Unknown username is indistinguishable from a wrong password.
	w = ts.do(t, http.MethodPost, "/login", nil, "username=nobody&password=whatever")
	if w.Code != http.StatusUnauthorized || !strings.Contains(w.Body.String(), "invalid username or password") {
		t.Errorf("unknown-user login = %d, want the same generic 401", w.Code)
	}

	// Malformed body: 400.
	w = ts.do(t, http.MethodPost, "/login", nil, "\x00not-a-form")
	if w.Code != http.StatusBadRequest {
		t.Errorf("malformed form body = %d, want 400", w.Code)
	}
}

// --- auth: anonymous → redirect to /login (the pass-3 rule change) ------

func TestAnonymousDashboardRedirects(t *testing.T) {
	ts := newTestServer(t, testConfig(t))
	// The pass-2 middleware answered 401 JSON for every anonymous request;
	// with the login page in place, dashboard surfaces redirect to it.
	// POST /logout is included: an expired browser clicking Log out lands
	// on the form instead of a JSON error.
	for _, tc := range []struct {
		method, path string
	}{
		{http.MethodGet, "/"},
		{http.MethodGet, "/dashboard/hosts/default"},
		{http.MethodGet, "/dashboard/history/backups"},
		{http.MethodGet, "/dashboard/history/upgrades"},
		{http.MethodGet, "/dashboard/schedules"},
		{http.MethodPost, "/logout"},
	} {
		w := ts.do(t, tc.method, tc.path, nil, "")
		if w.Code != http.StatusSeeOther {
			t.Errorf("anonymous %s %s = %d, want 303", tc.method, tc.path, w.Code)
		}
		if loc := w.Header().Get("Location"); loc != "/login" {
			t.Errorf("anonymous %s %s redirects to %q, want /login", tc.method, tc.path, loc)
		}
	}
}

// --- the implemented surfaces answer 200 (replacing the 501 pins) -------

func TestDashboardSurfacesRender(t *testing.T) {
	ts := withCannedRunner(t, statusFixture())
	cookie := loginCookie(t, ts)

	w := ts.do(t, http.MethodGet, "/", cookieHeader(cookie), "")
	assertHTML(t, w)
	body := w.Body.String()
	if !strings.Contains(body, "default") || !strings.Contains(body, "127.0.0.1:1") {
		t.Errorf("hosts home does not show the configured host card: %s", body)
	}
	if !strings.Contains(body, "4 stacks") {
		t.Errorf("hosts home does not show the live stack count: %s", body)
	}
	if !strings.Contains(body, `href="/dashboard/hosts/default"`) {
		t.Errorf("host card does not link the host page: %s", body)
	}
	// RelWatch availability placeholder: the flag only, never the token.
	if !strings.Contains(body, "RelWatch: not configured") {
		t.Errorf("home does not show the RelWatch placeholder: %s", body)
	}
	if !strings.Contains(body, `action="/logout"`) {
		t.Error("the authed nav does not carry the logout form")
	}

	for _, path := range []string{
		"/dashboard/history/backups",
		"/dashboard/history/upgrades",
		"/dashboard/schedules",
	} {
		w := ts.do(t, http.MethodGet, path, cookieHeader(cookie), "")
		assertHTML(t, w)
		if !strings.Contains(w.Body.String(), "empty") {
			t.Errorf("GET %s: page does not render its empty state", path)
		}
	}
}

// TestBearerTransportOnDashboard: one token, two transports — the API
// bearer also opens dashboard pages (the same session, ADR-0013).
func TestBearerTransportOnDashboard(t *testing.T) {
	ts := withCannedRunner(t, statusFixture())
	_, token, _ := ts.login(t, "admin", "password123")
	w := ts.do(t, http.MethodGet, "/", bearerHeader(token), "")
	assertHTML(t, w)
}

// --- host page: the status table renders the CLI's status semantics -----

func TestHostPageRendersStatusRows(t *testing.T) {
	ts := withCannedRunner(t, statusFixture())
	cookie := loginCookie(t, ts)

	w := ts.do(t, http.MethodGet, "/dashboard/hosts/default", cookieHeader(cookie), "")
	assertHTML(t, w)
	body := w.Body.String()

	// All four stacks, with the CONFIGURED cells (cmd/status.go's cell
	// semantics: IMG_TAG value for pure-IMG_TAG stacks) and RUNNING tags.
	for _, want := range []string{
		"<td>Stack</td>", "<td>Configured</td>", "<td>Running</td>", "<td>State</td>",
		"web", "api", "app", "cache",
		"<td>1.0</td>", "<td>2.0</td>", "<td>3.0</td>", "<td>1.2</td>",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("host page body misses %q", want)
		}
	}

	// State semantics reused from core: OK, DRIFT (running mismatch), and
	// STOPPED (its own state, last-run image in the RUNNING column).
	if !strings.Contains(body, `class="badge ok">OK<`) {
		t.Error("no OK badge rendered")
	}
	if !strings.Contains(body, `class="badge drift">DRIFT<`) {
		t.Error("no DRIFT badge rendered for the running-mismatch stack")
	}
	if !strings.Contains(body, `class="badge stopped">STOPPED<`) {
		t.Error("no STOPPED badge for the stopped stack")
	}

	// ↳ details: the DRIFT row's detail, and the STOPPED row's detail.
	if !strings.Contains(body, "↳ no running image ends in :2.0") {
		t.Error("DRIFT detail line missing")
	}
	if !strings.Contains(body, "↳ no running containers (stack stopped); last image: 1.1") {
		t.Error("STOPPED detail line missing")
	}

	// Per-var ↳ details for the multi-var stack: the unsatisfied
	// IMG_TAG_DB gets its own line.
	if !strings.Contains(body, "↳ IMG_TAG_DB=16.4: no running image ends in :16.4") {
		t.Error("per-var detail line missing for the unsatisfied tracked var")
	}
	if strings.Contains(body, "↳ IMG_TAG=3.0:") {
		t.Error("IMG_TAG got a per-var line (the CONFIGURED column already shows it)")
	}

	// The RUNNING column of the stopped stack shows the last-run image's
	// tag (1.1), not nothing.
	if !strings.Contains(body, "<td>1.1</td>") {
		t.Error("STOPPED row's RUNNING column does not show the last-run tag")
	}
}

// TestHostPageEscapesStackNames: stack names are REMOTE-derived (the `ls`
// output), so the table must escape them — html/template's auto-escaping,
// verified with a hostile name.
func TestHostPageEscapesStackNames(t *testing.T) {
	cr := newCannedRunner().add("<script>alert(1)</script>", stackFixture{
		env:      "IMG_TAG=9.9\n",
		usedVars: "${IMG_TAG}\n",
		ps:       `[{"Service":"s","Image":"x:9.9","State":"running"}]`,
	})
	ts := withCannedRunner(t, cr)
	cookie := loginCookie(t, ts)

	w := ts.do(t, http.MethodGet, "/dashboard/hosts/default", cookieHeader(cookie), "")
	assertHTML(t, w)
	body := w.Body.String()
	if strings.Contains(body, "<script>") {
		t.Errorf("host page renders an unescaped remote stack name: %s", body)
	}
	if !strings.Contains(body, "&lt;script&gt;alert(1)&lt;/script&gt;") {
		t.Error("host page does not render the hostile name escaped")
	}
}

// --- host page: SSH failures are error panels, never a 500 --------------

func TestHostPageSSHConnectFailureRendersErrorPanel(t *testing.T) {
	// No seam override: the default testConfig's host is the established
	// injected-failing endpoint (dial-to-nowhere 127.0.0.1:1), so the
	// per-request SSH connect fails fast.
	ts := newTestServer(t, testConfig(t))
	cookie := loginCookie(t, ts)

	w := ts.do(t, http.MethodGet, "/dashboard/hosts/default", cookieHeader(cookie), "")
	assertHTML(t, w)
	body := w.Body.String()
	if !strings.Contains(body, "cannot reach host") {
		t.Errorf("host page does not render the connect-failure panel: %s", body)
	}
	if strings.Contains(body, "<table") {
		t.Error("a failed host renders a status table")
	}
	// The nav still works on a failed host page (the page itself is fine).
	if !strings.Contains(body, `action="/logout"`) {
		t.Error("error panel page lost the nav")
	}

	// The home page likewise degrades per host: an unreachable card, never
	// a 500.
	hw := ts.do(t, http.MethodGet, "/", cookieHeader(cookie), "")
	assertHTML(t, hw)
	if !strings.Contains(hw.Body.String(), "unreachable") {
		t.Errorf("hosts home does not render the unreachable card: %s", hw.Body.String())
	}
}

func TestHostPageDiscoveryFailureRendersErrorPanel(t *testing.T) {
	// The connect succeeds but the stacks-dir probe fails (ls exit 1): the
	// status layer's error surfaces as the error panel, still never 500.
	cr := newCannedRunner()
	cr.failLs = "no such directory"
	ts := withCannedRunner(t, cr)
	cookie := loginCookie(t, ts)

	w := ts.do(t, http.MethodGet, "/dashboard/hosts/default", cookieHeader(cookie), "")
	assertHTML(t, w)
	if !strings.Contains(w.Body.String(), "ls containers failed with exit code 1 (stderr: no such directory)") {
		t.Errorf("discovery failure not rendered as the error panel: %s", w.Body.String())
	}
}

func TestHostPageUnknownHost404(t *testing.T) {
	ts := withCannedRunner(t, statusFixture())
	cookie := loginCookie(t, ts)
	w := ts.do(t, http.MethodGet, "/dashboard/hosts/nowhere", cookieHeader(cookie), "")
	if w.Code != http.StatusNotFound {
		t.Errorf("unknown host page = %d, want 404 (same answer as the API)", w.Code)
	}
}

// --- logout --------------------------------------------------------------

func TestLogoutNavFormFlow(t *testing.T) {
	ts := withCannedRunner(t, statusFixture())
	cookie := loginCookie(t, ts)

	// The nav carries the logout POST form (the trust boundary means there
	// are NO other buttons — no upgrade, no rollback; the only POST the
	// dashboard performs besides login is logout).
	w := ts.do(t, http.MethodGet, "/", cookieHeader(cookie), "")
	if !strings.Contains(w.Body.String(), `<form class="logout" method="post" action="/logout">`) {
		t.Errorf("nav has no logout form: %s", w.Body.String())
	}

	// The form posts and lands on the login form, cookie expired.
	lw := ts.do(t, http.MethodPost, "/logout", cookieHeader(cookie), "")
	if lw.Code != http.StatusSeeOther {
		t.Fatalf("POST /logout = %d, want 303", lw.Code)
	}
	if loc := lw.Header().Get("Location"); loc != "/login" {
		t.Errorf("logout redirects to %q, want /login", loc)
	}
	var cleared *http.Cookie
	for _, c := range lw.Result().Cookies() {
		if c.Name == cookieName {
			cleared = c
		}
	}
	if cleared == nil || cleared.MaxAge > -1 {
		t.Errorf("logout did not expire the ctmgr_session cookie: %+v", cleared)
	}

	// The session is dead: the dashboard redirects to /login again.
	w = ts.do(t, http.MethodGet, "/", cookieHeader(cookie), "")
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/login" {
		t.Errorf("dashboard after logout = %d %q, want 303 to /login", w.Code, w.Header().Get("Location"))
	}
}

// --- history + schedules: store-backed pages -----------------------------
//
// The store has READ APIs only in v0.3.0 (the history-write wiring lands
// with scheduling), so the fixture-data rendering below goes through the
// parsed templates directly — exactly what the handlers feed them.

func TestHistoryRowsRenderFromFixtureData(t *testing.T) {
	ts := newTestServer(t, testConfig(t))

	data := historyData{page: page{Title: "Backup history", Authed: true}, Kind: "backups"}
	data.Backups = []runRow{{
		ID: 3, Host: "default", Stack: "web", Outcome: "ok",
		Detail:  "tarball pulled and verified",
		Started: "2026-12-08 10:00:00", Finished: "2026-12-08 10:00:09",
	}}
	var buf bytes.Buffer
	if err := ts.sv.tmpl["history.html"].ExecuteTemplate(&buf, "base", data); err != nil {
		t.Fatalf("render history.html: %v", err)
	}
	body := buf.String()
	for _, want := range []string{
		"<td>3</td>", "<td>default</td>", "<td>web</td>", "<td>ok</td>",
		"2026-12-08 10:00:00", "↳ tarball pulled and verified",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("backup history table misses %q", want)
		}
	}

	data = historyData{page: page{Title: "Upgrade history", Authed: true}, Kind: "upgrades"}
	data.Upgrades = []runRow{{
		ID: 7, Host: "default", Stack: "api", Outcome: "failed",
		Detail:  "pull failed; .env restored from the sidecar",
		Started: "2026-12-08 11:30:00", Finished: "2026-12-08 11:30:04",
	}}
	buf.Reset()
	if err := ts.sv.tmpl["history.html"].ExecuteTemplate(&buf, "base", data); err != nil {
		t.Fatalf("render history.html (upgrades): %v", err)
	}
	body = buf.String()
	if !strings.Contains(body, "<td>api</td>") || !strings.Contains(body, "<td>failed</td>") {
		t.Errorf("upgrade history table misses the row cells: %s", body)
	}
	if !strings.Contains(body, "↳ pull failed; .env restored from the sidecar") {
		t.Error("upgrade history table misses the detail line")
	}
}

func TestScheduleRowsRenderFromFixtureData(t *testing.T) {
	ts := newTestServer(t, testConfig(t))

	stack := "web"
	data := schedulesData{page: page{Title: "Schedules", Authed: true}}
	data.Schedules = []scheduleRow{
		{ID: 1, Host: "default", Stack: stack, Cron: "0 4 * * *", Enabled: true, Created: "2026-12-08 09:00:00"},
		{ID: 2, Host: "default", Cron: "30 3 * * 0", RunOnNextStart: true, Enabled: false, Created: "2026-12-08 09:05:00"},
	}
	var buf bytes.Buffer
	if err := ts.sv.tmpl["schedules.html"].ExecuteTemplate(&buf, "base", data); err != nil {
		t.Fatalf("render schedules.html: %v", err)
	}
	body := buf.String()
	for _, want := range []string{
		"<td>web</td>", "<code>0 4 * * *</code>", "host-wide", "<code>30 3 * * 0</code>",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("schedules table misses %q", want)
		}
	}
	if !strings.Contains(body, `<span class="meta">host-wide</span>`) {
		t.Errorf("host-wide schedule (NULL stack) not rendered as host-wide: %s", body)
	}
}

// --- the pinned unknown-path rule survives pass 3 ------------------------

func TestUnknownPathsStill404(t *testing.T) {
	// Pass 2 pinned: known dashboard surfaces 501, unknown paths 404 JSON.
	// Pass 3 turned the 501s into real pages; the 404 rule for unknown
	// paths is UNCHANGED — a typo never masquerades as the dashboard, and
	// unknown /api/ routes are 404 too (never dashboard).
	ts := withCannedRunner(t, statusFixture())
	_, token, _ := ts.login(t, "admin", "password123")

	for _, path := range []string{
		"/definitely-not-here",
		"/dashboard",
		"/dashboard/nope",
		"/dashboard/hosts", // the host name is part of the route
		"/api/v1/nope",
		"/api/v1/hosts/nope/deeper",
	} {
		w := ts.do(t, http.MethodGet, path, bearerHeader(token), "")
		if w.Code != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404", path, w.Code)
		}
		var resp errResponse
		decodeInto(t, w, &resp)
		if resp.Error == "" {
			t.Errorf("GET %s: 404 body has no error field", path)
		}
	}
}

// --- public static stylesheet --------------------------------------------

func TestStaticCSSIsPublic(t *testing.T) {
	ts := newTestServer(t, testConfig(t))
	// No session: the stylesheet must style the login page that issues
	// the first cookie.
	w := ts.do(t, http.MethodGet, "/static/style.css", nil, "")
	if w.Code != http.StatusOK {
		t.Fatalf("GET /static/style.css = %d, want 200", w.Code)
	}
	if ct := w.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/css") {
		t.Errorf("Content-Type = %q, want text/css", ct)
	}
	if !strings.Contains(w.Body.String(), "body {") {
		t.Error("stylesheet body missing")
	}
	// Unknown static paths are still 404 (the prefix exemption is not a
	// file server).
	w = ts.do(t, http.MethodGet, "/static/../server.go", nil, "")
	if w.Code != http.StatusNotFound {
		t.Errorf("GET /static/../server.go = %d, want 404", w.Code)
	}
}
