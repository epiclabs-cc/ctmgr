package server

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	xcrypto "golang.org/x/crypto/ssh"

	"github.com/epiclabs-cc/ctmgr/internal/config"
	"github.com/epiclabs-cc/ctmgr/internal/store"
)

// The server tests run against a hand-built legacy single-host config
// (ADR-0012's normalized form) whose SSH address is a dial-to-nowhere
// (127.0.0.1:1): the connect fails fast with connection refused, so the
// stacks/status routes' 502 path is exercised without any SSH server. The
// key and known_hosts files must be REAL (ssh.Connect reads the key and
// parses the known_hosts before dialing), so each test writes throwaway
// ones — same trick as the cmd package's hostsel tests.

// testServer bundles one authenticated test daemon: store, server, handler.
type testServer struct {
	sv      *Server
	st      *store.Store
	handler http.Handler
}

// newTestServer opens a temp store, seeds one admin, and builds the server
// over cfg.
func newTestServer(t *testing.T, cfg config.Config) *testServer {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "ctmgr.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if _, err := st.CreateUser(context.Background(), "admin", "password123", true); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	sv, err := New(st, cfg)
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	return &testServer{sv: sv, st: st, handler: sv.Handler()}
}

// testConfig builds a legacy single-host config (one implicit "default"
// host, hand-built the way config.Load normalizes it) with a real key and
// an empty known_hosts file.
func testConfig(t *testing.T) config.Config {
	t.Helper()
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "id_ed25519")
	khPath := filepath.Join(dir, "kh")

	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	block, err := xcrypto.MarshalPrivateKey(priv, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := writeFile(keyPath, pem.EncodeToMemory(block)); err != nil {
		t.Fatal(err)
	}
	// An empty known_hosts is fine: the hostkey callback is constructed
	// before dialing, and an empty file parses; the dial itself fails first.
	if err := writeFile(khPath, nil); err != nil {
		t.Fatal(err)
	}

	hc := config.HostConfig{
		Address:    "127.0.0.1:1",
		User:       "ctmgr",
		Key:        keyPath,
		KnownHosts: khPath,
		StacksDir:  "containers",
	}
	return config.Config{
		Host:  hc,
		Hosts: map[string]config.HostConfig{"default": hc},
	}
}

// writeFile is os.WriteFile with 0600 for the throwaway key material.
func writeFile(path string, data []byte) error {
	return os.WriteFile(path, data, 0o600)
}

// do runs one request through the handler and returns the recorder.
func (ts *testServer) do(t *testing.T, method, target string, headers map[string]string, body string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(method, target, strings.NewReader(body))
	// The Host-header allowlist (review H1) answers 421 to every Host
	// outside the default set. httptest.NewRequest defaults a path-only
	// target's Host to "example.com", which is NOT in that set — so a
	// path-only target is addressed the way a local client does: the
	// daemon's loopback listen (config.DefaultServeListen), which the
	// guard allows. Full-URL targets keep their URL's host: tests that
	// pin the guard's behaviour set the Host on purpose.
	if !strings.Contains(target, "://") {
		r.Host = "127.0.0.1:8080"
	}
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	ts.handler.ServeHTTP(w, r)
	return w
}

// login runs the login flow and returns (status, raw token, cookie set).
func (ts *testServer) login(t *testing.T, username, password string) (int, string, *http.Cookie) {
	t.Helper()
	w := ts.do(t, http.MethodPost, "/api/v1/login", nil,
		`{"username":`+jsonString(username)+`,"password":`+jsonString(password)+`}`)
	var resp struct {
		Token     string `json:"token"`
		ExpiresAt string `json:"expires_at"`
		Error     string `json:"error"`
	}
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatalf("decode login response (status %d): %v", w.Code, err)
	}
	var cookie *http.Cookie
	for _, c := range w.Result().Cookies() {
		if c.Name == cookieName {
			cookie = c
		}
	}
	return w.Code, resp.Token, cookie
}

// bearerHeader is the Authorization header for a token.
func bearerHeader(token string) map[string]string {
	return map[string]string{"Authorization": "Bearer " + token}
}

// cookieHeader is the Cookie header for a session cookie.
func cookieHeader(c *http.Cookie) map[string]string {
	return map[string]string{"Cookie": c.Name + "=" + c.Value}
}

// jsonString JSON-encodes a plain string for inline body building.
func jsonString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// decodeInto decodes the response body into v, failing the test on error.
func decodeInto(t *testing.T, w *httptest.ResponseRecorder, v any) {
	t.Helper()
	if err := json.NewDecoder(w.Body).Decode(v); err != nil {
		t.Fatalf("decode response (status %d, body %q): %v", w.Code, w.Body.String(), err)
	}
}

func TestNewRefusesZeroUsers(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "ctmgr.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	_, err = New(st, testConfig(t))
	if err == nil {
		t.Fatal("New over a user-less store = nil error, want refusal")
	}
	if !strings.Contains(err.Error(), "ctmgr user add <username> --admin") {
		t.Errorf("refusal error %q does not carry the bootstrap instruction", err)
	}
}

func TestUnknownPathJSON404(t *testing.T) {
	ts := newTestServer(t, testConfig(t))
	_, token, _ := ts.login(t, "admin", "password123")

	for _, path := range []string{"/definitely-not-here", "/api/v1/nope", "/api/v1/hosts/nope/deeper"} {
		w := ts.do(t, http.MethodGet, path, bearerHeader(token), "")
		if w.Code != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404", path, w.Code)
		}
		var resp errResponse
		decodeInto(t, w, &resp)
		if resp.Error == "" {
			t.Errorf("GET %s: 404 body has no error field", path)
		}
		if w.Header().Get("Content-Type") != "application/json" {
			t.Errorf("GET %s: Content-Type %q, want application/json", path, w.Header().Get("Content-Type"))
		}
	}
}

// TestDashboardPass2Placeholder was REMOVED in pass 3: the dashboard's
// known surfaces no longer answer 501 — they render real pages (200) over
// the same library — and anonymous browsers are redirected to the login
// form (303) instead of getting 401 JSON. The replacement tests live in
// dashboard_test.go (TestDashboardSurfacesRender, TestLoginFormLoginFlow,
// TestAnonymousDashboardRedirects) and document the rule change there; the
// unknown-paths-are-404 rule is unchanged (TestUnknownPathsStill404).

func TestVersionDefaultsToDev(t *testing.T) {
	ts := newTestServer(t, testConfig(t))
	if ts.sv.Version != "dev" {
		t.Errorf("default Version = %q, want %q", ts.sv.Version, "dev")
	}
}
