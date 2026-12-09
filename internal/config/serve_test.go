package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeServeConfig writes a config file carrying only the serve section
// (LoadServe reads it leniently: no host fields needed).
func writeServeConfig(t *testing.T, serveYAML string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(serveYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadServeDefaults(t *testing.T) {
	s, err := LoadServe(filepath.Join(t.TempDir(), "missing.yaml"))
	if err != nil {
		t.Fatalf("LoadServe(missing file): %v", err)
	}
	if s.DB == "" || !filepath.IsAbs(s.DB) {
		t.Errorf("DB = %q; want an absolute defaulted path (~/.local/share/ctmgr/ctmgr.db expanded)", s.DB)
	}
	if !strings.HasSuffix(s.DB, "ctmgr.db") {
		t.Errorf("DB = %q; want it to end in ctmgr.db", s.DB)
	}
	if s.Listen != DefaultServeListen {
		t.Errorf("Listen = %q, want %q", s.Listen, DefaultServeListen)
	}
	if s.RelWatch != nil {
		t.Errorf("RelWatch = %+v, want nil (no integration by default)", s.RelWatch)
	}
}

func TestLoadServeEmptyFileDefaults(t *testing.T) {
	path := writeServeConfig(t, "")
	s, err := LoadServe(path)
	if err != nil {
		t.Fatalf("LoadServe(empty file): %v", err)
	}
	if s.Listen != DefaultServeListen {
		t.Errorf("Listen = %q, want %q", s.Listen, DefaultServeListen)
	}
}

func TestLoadServeOverrides(t *testing.T) {
	path := writeServeConfig(t, `
serve:
  db: /var/lib/ctmgr/custom.db
  listen: 192.168.1.10:9000
  relwatch:
    url: https://relwatch.example.com
    token: secret
`)
	s, err := LoadServe(path)
	if err != nil {
		t.Fatalf("LoadServe: %v", err)
	}
	if s.DB != "/var/lib/ctmgr/custom.db" {
		t.Errorf("DB = %q, want /var/lib/ctmgr/custom.db", s.DB)
	}
	if s.Listen != "192.168.1.10:9000" {
		t.Errorf("Listen = %q, want 192.168.1.10:9000", s.Listen)
	}
	if s.RelWatch == nil || s.RelWatch.URL != "https://relwatch.example.com" || s.RelWatch.Token != "secret" {
		t.Errorf("RelWatch = %+v, want url https://relwatch.example.com + token", s.RelWatch)
	}
}

func TestLoadServeTildeExpansion(t *testing.T) {
	path := writeServeConfig(t, `
serve:
  db: ~/data/ctmgr.db
`)
	s, err := LoadServe(path)
	if err != nil {
		t.Fatalf("LoadServe: %v", err)
	}
	home, _ := os.UserHomeDir()
	want := filepath.Join(home, "data", "ctmgr.db")
	if s.DB != want {
		t.Errorf("DB = %q, want ~ expanded to %q", s.DB, want)
	}
}

func TestLoadServeInvalidListen(t *testing.T) {
	for _, listen := range []string{
		"8080",            // no host:port form
		":8080",           // empty host
		"127.0.0.1:0",     // port out of range
		"127.0.0.1:99999", // port out of range
		"127.0.0.1:http",  // port not a number
		"user@host:8080",  // @ form
		"127.0.0.1 :8080", // whitespace
	} {
		path := writeServeConfig(t, "serve:\n  listen: \""+listen+"\"\n")
		_, err := LoadServe(path)
		if err == nil {
			t.Errorf("LoadServe(listen %q): want an error, got none", listen)
			continue
		}
		var fe *FieldError
		if !errors.As(err, &fe) || fe.Field != "serve.listen" {
			t.Errorf("LoadServe(listen %q): error %v, want a FieldError tagged serve.listen", listen, err)
		}
	}
}

func TestLoadServeInvalidRelWatchURL(t *testing.T) {
	for _, raw := range []string{
		"ftp://relwatch.example.com", // wrong scheme
		"relwatch.example.com",       // not a URL (no scheme)
		"http://",                    // no host
	} {
		path := writeServeConfig(t, "serve:\n  relwatch:\n    url: \""+raw+"\"\n")
		_, err := LoadServe(path)
		if err == nil {
			t.Errorf("LoadServe(relwatch url %q): want an error, got none", raw)
			continue
		}
		var fe *FieldError
		if !errors.As(err, &fe) || fe.Field != "serve.relwatch.url" {
			t.Errorf("LoadServe(relwatch url %q): error %v, want a FieldError tagged serve.relwatch.url", raw, err)
		}
	}
}

func TestValidateShapeServeRejected(t *testing.T) {
	// A fully valid hosts: entry so the host checks pass and the serve
	// section's rule is what fires.
	cfg := Config{
		Hosts: map[string]HostConfig{
			"ct": {Address: "ct.example.com", User: "ctmgr", Key: "k", KnownHosts: "kh"},
		},
		Serve: ServeConfig{Listen: "99999"},
	}
	err := ValidateShape(cfg)
	if err == nil {
		t.Fatal("ValidateShape: want an error for an invalid serve.listen, got none")
	}
	var fe *FieldError
	if !errors.As(err, &fe) || fe.Field != "serve.listen" {
		t.Errorf("ValidateShape: error %v, want a FieldError tagged serve.listen", err)
	}
}

func TestLoadServeUnknownFieldStrict(t *testing.T) {
	path := writeServeConfig(t, `
serve:
  db: /x/y.db
  typo: oops
`)
	_, err := LoadServe(path)
	if err == nil {
		t.Fatal("LoadServe: want a strict-decode error for the unknown serve field, got none")
	}
}

func TestLoadFullConfigAppliesServeDefaults(t *testing.T) {
	body, _, _ := fixPaths(t, `
host:
  address: host.example.com
  user: ctmgr
  key: @KEY@
  known_hosts: @KH@
serve:
  relwatch:
    url: http://relwatch.internal
`)
	cfg, err := Load(writeConfig(t, body))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Serve.DB == "" || cfg.Serve.Listen != DefaultServeListen {
		t.Errorf("Serve = %+v; want defaults applied for db and listen", cfg.Serve)
	}
	if cfg.Serve.RelWatch == nil || cfg.Serve.RelWatch.URL != "http://relwatch.internal" {
		t.Errorf("Serve.RelWatch = %+v, want the configured URL", cfg.Serve.RelWatch)
	}
}

// TestLoadServeAllowedHosts pins the serve.allowed_hosts field (review H1's
// Host-header allowlist): entries are bare hosts — optionally with a
// ":port" — or CIDR prefixes, mixed freely in one list. Host entries carry
// charset [A-Za-z0-9._:-]+ only, so a scheme or a path can never sneak in;
// a "/" entry is validated as a CIDR prefix. Valid entries load and are
// stored verbatim on the normalized config.
func TestLoadServeAllowedHosts(t *testing.T) {
	path := writeServeConfig(t, `
serve:
  allowed_hosts:
    - dash.example.com
    - dash.example.com:8443
    - 10.0.0.5
    - proxied_host:9443
    - 192.168.1.0/24
    - 2001:db8::/32
`)
	s, err := LoadServe(path)
	if err != nil {
		t.Fatalf("LoadServe: %v", err)
	}
	if len(s.AllowedHosts) != 6 {
		t.Fatalf("AllowedHosts = %v, want the 6 configured entries", s.AllowedHosts)
	}
	want := []string{"dash.example.com", "dash.example.com:8443", "10.0.0.5", "proxied_host:9443", "192.168.1.0/24", "2001:db8::/32"}
	for i, w := range want {
		if s.AllowedHosts[i] != w {
			t.Errorf("AllowedHosts[%d] = %q, want %q", i, s.AllowedHosts[i], w)
		}
	}
}

// TestLoadServeAllowedHostsRejected pins the charset rule: an empty entry,
// a scheme ("https://…"), and a path ("example.com/foo") are all outside
// [A-Za-z0-9._:-]+ and rejected with a FieldError tagged
// serve.allowed_hosts — an allowlist entry is a HOST (or a CIDR prefix),
// never a URL.
func TestLoadServeAllowedHostsRejected(t *testing.T) {
	for _, entry := range []string{
		"",                  // empty entry: name a host or remove it
		"https://x.com",     // scheme
		"http://x.com:8443", // scheme with a port
		"example.com/path",  // path
		"exa mple.com",      // whitespace
		"user@host",         // @ form
		"dash example",      // whitespace inside
	} {
		path := writeServeConfig(t, "serve:\n  allowed_hosts: [\""+entry+"\"]\n")
		_, err := LoadServe(path)
		if err == nil {
			t.Errorf("LoadServe(allowed_hosts entry %q): want an error, got none", entry)
			continue
		}
		var fe *FieldError
		if !errors.As(err, &fe) || fe.Field != "serve.allowed_hosts" {
			t.Errorf("LoadServe(allowed_hosts entry %q): error %v, want a FieldError tagged serve.allowed_hosts", entry, err)
		}
	}

	// The empty-entry case is reachable through a standalone entry too, and
	// ValidateAllowedHost is the single home for the rule: the exported
	// validator rejects what the loader rejects.
	if err := ValidateAllowedHost(""); err == nil {
		t.Error("ValidateAllowedHost(\"\"): want an error, got none")
	}
	if err := ValidateAllowedHost("dash.example.com:8443"); err != nil {
		t.Errorf("ValidateAllowedHost(valid entry): %v", err)
	}
}

// TestValidateAllowedHostCIDR pins the v0.3.1 CIDR rule (the owner's "can I
// use CIDR notation for allowed_hosts?"): an entry containing "/" is
// validated by netip.ParsePrefix — v4 and v6 prefixes pass, a prefix length
// exceeding the address bits ("10.0.0.0/33") is rejected, and "/"-containing
// garbage that is neither host nor prefix is rejected. Every error names the
// entry and says "not a valid host or CIDR".
func TestValidateAllowedHostCIDR(t *testing.T) {
	for _, entry := range []string{
		"192.168.1.0/24", // v4 prefix
		"10.0.0.0/8",     // short v4 prefix
		"0.0.0.0/0",      // the whole v4 space (deliberate, validated form)
		"2001:db8::/32",  // v6 prefix
		"::1/128",        // single v6 address as a prefix
		"10.0.0.5/24",    // host bits set — netip accepts, Contains masks
	} {
		if err := ValidateAllowedHost(entry); err != nil {
			t.Errorf("ValidateAllowedHost(%q): %v, want nil (valid CIDR)", entry, err)
		}
	}
	for _, entry := range []string{
		"10.0.0.0/33",      // prefix bits exceed the v4 address bits
		"::1/129",          // prefix bits exceed the v6 address bits
		"10.0.0.0/",        // no bits after the slash
		"10.0.0.0/24x",     // garbage bits
		"/24",              // no address
		"not a cidr/",      // whitespace + trailing slash
		"10.0.0.0/24:8080", // a CIDR entry takes no port
	} {
		err := ValidateAllowedHost(entry)
		if err == nil {
			t.Errorf("ValidateAllowedHost(%q): want an error, got none", entry)
			continue
		}
		if !strings.Contains(err.Error(), "not a valid host or CIDR") {
			t.Errorf("ValidateAllowedHost(%q) error %v: want it to say \"not a valid host or CIDR\"", entry, err)
		}
		if !strings.Contains(err.Error(), entry) {
			t.Errorf("ValidateAllowedHost(%q) error %v: want it to name the entry", entry, err)
		}
	}
}
