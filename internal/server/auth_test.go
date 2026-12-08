package server

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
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
