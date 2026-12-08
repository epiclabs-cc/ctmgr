package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// hostheader_test.go pins the Host-header allowlist (review H1, the DNS
// rebinding guard): every request whose Host names nothing the daemon
// answers is refused with 421 BEFORE authentication and before the public
// surfaces. Requests here go through doHost, which pins r.Host explicitly —
// unlike the shared do helper, which rewrites path-only targets to the
// loopback listen (the default-allow posture the other tests rely on).

// doHost runs one request with an explicit Host header value through the
// handler and returns the recorder. An empty host sends no Host at all.
func (ts *testServer) doHost(t *testing.T, method, target, host string, headers map[string]string, body string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(method, target, strings.NewReader(body))
	if host != "" {
		r.Host = host
	} else {
		r.Host = ""
	}
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	ts.handler.ServeHTTP(w, r)
	return w
}

// TestHostHeaderEvilRejected pins the attack the guard exists for: a
// rebinding page re-resolves its own domain onto 127.0.0.1 and same-origins
// its way to the daemon; the Host header still names the attacker's domain
// and must be refused on BOTH surface classes — an API route and the
// public login form (fail closed everywhere, not only past auth).
func TestHostHeaderEvilRejected(t *testing.T) {
	ts := newTestServer(t, testConfig(t))

	for _, tc := range []struct {
		name, method, target, body string
	}{
		{"api route", http.MethodGet, "http://127.0.0.1:8080/api/v1/hosts", ""},
		{"login form", http.MethodGet, "http://127.0.0.1:8080/login", ""},
		{"login submit", http.MethodPost, "http://127.0.0.1:8080/login", "username=admin&password=password123"},
		{"json login", http.MethodPost, "http://127.0.0.1:8080/api/v1/login", `{"username":"admin","password":"password123"}`},
		{"stylesheet", http.MethodGet, "http://127.0.0.1:8080/static/style.css", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := ts.doHost(t, tc.method, tc.target, "evil.com:8080", nil, tc.body)
			if w.Code != http.StatusMisdirectedRequest {
				t.Fatalf("%s with Host evil.com:8080 = %d, want 421 (body %q)", tc.method, w.Code, w.Body.String())
			}
		})
	}

	// The guard is the only thing that changed: through the loopback Host
	// the login flow still works.
	code, _, _ := ts.login(t, "admin", "password123")
	if code != http.StatusOK {
		t.Errorf("login through the loopback host = %d, want 200 (guard must not break the normal path)", code)
	}
}

// TestHostHeaderLoopbackPasses pins the default allowlist: a direct
// loopback client (the shell's curl, the browser on the same machine)
// addresses the daemon by 127.0.0.1, localhost, or ::1 — all pass.
func TestHostHeaderLoopbackPasses(t *testing.T) {
	ts := newTestServer(t, testConfig(t))
	token := loginToken(t, ts)

	for _, host := range []string{"127.0.0.1:8080", "localhost:8080", "[::1]:8080", "127.0.0.1", "localhost", "::1"} {
		w := ts.doHost(t, http.MethodGet, "/api/v1/hosts", host, bearerHeader(token), "")
		if w.Code != http.StatusOK {
			t.Errorf("Host %q = %d, want 200 (loopback names are in the default set) body %q", host, w.Code, w.Body.String())
		}
	}
}

// TestHostHeaderEmptyHostPasses pins the empty-Host edge: no Host at all
// (some HTTP/2 edge cases carry no :authority) is treated as a direct
// local client, not an attacker — there is no name to rebind.
func TestHostHeaderEmptyHostPasses(t *testing.T) {
	ts := newTestServer(t, testConfig(t))
	token := loginToken(t, ts)

	w := ts.doHost(t, http.MethodGet, "/api/v1/hosts", "", bearerHeader(token), "")
	if w.Code != http.StatusOK {
		t.Errorf("empty Host = %d, want 200 (the empty Host is in the default set) body %q", w.Code, w.Body.String())
	}
}

// TestHostHeaderNonLoopbackListenPasses pins the wider-bind posture: when
// serve.listen names a NON-loopback host (a deliberate exposure decision),
// clients addressing the daemon by that host pass the guard — while every
// other name is still refused.
func TestHostHeaderNonLoopbackListenPasses(t *testing.T) {
	cfg := testConfig(t)
	cfg.Serve.Listen = "192.168.1.10:8080"
	ts := newTestServer(t, cfg)
	token := loginToken(t, ts)

	w := ts.doHost(t, http.MethodGet, "/api/v1/hosts", "192.168.1.10:8080", bearerHeader(token), "")
	if w.Code != http.StatusOK {
		t.Errorf("Host = the non-loopback listen host: %d, want 200 (body %q)", w.Code, w.Body.String())
	}
	// A LAN bind does not open the door to every name: evil.com is still 421.
	w = ts.doHost(t, http.MethodGet, "/api/v1/hosts", "evil.com:8080", bearerHeader(token), "")
	if w.Code != http.StatusMisdirectedRequest {
		t.Errorf("LAN bind + evil.com:8080 = %d, want 421", w.Code)
	}
}

// TestHostHeaderAllowedHostsEntryPasses pins the reverse-proxy posture: an
// allowed_hosts entry (bare host or host:port) passes for a request whose
// Host names it — the proxy forwards the original Host, or the proxy's own
// name is listed — and the entry must NOT open every name.
func TestHostHeaderAllowedHostsEntryPasses(t *testing.T) {
	cfg := testConfig(t)
	cfg.Serve.AllowedHosts = []string{"dash.example.com"}
	ts := newTestServer(t, cfg)
	token := loginToken(t, ts)

	for _, host := range []string{"dash.example.com:8443", "dash.example.com"} {
		w := ts.doHost(t, http.MethodGet, "/api/v1/hosts", host, bearerHeader(token), "")
		if w.Code != http.StatusOK {
			t.Errorf("Host %q with allowed_hosts entry = %d, want 200 (body %q)", host, w.Code, w.Body.String())
		}
	}
	// Case-insensitive match: the entry is compared to the request's host
	// component case-insensitively (DNS names are case-insensitive).
	w := ts.doHost(t, http.MethodGet, "/api/v1/hosts", "DASH.Example.COM:8443", bearerHeader(token), "")
	if w.Code != http.StatusOK {
		t.Errorf("Host DASH.Example.COM:8443 = %d, want 200 (case-insensitive match)", w.Code)
	}
	// The entry opens only itself: a sibling name is still refused.
	w = ts.doHost(t, http.MethodGet, "/api/v1/hosts", "other.example.com", bearerHeader(token), "")
	if w.Code != http.StatusMisdirectedRequest {
		t.Errorf("Host other.example.com with a narrow allowlist = %d, want 421", w.Code)
	}
}
