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

// TestHostHeaderWildcardListenFailClosed pins the v0.3.1 fix (the
// owner-reported bug): a wildcard bind ("0.0.0.0:8080", "[::]:8080") must
// derive NO allowed host from the listen address — "0.0.0.0" names every
// interface, so no real Host header can ever equal it, and the pre-fix
// allowlist rejected every non-loopback Host with 421. Fail closed: with a
// wildcard listen and no allowed_hosts entries, external Hosts are refused
// with the actionable body (and the guard's message never echoes the Host
// value), while loopback keeps working.
func TestHostHeaderWildcardListenFailClosed(t *testing.T) {
	cfg := testConfig(t)
	cfg.Serve.Listen = "0.0.0.0:8080"
	ts := newTestServer(t, cfg)
	token := loginToken(t, ts)

	for _, host := range []string{"192.168.1.50:8080", "192.168.1.50", "dash.example.com:8080", "0.0.0.0:8080", "0.0.0.0"} {
		w := ts.doHost(t, http.MethodGet, "/api/v1/hosts", host, bearerHeader(token), "")
		if w.Code != http.StatusMisdirectedRequest {
			t.Errorf("wildcard listen + Host %q = %d, want 421 (a wildcard bind derives no allowed host) body %q", host, w.Code, w.Body.String())
		}
		if got := w.Body.String(); !strings.Contains(got, "serve.allowed_hosts") || strings.Contains(got, host) {
			t.Errorf("421 body %q: want the actionable hint and NO echo of the Host value %q", got, host)
		}
	}

	// Loopback still passes through the wildcard bind.
	w := ts.doHost(t, http.MethodGet, "/api/v1/hosts", "127.0.0.1:8080", bearerHeader(token), "")
	if w.Code != http.StatusOK {
		t.Errorf("wildcard listen + loopback Host = %d, want 200 (body %q)", w.Code, w.Body.String())
	}
}

// TestHostHeaderWildcardListenIPv6AndStarFailClosed covers the remaining
// wildcard spellings: "[::]:8080" and "*:8080" fail closed exactly like
// "0.0.0.0:8080".
func TestHostHeaderWildcardListenIPv6AndStarFailClosed(t *testing.T) {
	for _, listen := range []string{"[::]:8080", "*:8080"} {
		cfg := testConfig(t)
		cfg.Serve.Listen = listen
		ts := newTestServer(t, cfg)
		token := loginToken(t, ts)

		w := ts.doHost(t, http.MethodGet, "/api/v1/hosts", "192.168.1.50:8080", bearerHeader(token), "")
		if w.Code != http.StatusMisdirectedRequest {
			t.Errorf("listen %s + external Host = %d, want 421 (wildcard bind) body %q", listen, w.Code, w.Body.String())
		}
	}
}

// TestHostHeaderWildcardListenWithAllowedHostsPasses pins the recipe the
// 421 body points at: the operator names the host that may reach the
// daemon in serve.allowed_hosts, and a request whose Host names it passes —
// loopback behavior is untouched.
func TestHostHeaderWildcardListenWithAllowedHostsPasses(t *testing.T) {
	cfg := testConfig(t)
	cfg.Serve.Listen = "0.0.0.0:8080"
	cfg.Serve.AllowedHosts = []string{"192.168.1.50"}
	ts := newTestServer(t, cfg)
	token := loginToken(t, ts)

	w := ts.doHost(t, http.MethodGet, "/api/v1/hosts", "192.168.1.50:8080", bearerHeader(token), "")
	if w.Code != http.StatusOK {
		t.Errorf("wildcard listen + allowed_hosts entry Host = %d, want 200 (body %q)", w.Code, w.Body.String())
	}
	// The entry opens only itself: a sibling name is still refused.
	w = ts.doHost(t, http.MethodGet, "/api/v1/hosts", "192.168.1.60:8080", bearerHeader(token), "")
	if w.Code != http.StatusMisdirectedRequest {
		t.Errorf("wildcard listen + unlisted sibling Host = %d, want 421", w.Code)
	}
	// Loopback still passes (it never needed an entry).
	w = ts.doHost(t, http.MethodGet, "/api/v1/hosts", "localhost:8080", bearerHeader(token), "")
	if w.Code != http.StatusOK {
		t.Errorf("wildcard listen + localhost Host = %d, want 200 (body %q)", w.Code, w.Body.String())
	}
}

// TestHostHeaderCIDRAllowedHostsPasses pins the v0.3.1 CIDR support (the
// owner's "can I use CIDR notation for allowed_hosts?"): a CIDR entry
// matches IP-literal Host headers by prefix containment, and ONLY those —
// a CIDR admits direct browse-by-IP access (192.168.1.0/24 admits every
// address in the subnet), it opens nothing for domain Hosts.
func TestHostHeaderCIDRAllowedHostsPasses(t *testing.T) {
	cfg := testConfig(t)
	cfg.Serve.Listen = "0.0.0.0:8080"
	cfg.Serve.AllowedHosts = []string{"192.168.1.0/24"}
	ts := newTestServer(t, cfg)
	token := loginToken(t, ts)

	// Any address in the prefix passes, bare or with a port.
	for _, host := range []string{"192.168.1.55:8080", "192.168.1.55", "192.168.1.1:8080", "192.168.1.254:8080"} {
		w := ts.doHost(t, http.MethodGet, "/api/v1/hosts", host, bearerHeader(token), "")
		if w.Code != http.StatusOK {
			t.Errorf("Host %q with CIDR entry 192.168.1.0/24 = %d, want 200 (body %q)", host, w.Code, w.Body.String())
		}
	}
	// A sibling subnet is NOT covered by the entry: fail closed.
	w := ts.doHost(t, http.MethodGet, "/api/v1/hosts", "192.168.2.55:8080", bearerHeader(token), "")
	if w.Code != http.StatusMisdirectedRequest {
		t.Errorf("Host 192.168.2.55:8080 with only 192.168.1.0/24 allowed = %d, want 421 (out of the prefix) body %q", w.Code, w.Body.String())
	}
	// The entry opens nothing for a domain Host: a rebinding page presents
	// its own domain, and the guard does no DNS resolution — the domain
	// never matches the CIDR.
	for _, host := range []string{"evil.com:8080", "192.168.1.attacker.example.com:8080"} {
		w := ts.doHost(t, http.MethodGet, "/api/v1/hosts", host, bearerHeader(token), "")
		if w.Code != http.StatusMisdirectedRequest {
			t.Errorf("Host %q with a CIDR-only allowlist = %d, want 421 (a domain Host never matches a CIDR entry) body %q", host, w.Code, w.Body.String())
		}
	}
	// Loopback keeps passing without any entry.
	w = ts.doHost(t, http.MethodGet, "/api/v1/hosts", "localhost:8080", bearerHeader(token), "")
	if w.Code != http.StatusOK {
		t.Errorf("wildcard listen + localhost Host with a CIDR allowlist = %d, want 200 (body %q)", w.Code, w.Body.String())
	}
}

// TestHostHeaderMixedAllowedHosts pins that domain and CIDR entries coexist
// in one list, each matching only its own kind of Host: the domain entry
// answers its domain, the CIDR answers its subnet, everything else is 421.
func TestHostHeaderMixedAllowedHosts(t *testing.T) {
	cfg := testConfig(t)
	cfg.Serve.Listen = "0.0.0.0:8080"
	cfg.Serve.AllowedHosts = []string{"dash.example.com:8443", "10.0.0.0/8"}
	ts := newTestServer(t, cfg)
	token := loginToken(t, ts)

	for _, host := range []string{"dash.example.com:8443", "10.10.20.30:8080"} {
		w := ts.doHost(t, http.MethodGet, "/api/v1/hosts", host, bearerHeader(token), "")
		if w.Code != http.StatusOK {
			t.Errorf("Host %q with the mixed allowlist = %d, want 200 (body %q)", host, w.Code, w.Body.String())
		}
	}
	for _, host := range []string{"other.example.com:8443", "192.168.1.55:8080"} {
		w := ts.doHost(t, http.MethodGet, "/api/v1/hosts", host, bearerHeader(token), "")
		if w.Code != http.StatusMisdirectedRequest {
			t.Errorf("Host %q with the mixed allowlist = %d, want 421 (body %q)", host, w.Code, w.Body.String())
		}
	}
}

// TestHostHeaderCIDRIPv6 pins the v6 half of the CIDR rule: an IPv6 prefix
// entry matches bracketed IPv6 Host literals inside it and refuses those
// outside it.
func TestHostHeaderCIDRIPv6(t *testing.T) {
	cfg := testConfig(t)
	cfg.Serve.AllowedHosts = []string{"2001:db8::/32"}
	ts := newTestServer(t, cfg)
	token := loginToken(t, ts)

	w := ts.doHost(t, http.MethodGet, "/api/v1/hosts", "[2001:db8::55]:8080", bearerHeader(token), "")
	if w.Code != http.StatusOK {
		t.Errorf("Host [2001:db8::55]:8080 with 2001:db8::/32 allowed = %d, want 200 (body %q)", w.Code, w.Body.String())
	}
	w = ts.doHost(t, http.MethodGet, "/api/v1/hosts", "[2001:db9::55]:8080", bearerHeader(token), "")
	if w.Code != http.StatusMisdirectedRequest {
		t.Errorf("Host [2001:db9::55]:8080 with only 2001:db8::/32 allowed = %d, want 421 (out of the prefix)", w.Code)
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
