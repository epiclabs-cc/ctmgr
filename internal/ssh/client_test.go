package ssh

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"

	"github.com/epiclabs-cc/ctmgr/internal/config"
)

func TestHostPort(t *testing.T) {
	tests := []struct{ in, host, port string }{
		{in: "host.example.com", host: "host.example.com", port: "22"},
		{in: "host.example.com:2222", host: "host.example.com", port: "2222"},
		{in: "127.0.0.1", host: "127.0.0.1", port: "22"},
		{in: "[::1]:22", host: "::1", port: "22"},
	}
	for _, tt := range tests {
		h, p := hostPort(tt.in)
		if h != tt.host || p != tt.port {
			t.Errorf("hostPort(%q) = (%q, %q), want (%q, %q)", tt.in, h, p, tt.host, tt.port)
		}
	}
}

func TestHostOnly(t *testing.T) {
	if got := hostOnly("host.example.com:2222"); got != "host.example.com" {
		t.Errorf("hostOnly = %q", got)
	}
	if got := hostOnly("host.example.com"); got != "host.example.com" {
		t.Errorf("hostOnly = %q", got)
	}
}

// newKey generates a throwaway ed25519 keypair for tests.
func newKey(t *testing.T) (ssh.PublicKey, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pk, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return pk, priv
}

// emptyKnownHosts creates an empty known_hosts file and returns its path.
func emptyKnownHosts(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "known_hosts")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestHostKeyCallbackUnknownHost(t *testing.T) {
	hc := config.HostConfig{Address: "host.example.com", KnownHosts: emptyKnownHosts(t)}
	cb, err := hostKeyCallback(hc)
	if err != nil {
		t.Fatal(err)
	}
	pk, _ := newKey(t)
	err = cb("host.example.com:22", &net.TCPAddr{Port: 22}, pk)
	if err == nil {
		t.Fatal("callback accepted an unknown host, want error")
	}
	if !strings.Contains(err.Error(), "not in") {
		t.Errorf("error %q does not call out the unknown host", err)
	}
	if !strings.Contains(err.Error(), "ssh-keyscan host.example.com") {
		t.Errorf("error %q lacks the ssh-keyscan fix", err)
	}
	if !strings.Contains(err.Error(), "offending key") {
		t.Errorf("error %q lacks the offending key line", err)
	}
	if !strings.Contains(err.Error(), pk.Type()) {
		t.Errorf("error %q does not include the offending key line (type %s)", err, pk.Type())
	}
}

func TestHostKeyCallbackMismatchedKey(t *testing.T) {
	khFile := filepath.Join(t.TempDir(), "known_hosts")

	// Write a known_hosts entry with a *different* key for host.example.com.
	otherPK, _ := newKey(t)
	if err := os.WriteFile(khFile, []byte(knownhosts.Line([]string{"host.example.com"}, otherPK)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	hc := config.HostConfig{Address: "host.example.com", KnownHosts: khFile}
	cb, err := hostKeyCallback(hc)
	if err != nil {
		t.Fatal(err)
	}
	actualPK, _ := newKey(t)
	err = cb("host.example.com:22", &net.TCPAddr{Port: 22}, actualPK)
	if err == nil {
		t.Fatal("callback accepted a mismatched key, want error")
	}
	if !strings.Contains(err.Error(), "does NOT match") {
		t.Errorf("error %q does not call out the key mismatch", err)
	}
	if !strings.Contains(err.Error(), "ssh-keyscan host.example.com") {
		t.Errorf("error %q lacks the ssh-keyscan fix", err)
	}
}

func TestHostKeyCallbackKnownKey(t *testing.T) {
	khFile := filepath.Join(t.TempDir(), "known_hosts")
	pk, _ := newKey(t)
	if err := os.WriteFile(khFile, []byte(knownhosts.Line([]string{"host.example.com"}, pk)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	hc := config.HostConfig{Address: "host.example.com", KnownHosts: khFile}
	cb, err := hostKeyCallback(hc)
	if err != nil {
		t.Fatal(err)
	}
	if err := cb("host.example.com:22", &net.TCPAddr{Port: 22}, pk); err != nil {
		t.Fatalf("callback rejected a matching key: %v", err)
	}
}

func TestHostKeyCallbackMissingKnownHostsFile(t *testing.T) {
	hc := config.HostConfig{Address: "host.example.com", KnownHosts: filepath.Join(t.TempDir(), "nope")}
	_, err := hostKeyCallback(hc)
	if err == nil {
		t.Fatal("hostKeyCallback succeeded with a missing known_hosts file, want error")
	}
	if !strings.Contains(err.Error(), "ssh-keyscan") {
		t.Errorf("error %q lacks the ssh-keyscan hint", err)
	}
}

func TestConnectKeyFileErrors(t *testing.T) {
	dir := t.TempDir()

	t.Run("missing key file", func(t *testing.T) {
		_, err := Connect(context.Background(), config.HostConfig{Key: filepath.Join(dir, "nope")})
		if err == nil || !strings.Contains(err.Error(), "cannot read private key") {
			t.Fatalf("Connect = %v, want missing-key error", err)
		}
	})

	t.Run("garbage key file", func(t *testing.T) {
		bad := filepath.Join(dir, "bad_key")
		if err := os.WriteFile(bad, []byte("not a key\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := Connect(context.Background(), config.HostConfig{Key: bad})
		if err == nil || !strings.Contains(err.Error(), "cannot parse private key") {
			t.Fatalf("Connect = %v, want parse error", err)
		}
		if strings.Contains(err.Error(), "passphrase-protected") {
			t.Errorf("parse error %q must not claim a passphrase problem", err)
		}
	})

	t.Run("passphrase-protected key", func(t *testing.T) {
		_, priv := newKey(t)
		block, err := ssh.MarshalPrivateKeyWithPassphrase(priv, "test", []byte("secret"))
		if err != nil {
			t.Fatal(err)
		}
		enc := filepath.Join(dir, "encrypted_key")
		if err := os.WriteFile(enc, pem.EncodeToMemory(block), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err = Connect(context.Background(), config.HostConfig{Key: enc})
		if err == nil {
			t.Fatal("Connect accepted a passphrase-protected key, want error")
		}
		if !strings.Contains(err.Error(), "passphrase-protected") || !strings.Contains(err.Error(), "ssh-keygen -p") {
			t.Errorf("error %q is not the actionable encrypted-key hint", err)
		}
	})
}

func TestCloseNilClient(t *testing.T) {
	c := &Client{}
	if err := c.Close(); err != nil {
		t.Errorf("Close on nil client = %v, want nil", err)
	}
}
