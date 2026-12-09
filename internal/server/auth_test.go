package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/epiclabs-cc/ctmgr/internal/store"
)

func TestLoginSetsCookieAndToken(t *testing.T) {
	ts := newTestServer(t, testConfig(t))

	code, token, cookie := ts.login(t, "admin", "password123")
	if code != http.StatusOK {
		t.Fatalf("login = %d, want 200", code)
	}
	if token == "" {
		t.Fatal("login returned an empty token")
	}
	if cookie == nil {
		t.Fatal("login did not set the ctmgr_session cookie")
	}
	if cookie.Value != token {
		t.Errorf("cookie value != returned token (the dashboard and API share the credential)")
	}
	if !cookie.HttpOnly {
		t.Error("cookie is not HttpOnly")
	}
	if cookie.SameSite != http.SameSiteLaxMode {
		t.Errorf("cookie SameSite = %v, want Lax", cookie.SameSite)
	}
	if cookie.Path != "/" {
		t.Errorf("cookie Path = %q, want /", cookie.Path)
	}
	if cookie.Expires.IsZero() || cookie.Expires.Before(time.Now()) {
		t.Errorf("cookie expiry %v is not a future time", cookie.Expires)
	}

	// expires_at is RFC3339 and ~30 days out (the default TTL).
	var resp struct {
		ExpiresAt string `json:"expires_at"`
	}
	w := ts.do(t, http.MethodPost, "/api/v1/login", nil,
		`{"username":"admin","password":"password123"}`)
	decodeInto(t, w, &resp)
	exp, err := time.Parse(time.RFC3339, resp.ExpiresAt)
	if err != nil {
		t.Fatalf("expires_at %q is not RFC3339: %v", resp.ExpiresAt, err)
	}
	if d := time.Until(exp); d < 29*24*time.Hour || d > 31*24*time.Hour {
		t.Errorf("expires_at is %v from now, want ~30 days", d)
	}
}

func TestLoginRejectsBadCredentials(t *testing.T) {
	ts := newTestServer(t, testConfig(t))

	// Wrong password and unknown username are indistinguishable: same
	// status, same message — the endpoint never confirms which usernames
	// exist.
	for name, body := range map[string]string{
		"wrong password": `{"username":"admin","password":"wrong-password"}`,
		"unknown user":   `{"username":"nobody","password":"password123"}`,
	} {
		w := ts.do(t, http.MethodPost, "/api/v1/login", nil, body)
		if w.Code != http.StatusUnauthorized {
			t.Errorf("%s: login = %d, want 401", name, w.Code)
		}
		var resp errResponse
		decodeInto(t, w, &resp)
		if resp.Error != "invalid username or password" {
			t.Errorf("%s: error %q, want the generic message", name, resp.Error)
		}
	}
}

func TestLoginRejectsMalformedBody(t *testing.T) {
	ts := newTestServer(t, testConfig(t))
	w := ts.do(t, http.MethodPost, "/api/v1/login", nil, `{"username":`)
	if w.Code != http.StatusBadRequest {
		t.Errorf("malformed body = %d, want 400", w.Code)
	}
}

func TestLoginRequiresPost(t *testing.T) {
	// GET /api/v1/login does not exist as a route: it is not the login
	// bypass, so unauthenticated it is 401 (the middleware's answer), not
	// the handler.
	ts := newTestServer(t, testConfig(t))
	w := ts.do(t, http.MethodGet, "/api/v1/login", nil, "")
	if w.Code != http.StatusUnauthorized {
		t.Errorf("GET /api/v1/login = %d, want 401", w.Code)
	}
}

func TestAuthCookieAndBearerBothWork(t *testing.T) {
	ts := newTestServer(t, testConfig(t))
	_, token, cookie := ts.login(t, "admin", "password123")

	// Bearer-only clients (the API transport) work with no cookie.
	w := ts.do(t, http.MethodGet, "/api/v1/status", bearerHeader(token), "")
	if w.Code != http.StatusOK {
		t.Errorf("bearer-only GET /api/v1/status = %d, want 200", w.Code)
	}

	// Cookie-only clients (the dashboard transport) work with no header.
	w = ts.do(t, http.MethodGet, "/api/v1/status", cookieHeader(cookie), "")
	if w.Code != http.StatusOK {
		t.Errorf("cookie-only GET /api/v1/status = %d, want 200", w.Code)
	}
}

func TestUnauthenticated401JSON(t *testing.T) {
	ts := newTestServer(t, testConfig(t))
	for _, path := range []string{"/api/v1/status", "/api/v1/hosts", "/api/v1/schedules"} {
		w := ts.do(t, http.MethodGet, path, nil, "")
		if w.Code != http.StatusUnauthorized {
			t.Errorf("GET %s unauthenticated = %d, want 401", path, w.Code)
		}
		var resp errResponse
		decodeInto(t, w, &resp)
		if !strings.Contains(resp.Error, "/api/v1/login") {
			t.Errorf("GET %s: 401 body %q does not point at the login endpoint", path, resp.Error)
		}
	}
}

func TestBadCredentialForms401(t *testing.T) {
	ts := newTestServer(t, testConfig(t))
	for name, headers := range map[string]map[string]string{
		"malformed bearer":  {"Authorization": "Bearer"},
		"non-bearer scheme": {"Authorization": "Basic dXNlcjpwYXNz"},
		"wrong token":       bearerHeader("not-a-valid-token"),
		"expired session":   nil, // filled below
		"empty cookie":      {"Cookie": "ctmgr_session="},
	} {
		if name == "expired session" {
			// Backdated row: a negative TTL creates an already-expired
			// session; presenting its token must be 401.
			u, err := ts.st.GetUserByUsername(context.Background(), "admin")
			if err != nil {
				t.Fatalf("GetUserByUsername: %v", err)
			}
			token, _, err := ts.st.NewSession(context.Background(), u.ID, -time.Minute)
			if err != nil {
				t.Fatalf("NewSession (backdated): %v", err)
			}
			headers = bearerHeader(token)
		}
		w := ts.do(t, http.MethodGet, "/api/v1/status", headers, "")
		if w.Code != http.StatusUnauthorized {
			t.Errorf("%s: GET /api/v1/status = %d, want 401", name, w.Code)
		}
	}
}

func TestLogoutInvalidatesSession(t *testing.T) {
	ts := newTestServer(t, testConfig(t))
	_, token, cookie := ts.login(t, "admin", "password123")

	// Logout via bearer.
	lw := ts.do(t, http.MethodPost, "/api/v1/logout", bearerHeader(token), "")
	if lw.Code != http.StatusOK {
		t.Fatalf("logout = %d, want 200", lw.Code)
	}

	// The bearer credential is dead.
	w := ts.do(t, http.MethodGet, "/api/v1/status", bearerHeader(token), "")
	if w.Code != http.StatusUnauthorized {
		t.Errorf("status after logout (bearer) = %d, want 401", w.Code)
	}

	// The cookie credential shares the session — it is dead too.
	w = ts.do(t, http.MethodGet, "/api/v1/status", cookieHeader(cookie), "")
	if w.Code != http.StatusUnauthorized {
		t.Errorf("status after logout (cookie) = %d, want 401", w.Code)
	}

	// The logout response expires the cookie (checked on lw: the logout
	// recorder, not the later status responses).
	var cleared *http.Cookie
	for _, c := range lw.Result().Cookies() {
		if c.Name == cookieName {
			cleared = c
		}
	}
	if cleared == nil || cleared.MaxAge > -1 {
		t.Errorf("logout did not set an expiring ctmgr_session cookie: %+v", cleared)
	}
}

func TestLogoutWithCookie(t *testing.T) {
	ts := newTestServer(t, testConfig(t))
	_, token, cookie := ts.login(t, "admin", "password123")

	// Logout presented via the cookie transport also kills the (shared)
	// session, so the bearer stops working too.
	w := ts.do(t, http.MethodPost, "/api/v1/logout", cookieHeader(cookie), "")
	if w.Code != http.StatusOK {
		t.Fatalf("logout = %d, want 200", w.Code)
	}
	w = ts.do(t, http.MethodGet, "/api/v1/status", bearerHeader(token), "")
	if w.Code != http.StatusUnauthorized {
		t.Errorf("status after cookie logout = %d, want 401", w.Code)
	}
}

func TestSessionJSONErrorShape(t *testing.T) {
	// Every auth error is the same JSON envelope: {"error": "..."}.
	ts := newTestServer(t, testConfig(t))
	w := ts.do(t, http.MethodGet, "/api/v1/status", nil, "")
	var raw map[string]any
	if err := json.NewDecoder(w.Body).Decode(&raw); err != nil {
		t.Fatalf("401 body is not JSON: %v", err)
	}
	if _, ok := raw["error"]; !ok {
		t.Errorf("401 body %v has no error key", raw)
	}
	if len(raw) != 1 {
		t.Errorf("401 body has extra keys: %v", raw)
	}
}

// TestLoginUnknownUserRunsVerifierSeam pins the L2 timing-parity mechanism
// by INVOCATION, not by wall-clock measurement: an unknown username must
// pay the SAME argon2id verify cost a known username pays, so the
// verifyPassword seam is invoked exactly once with a well-formed
// standard-parameter argon2id$ hash (the per-process dummy hash) and the
// submitted password — a wrong-password login on a KNOWN username must run
// it exactly once too. The message parity itself is pinned by
// TestLoginRejectsBadCredentials.
func TestLoginUnknownUserRunsVerifierSeam(t *testing.T) {
	ts := newTestServer(t, testConfig(t))
	const dummyPrefix = "argon2id$v=19$m=65536,t=1,p=1$"

	var mu sync.Mutex
	var calls int
	var gotHash, gotPassword string
	ts.sv.verifyPassword = func(hash, password string) (bool, error) {
		mu.Lock()
		defer mu.Unlock()
		calls++
		gotHash, gotPassword = hash, password
		return false, nil
	}

	// Unknown username: the seam must fire exactly once, against the dummy
	// hash, with the submitted password.
	w := ts.do(t, http.MethodPost, "/api/v1/login", nil,
		`{"username":"nobody","password":"submission-guess"}`)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("unknown-username login = %d, want 401 (body %q)", w.Code, w.Body.String())
	}
	mu.Lock()
	if calls != 1 {
		t.Errorf("verifyPassword invocations on the unknown-username path = %d, want 1", calls)
	}
	if gotPassword != "submission-guess" {
		t.Errorf("seam received password %q, want the submitted one", gotPassword)
	}
	if !strings.HasPrefix(gotHash, dummyPrefix) {
		t.Errorf("seam received hash %q, want a well-formed %q… dummy hash", gotHash, dummyPrefix)
	}
	mu.Unlock()

	// Known username, wrong password: exactly one invocation too — both
	// branches pay the same cost.
	mu.Lock()
	calls = 0
	mu.Unlock()
	w = ts.do(t, http.MethodPost, "/api/v1/login", nil,
		`{"username":"admin","password":"wrong-password"}`)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("wrong-password login = %d, want 401 (body %q)", w.Code, w.Body.String())
	}
	mu.Lock()
	defer mu.Unlock()
	if calls != 1 {
		t.Errorf("verifyPassword invocations on the wrong-password path = %d, want 1", calls)
	}
}

// TestLoginCorruptHashInternalErrorOpacity pins the L3 500-opacity rule on
// the PUBLIC login surface: a corrupted stored password_hash is a data
// problem the handler must log and answer with the generic 500 — the
// response body carries no store:/driver/path fragments, and the captured
// SetLogf output carries the real detail for the operator. The corruption
// is done through a SECOND database/sql handle on the same file (the store
// registers the sqlite driver globally; the DSN reuses the store's pragma
// pattern with a short busy_timeout so the two handles never fight).
func TestLoginCorruptHashInternalErrorOpacity(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "ctmgr.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if _, err := st.CreateUser(context.Background(), "admin", "password123", true); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	sv, err := New(st, testConfig(t))
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	ts := &testServer{sv: sv, st: st, handler: sv.Handler()}

	var mu sync.Mutex
	var logLines []string
	sv.SetLogf(func(format string, args ...any) {
		mu.Lock()
		defer mu.Unlock()
		logLines = append(logLines, fmt.Sprintf(format, args...))
	})

	// Corrupt the stored hash via the second handle.
	db2, err := sql.Open("sqlite", "file:"+dbPath+"?_pragma=busy_timeout(500)")
	if err != nil {
		t.Fatalf("second handle open: %v", err)
	}
	if _, err := db2.Exec(`UPDATE users SET password_hash = 'corrupted' WHERE username = 'admin'`); err != nil {
		t.Fatalf("corrupt password_hash: %v", err)
	}
	if err := db2.Close(); err != nil {
		t.Fatalf("close second handle: %v", err)
	}

	w := ts.do(t, http.MethodPost, "/api/v1/login", nil,
		`{"username":"admin","password":"password123"}`)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("login with a corrupted hash = %d, want 500 (body %q)", w.Code, w.Body.String())
	}
	body := w.Body.String()
	var resp errResponse
	if err := json.Unmarshal([]byte(body), &resp); err != nil {
		t.Fatalf("500 body is not JSON: %v (%q)", err, body)
	}
	if resp.Error != "internal error; see the daemon log" {
		t.Errorf("500 error = %q, want the generic pointer", resp.Error)
	}
	// Opacity: no store-prefixed detail, no path fragments, no driver talk.
	for _, fragment := range []string{"store:", dbPath, dir, "sqlite", "argon2"} {
		if strings.Contains(body, fragment) {
			t.Errorf("500 body %q leaks the fragment %q", body, fragment)
		}
	}

	// The daemon log carries the detail instead.
	mu.Lock()
	defer mu.Unlock()
	joined := strings.Join(logLines, "\n")
	if !strings.Contains(joined, "login: verify password for user admin") {
		t.Errorf("log output %q does not name the failed operation", joined)
	}
	if !strings.Contains(joined, "malformed password hash") {
		t.Errorf("log output %q does not carry the failure detail", joined)
	}
}
