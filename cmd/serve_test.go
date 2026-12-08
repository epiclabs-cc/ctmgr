package cmd

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	xcrypto "golang.org/x/crypto/ssh"

	"github.com/epiclabs-cc/ctmgr/internal/store"
)

// writeServeConfig writes a full (strict-loadable) legacy host config whose
// serve section points the database at a per-test temp file, and returns
// (configPath, dbPath).
func writeServeConfig(t *testing.T) (configPath, dbPath string) {
	t.Helper()
	dir := t.TempDir()
	dbPath = filepath.Join(dir, "ctmgr.db")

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
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(block), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(khPath, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	configPath = filepath.Join(dir, "config.yaml")
	body := "host:\n  address: 127.0.0.1:1\n  user: ctmgr\n  key: " + keyPath +
		"\n  known_hosts: " + khPath + "\nserve:\n  db: " + dbPath + "\n"
	if err := os.WriteFile(configPath, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return configPath, dbPath
}

// lockedBuffer is an io.Writer safe for the concurrent access the serve
// tests need (the daemon goroutine writes while the test polls).
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestRunServeRefusesZeroUsers(t *testing.T) {
	configPath, _ := writeServeConfig(t)
	var out lockedBuffer

	err := runServe(context.Background(), configPath, "", "dev", &out)
	if err == nil {
		t.Fatal("runServe with zero users = nil error, want refusal")
	}
	if !strings.Contains(err.Error(), "ctmgr user add") {
		t.Errorf("refusal error %q does not carry the bootstrap instruction", err)
	}
	// The refusal happens BEFORE anything binds: no listener banner.
	if strings.Contains(out.String(), "listening") {
		t.Errorf("server printed %q despite refusing to start", out.String())
	}
}

func TestRunServeBadListenOverride(t *testing.T) {
	configPath, dbPath := writeServeConfig(t)
	seedUser(t, dbPath)

	err := runServe(context.Background(), configPath, "bogus:port", "dev", io.Discard)
	if err == nil || !strings.Contains(err.Error(), "--listen") {
		t.Errorf("runServe with a bad --listen = %v, want an error naming --listen", err)
	}
}

// seedUser opens the DB directly and creates the bootstrap admin.
func seedUser(t *testing.T, dbPath string) {
	t.Helper()
	s, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer func() { _ = s.Close() }()
	if _, err := s.CreateUser(context.Background(), "admin", "password123", true); err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
}

// waitForListen polls the banner for "listening on <addr>" and returns the
// address; it fails fast if the daemon goroutine has already errored.
func waitForListen(t *testing.T, out *lockedBuffer, errCh <-chan error) string {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case err := <-errCh:
			t.Fatalf("runServe returned early: %v", err)
		default:
		}
		if s := out.String(); strings.Contains(s, "listening on") {
			_, addr, _ := strings.Cut(s, "listening on ")
			addr, _, _ = strings.Cut(addr, " ")
			return strings.TrimSpace(addr)
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("no listening banner within 10s: %q", out.String())
	return ""
}

func TestRunServeLoginAndStatus(t *testing.T) {
	configPath, dbPath := writeServeConfig(t)
	seedUser(t, dbPath)

	// The daemon refuses to bind port 0 (ValidateListen: ports are
	// 1–65535), so the test picks a free port itself: bind-close, then hand
	// the concrete address to --listen.
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("pick a free port: %v", err)
	}
	listen := probe.Addr().String()
	if err := probe.Close(); err != nil {
		t.Fatalf("close the port probe: %v", err)
	}

	var out lockedBuffer
	errCh := make(chan error, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { errCh <- runServe(ctx, configPath, listen, "test-version", &out) }()
	addr := waitForListen(t, &out, errCh)
	if addr != listen {
		t.Fatalf("listening address %q is not the injected bind %q", addr, listen)
	}
	base := "http://" + addr

	// Anonymous: 401 JSON.
	resp, body := httpRequest(t, http.MethodGet, base+"/api/v1/status", nil, "")
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("unauthenticated status = %d, want 401", resp.StatusCode)
	}
	if !strings.Contains(body, "error") {
		t.Errorf("401 body %q is not the JSON error envelope", body)
	}

	// Login (wrong password first: 401, same generic message).
	resp, body = httpRequest(t, http.MethodPost, base+"/api/v1/login", nil,
		`{"username":"admin","password":"wrong-password"}`)
	if resp.StatusCode != http.StatusUnauthorized || !strings.Contains(body, "invalid username or password") {
		t.Errorf("wrong-password login = %d %q, want 401 generic message", resp.StatusCode, body)
	}

	// Login (correct): 200 with token + expires_at and the cookie set.
	resp, body = httpRequest(t, http.MethodPost, base+"/api/v1/login", nil,
		`{"username":"admin","password":"password123"}`)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("login = %d, want 200 (body %q)", resp.StatusCode, body)
	}
	var loginResp struct {
		Token     string `json:"token"`
		ExpiresAt string `json:"expires_at"`
	}
	if err := json.Unmarshal([]byte(body), &loginResp); err != nil {
		t.Fatalf("decode login response %q: %v", body, err)
	}
	if loginResp.Token == "" {
		t.Fatal("login returned an empty token")
	}
	if _, err := time.Parse(time.RFC3339, loginResp.ExpiresAt); err != nil {
		t.Errorf("expires_at %q is not RFC3339: %v", loginResp.ExpiresAt, err)
	}
	var cookieFound bool
	for _, c := range resp.Cookies() {
		if c.Name == "ctmgr_session" {
			cookieFound = true
		}
	}
	if !cookieFound {
		t.Error("login did not set the ctmgr_session cookie")
	}

	// Status WITH the token: 200, the stamped version, real counts.
	resp, body = httpRequest(t, http.MethodGet, base+"/api/v1/status",
		map[string]string{"Authorization": "Bearer " + loginResp.Token}, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("authenticated status = %d, want 200 (body %q)", resp.StatusCode, body)
	}
	var status struct {
		Version string `json:"version"`
		Hosts   int    `json:"hosts"`
		Users   int    `json:"users"`
	}
	if err := json.Unmarshal([]byte(body), &status); err != nil {
		t.Fatalf("decode status response %q: %v", body, err)
	}
	if status.Version != "test-version" {
		t.Errorf("status version = %q, want the injected test-version", status.Version)
	}
	if status.Users != 1 {
		t.Errorf("status users = %d, want 1", status.Users)
	}
	if status.Hosts != 1 {
		t.Errorf("status hosts = %d, want 1 (the legacy config's implicit host)", status.Hosts)
	}

	// Logout invalidates: the token stops working.
	resp, _ = httpRequest(t, http.MethodPost, base+"/api/v1/logout",
		map[string]string{"Authorization": "Bearer " + loginResp.Token}, "")
	if resp.StatusCode != http.StatusOK {
		t.Errorf("logout = %d, want 200", resp.StatusCode)
	}
	resp, _ = httpRequest(t, http.MethodGet, base+"/api/v1/status",
		map[string]string{"Authorization": "Bearer " + loginResp.Token}, "")
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("status after logout = %d, want 401", resp.StatusCode)
	}

	// Graceful shutdown: canceling the signal context ends runServe cleanly.
	cancel()
	select {
	case err := <-errCh:
		if err != nil {
			t.Errorf("runServe after shutdown = %v, want nil", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("runServe did not return within 10s of context cancellation")
	}
}

// httpRequest is the test's HTTP client: a 5s cap and the parsed response.
func httpRequest(t *testing.T, method, url string, headers map[string]string, body string) (*http.Response, string) {
	t.Helper()
	client := &http.Client{Timeout: 5 * time.Second}
	req, err := http.NewRequest(method, url, strings.NewReader(body))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response body: %v", err)
	}
	return resp, string(b)
}
