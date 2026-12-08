package server

import (
	"net/http"
	"strings"
	"testing"

	"github.com/epiclabs-cc/ctmgr/internal/config"
)

// statusWithToken logs in and returns the decoded status JSON.
func statusWithToken(t *testing.T, ts *testServer) map[string]any {
	t.Helper()
	_, token, _ := ts.login(t, "admin", "password123")
	w := ts.do(t, http.MethodGet, "/api/v1/status", bearerHeader(token), "")
	if w.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/status = %d, want 200 (body %q)", w.Code, w.Body.String())
	}
	var resp map[string]any
	decodeInto(t, w, &resp)
	return resp
}

func TestStatusShape(t *testing.T) {
	ts := newTestServer(t, testConfig(t))
	resp := statusWithToken(t, ts)

	if resp["version"] != "dev" {
		t.Errorf("version = %v, want dev (New's default; cmd stamps the ldflags version)", resp["version"])
	}
	if resp["hosts"].(float64) != 1 {
		t.Errorf("hosts = %v, want 1 (the legacy config's implicit default host)", resp["hosts"])
	}
	if resp["users"].(float64) != 1 {
		t.Errorf("users = %v, want 1 (the seeded admin)", resp["users"])
	}
	if resp["relwatch_configured"] != false {
		t.Errorf("relwatch_configured = %v, want false (no relwatch in the config)", resp["relwatch_configured"])
	}
	if _, ok := resp["uptime_seconds"]; !ok {
		t.Error("status has no uptime_seconds")
	}
	if _, ok := resp["uptime"]; !ok {
		t.Error("status has no uptime")
	}
}

func TestStatusRelWatchFlag(t *testing.T) {
	cfg := testConfig(t)
	cfg.Serve = config.ServeConfig{RelWatch: &config.RelWatchConfig{URL: "http://relwatch.example.com"}}
	ts := newTestServer(t, cfg)
	resp := statusWithToken(t, ts)
	if resp["relwatch_configured"] != true {
		t.Errorf("relwatch_configured = %v, want true (serve.relwatch.url is set)", resp["relwatch_configured"])
	}
}

func TestHostsListLegacyConfig(t *testing.T) {
	cfg := testConfig(t)
	ts := newTestServer(t, cfg)
	_, token, _ := ts.login(t, "admin", "password123")

	w := ts.do(t, http.MethodGet, "/api/v1/hosts", bearerHeader(token), "")
	if w.Code != http.StatusOK {
		t.Fatalf("GET /api/v1/hosts = %d, want 200", w.Code)
	}
	var resp struct {
		Hosts []map[string]any `json:"hosts"`
	}
	decodeInto(t, w, &resp)
	if len(resp.Hosts) != 1 {
		t.Fatalf("hosts = %v, want exactly the legacy config's implicit default host", resp.Hosts)
	}
	h := resp.Hosts[0]
	if h["name"] != "default" {
		t.Errorf("name = %v, want default", h["name"])
	}
	if h["address"] != "127.0.0.1:1" {
		t.Errorf("address = %v, want the host:port endpoint", h["address"])
	}
	if h["stacks_dir"] != "containers" {
		t.Errorf("stacks_dir = %v, want containers", h["stacks_dir"])
	}
	// NO secrets: the key and known_hosts paths must not leak into the
	// response.
	body := w.Body.String()
	if strings.Contains(body, "id_ed25519") || strings.Contains(body, "known_hosts") {
		t.Errorf("hosts response leaks secret-adjacent paths: %s", body)
	}
}

func TestHostStacksUnknownHost404(t *testing.T) {
	ts := newTestServer(t, testConfig(t))
	_, token, _ := ts.login(t, "admin", "password123")

	w := ts.do(t, http.MethodGet, "/api/v1/hosts/nowhere/stacks", bearerHeader(token), "")
	if w.Code != http.StatusNotFound {
		t.Errorf("stacks of an unknown host = %d, want 404", w.Code)
	}
	var resp errResponse
	decodeInto(t, w, &resp)
	if !strings.Contains(resp.Error, "unknown host") {
		t.Errorf("404 body %q does not name the unknown host", resp.Error)
	}
}

func TestHostStacksConnectError502(t *testing.T) {
	// The host points at a dial-to-nowhere port: discovery is impossible
	// and the failure must surface as a 502-style JSON error carrying the
	// actionable remote message — not a 500 (no server bug) and not a
	// silent empty list.
	ts := newTestServer(t, testConfig(t))
	_, token, _ := ts.login(t, "admin", "password123")

	w := ts.do(t, http.MethodGet, "/api/v1/hosts/default/stacks", bearerHeader(token), "")
	if w.Code != http.StatusBadGateway {
		t.Errorf("stacks of an unreachable host = %d, want 502", w.Code)
	}
	var resp errResponse
	decodeInto(t, w, &resp)
	if !strings.Contains(resp.Error, "cannot reach host") {
		t.Errorf("502 body %q does not name the connect failure", resp.Error)
	}
}

func TestStackStatusUnknownHost404(t *testing.T) {
	ts := newTestServer(t, testConfig(t))
	_, token, _ := ts.login(t, "admin", "password123")

	w := ts.do(t, http.MethodGet, "/api/v1/hosts/nowhere/stacks/web/status", bearerHeader(token), "")
	if w.Code != http.StatusNotFound {
		t.Errorf("status of an unknown host's stack = %d, want 404", w.Code)
	}
}

func TestStackStatusConnectError502(t *testing.T) {
	ts := newTestServer(t, testConfig(t))
	_, token, _ := ts.login(t, "admin", "password123")

	w := ts.do(t, http.MethodGet, "/api/v1/hosts/default/stacks/web/status", bearerHeader(token), "")
	if w.Code != http.StatusBadGateway {
		t.Errorf("status on an unreachable host = %d, want 502", w.Code)
	}
	var resp errResponse
	decodeInto(t, w, &resp)
	if !strings.Contains(resp.Error, "cannot reach host") {
		t.Errorf("502 body %q does not name the connect failure", resp.Error)
	}
}

func TestHistoryAndSchedulesEmptyLists(t *testing.T) {
	ts := newTestServer(t, testConfig(t))
	_, token, _ := ts.login(t, "admin", "password123")

	for _, path := range []string{
		"/api/v1/history/backups",
		"/api/v1/history/upgrades",
		"/api/v1/schedules",
	} {
		w := ts.do(t, http.MethodGet, path, bearerHeader(token), "")
		if w.Code != http.StatusOK {
			t.Fatalf("GET %s = %d, want 200", path, w.Code)
		}
		var resp struct {
			Items []any `json:"items"`
		}
		decodeInto(t, w, &resp)
		// Empty for now (the history-write wiring lands with scheduling) —
		// and it must be [] not null.
		if resp.Items == nil || len(resp.Items) != 0 {
			t.Errorf("GET %s items = %v, want an empty (non-null) array", path, resp.Items)
		}
	}
}
