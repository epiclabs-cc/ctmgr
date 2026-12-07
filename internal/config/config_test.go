package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// writeConfig writes a config file with the given YAML body and returns its
// path.
func writeConfig(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// fixPaths rewrites placeholders in the YAML body to real temp-file paths.
func fixPaths(t *testing.T, body string) (string, string, string) {
	t.Helper()
	dir := t.TempDir()
	key := filepath.Join(dir, "id_ed25519")
	kh := filepath.Join(dir, "known_hosts")
	for _, p := range []string{key, kh} {
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	body = strings.ReplaceAll(body, "@KEY@", key)
	body = strings.ReplaceAll(body, "@KH@", kh)
	return body, key, kh
}

const validYAML = `
host:
  address: host.example.com
  user: ctmgr
  key: @KEY@
  known_hosts: @KH@
stacks_dir: services
`

func TestLoadValidMinimal(t *testing.T) {
	body, key, kh := fixPaths(t, "host:\n  address: host.example.com\n  user: ctmgr\n  key: @KEY@\n  known_hosts: @KH@\n")
	cfg, err := Load(writeConfig(t, body))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Host.Address != "host.example.com" {
		t.Errorf("Address = %q", cfg.Host.Address)
	}
	if cfg.Host.User != "ctmgr" {
		t.Errorf("User = %q, want %q", cfg.Host.User, "ctmgr")
	}
	if cfg.Host.Key != key {
		t.Errorf("Key = %q, want %q", cfg.Host.Key, key)
	}
	if cfg.Host.KnownHosts != kh {
		t.Errorf("KnownHosts = %q, want %q", cfg.Host.KnownHosts, kh)
	}
	if cfg.StacksDir != DefaultStacksDir {
		t.Errorf("StacksDir = %q, want default %q", cfg.StacksDir, DefaultStacksDir)
	}
}

func TestLoadMinimalDefaultsStacksDir(t *testing.T) {
	body, _, _ := fixPaths(t, "host:\n  address: host.example.com\n  user: ctmgr\n  key: @KEY@\n  known_hosts: @KH@\n")
	cfg, err := Load(writeConfig(t, body))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.StacksDir != DefaultStacksDir {
		t.Errorf("StacksDir = %q, want default %q", cfg.StacksDir, DefaultStacksDir)
	}
}

func TestLoadAddressWithPort(t *testing.T) {
	body, _, _ := fixPaths(t, "host:\n  address: host.example.com:2222\n  user: ctmgr\n  key: @KEY@\n  known_hosts: @KH@\n")
	cfg, err := Load(writeConfig(t, body))
	if err != nil {
		t.Fatalf("Load(valid host:port): %v", err)
	}
	if cfg.Host.Address != "host.example.com:2222" {
		t.Errorf("Address = %q", cfg.Host.Address)
	}
}

func TestLoadMissingFields(t *testing.T) {
	tests := []struct {
		name   string
		body   string
		fields []string // substrings the error must contain
	}{
		{
			name:   "missing address",
			body:   "host:\n  user: ctmgr\n  key: @KEY@\n  known_hosts: @KH@\n",
			fields: []string{"host.address"},
		},
		{
			name:   "missing user",
			body:   "host:\n  address: h\n  key: @KEY@\n  known_hosts: @KH@\n",
			fields: []string{"host.user"},
		},
		{
			name:   "missing key",
			body:   "host:\n  address: h\n  user: ctmgr\n  known_hosts: @KH@\n",
			fields: []string{"host.key"},
		},
		{
			name:   "missing known_hosts",
			body:   "host:\n  address: h\n  user: ctmgr\n  key: @KEY@\n",
			fields: []string{"host.known_hosts", "ssh-keyscan"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body, _, _ := fixPaths(t, tt.body)
			_, err := Load(writeConfig(t, body))
			if err == nil {
				t.Fatal("Load succeeded, want error")
			}
			for _, want := range tt.fields {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not mention %q", err, want)
				}
			}
		})
	}
}

func TestLoadBadPort(t *testing.T) {
	tests := []string{"host.example.com:0", "host.example.com:65536", "host.example.com:notaport"}
	for _, addr := range tests {
		t.Run(addr, func(t *testing.T) {
			body, _, _ := fixPaths(t, "host:\n  address: "+addr+"\n  user: ctmgr\n  key: @KEY@\n  known_hosts: @KH@\n")
			_, err := Load(writeConfig(t, body))
			if err == nil {
				t.Fatal("Load succeeded, want error")
			}
			if !strings.Contains(err.Error(), "host.address") || !strings.Contains(err.Error(), "port") {
				t.Errorf("error %q does not name host.address and port", err)
			}
		})
	}
}

func TestLoadUnknownField(t *testing.T) {
	path := writeConfig(t, "host:\n  address: h\n  user: u\n  key: k\n  known_hosts: kh\nhostt: typo\n")
	_, err := Load(path)
	if err == nil {
		t.Fatal("Load succeeded with unknown field, want error")
	}
	if !strings.Contains(err.Error(), path) {
		t.Errorf("error %q does not carry the file path", err)
	}
	if !strings.Contains(err.Error(), "line") {
		t.Errorf("error %q does not carry line context", err)
	}
	if !strings.Contains(err.Error(), "hostt") {
		t.Errorf("error %q does not name the unknown field", err)
	}
}

func TestLoadEmptyFile(t *testing.T) {
	_, err := Load(writeConfig(t, ""))
	if err == nil || !strings.Contains(err.Error(), "empty") {
		t.Fatalf("Load(empty) = %v, want empty-file error", err)
	}
}

func TestLoadMissingFile(t *testing.T) {
	_, err := Load(filepath.Join(t.TempDir(), "nope.yaml"))
	if err == nil {
		t.Fatal("Load(missing) succeeded, want error")
	}
}

func TestLoadTildeExpansion(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	body, _, _ := fixPaths(t, "host:\n  address: h\n  user: u\n  key: ~/.ssh/id_ed25519\n  known_hosts: ~/.ssh/known_hosts\n")
	// The referenced ~ files must exist relative to the fake home.
	if err := os.MkdirAll(filepath.Join(home, ".ssh"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"id_ed25519", "known_hosts"} {
		if err := os.WriteFile(filepath.Join(home, ".ssh", f), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cfg, err := Load(writeConfig(t, body))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Host.Key != filepath.Join(home, ".ssh", "id_ed25519") {
		t.Errorf("Key = %q, want home-expanded path", cfg.Host.Key)
	}
	if cfg.Host.KnownHosts != filepath.Join(home, ".ssh", "known_hosts") {
		t.Errorf("KnownHosts = %q, want home-expanded path", cfg.Host.KnownHosts)
	}
}

func TestLoadNonexistentKeyPath(t *testing.T) {
	dir := t.TempDir()
	kh := filepath.Join(dir, "known_hosts")
	if err := os.WriteFile(kh, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgPath := writeConfig(t, "host:\n  address: h\n  user: u\n  key: "+filepath.Join(dir, "missing_key")+"\n  known_hosts: "+kh+"\n")
	_, err := Load(cfgPath)
	if err == nil {
		t.Fatal("Load succeeded with missing key, want error")
	}
	if !strings.Contains(err.Error(), "host.key") || !strings.Contains(err.Error(), "missing_key") {
		t.Errorf("error %q does not name host.key and the path", err)
	}
}

func TestLoadWarnsOnWorldReadableKey(t *testing.T) {
	dir := t.TempDir()
	key := filepath.Join(dir, "id_ed25519")
	kh := filepath.Join(dir, "known_hosts")
	for _, p := range []string{key, kh} {
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(key, 0o644); err != nil {
		t.Fatal(err)
	}
	var buf strings.Builder
	old := warnOut
	warnOut = &buf
	defer func() { warnOut = old }()

	cfgPath := writeConfig(t, "host:\n  address: h\n  user: u\n  key: "+key+"\n  known_hosts: "+kh+"\n")
	cfg, err := Load(cfgPath)
	if err != nil {
		t.Fatalf("Load should not fail on a readable key: %v", err)
	}
	if cfg.Host.Key != key {
		t.Errorf("Key = %q", cfg.Host.Key)
	}
	if !strings.Contains(buf.String(), "warning") || !strings.Contains(buf.String(), key) || !strings.Contains(buf.String(), "chmod 600") {
		t.Errorf("stderr = %q, want world-readable warning with fix", buf.String())
	}
}

func TestLoadNoWarnOnTightKeyPerms(t *testing.T) {
	body, _, _ := fixPaths(t, validYAML)
	var buf strings.Builder
	old := warnOut
	warnOut = &buf
	defer func() { warnOut = old }()

	if _, err := Load(writeConfig(t, body)); err != nil {
		t.Fatalf("Load: %v", err)
	}
	if buf.String() != "" {
		t.Errorf("unexpected warning output: %q", buf.String())
	}
}

func TestLoadSSHKeyEnvOverride(t *testing.T) {
	body, _, kh := fixPaths(t, "host:\n  address: h\n  user: u\n  key: @KEY@\n  known_hosts: @KH@\n")
	envKey := filepath.Join(t.TempDir(), "env_key")
	if err := os.WriteFile(envKey, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CTMGR_SSH_KEY", envKey)

	cfg, err := Load(writeConfig(t, body))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Host.Key != envKey {
		t.Errorf("Key = %q, want env override %q", cfg.Host.Key, envKey)
	}
	if cfg.Host.KnownHosts != kh {
		t.Errorf("KnownHosts = %q, want %q", cfg.Host.KnownHosts, kh)
	}
}

func TestLoadSSHKeyEnvEmptyIgnored(t *testing.T) {
	body, key, _ := fixPaths(t, validYAML)
	t.Setenv("CTMGR_SSH_KEY", "")

	cfg, err := Load(writeConfig(t, body))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Host.Key != key {
		t.Errorf("Key = %q, want config value %q (empty env must be ignored)", cfg.Host.Key, key)
	}
}

func TestDefaultPath(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	got, err := DefaultPath()
	if err != nil {
		t.Fatalf("DefaultPath: %v", err)
	}
	want := filepath.Join(home, ".config", "ctmgr", "config.yaml")
	if got != want {
		t.Errorf("DefaultPath = %q, want %q", got, want)
	}
}

func TestExpandPath(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	tests := []struct {
		in, want string
	}{
		{in: "/abs/path", want: "/abs/path"},
		{in: "~", want: home},
		{in: "~/x/y", want: filepath.Join(home, "x", "y")},
	}
	for _, tt := range tests {
		got, err := ExpandPath(tt.in)
		if err != nil {
			t.Errorf("ExpandPath(%q): %v", tt.in, err)
			continue
		}
		if got != tt.want {
			t.Errorf("ExpandPath(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
	if _, err := ExpandPath(""); err == nil {
		t.Error("ExpandPath(\"\") succeeded, want error")
	}
}

func TestValidateStacksDir(t *testing.T) {
	valid := []string{"containers", "/srv/containers", "my_stacks.v2/sub", "a", "srv/Stacks-1.0", "stacks/sub/dir"}
	for _, dir := range valid {
		if err := validateStacksDir(dir); err != nil {
			t.Errorf("validateStacksDir(%q) = %v, want nil", dir, err)
		}
	}
	invalid := []string{
		"x ]; touch /tmp/pwn #", // classic injection payload
		"$(evil)",
		"-relative",
		"`backticks`",
		"$HOME",
		"a;b",
		"my dir",          // space is not allowlisted
		"dir\nline",       // newline
		"   ",             // empty after trimming
		"\t",              // empty after trimming
		"containers/../x", // .. escapes the stacks dir
		"a/./b",           // . segment: misconfiguration, not injection
		"..",              // whole path is ..
		"./x",             // . segment
	}
	for _, dir := range invalid {
		err := validateStacksDir(dir)
		if err == nil {
			t.Errorf("validateStacksDir(%q) succeeded, want error", dir)
			continue
		}
		if !strings.Contains(err.Error(), "stacks_dir may contain only letters, digits, dot, underscore, slash") {
			t.Errorf("error %q lacks the allowlist policy", err)
		}
	}
	for _, dir := range []string{"containers/../x", "a/./b", "..", "./x"} {
		err := validateStacksDir(dir)
		if err == nil {
			t.Fatalf("validateStacksDir(%q) succeeded, want a dot-segment rejection", dir)
		}
		if !strings.Contains(err.Error(), "path segments '.' and '..' are not allowed") {
			t.Errorf("validateStacksDir(%q) error %q does not name the dot-segment rule", dir, err)
		}
	}
	// Dot-free multi-segment paths stay valid (../-style escapes are the
	// only thing the segment check adds).
	for _, dir := range []string{"containers", "a/b", "containers/x/y"} {
		if err := validateStacksDir(dir); err != nil {
			t.Errorf("validateStacksDir(%q) = %v, want nil", dir, err)
		}
	}
}

func TestValidateStacksDirEmptyAfterTrimming(t *testing.T) {
	err := validateStacksDir("   ")
	if err == nil {
		t.Fatal("validateStacksDir(whitespace) succeeded, want error")
	}
	if !strings.Contains(err.Error(), "empty") {
		t.Errorf("error %q does not call out the empty value", err)
	}
}

func TestLoadRejectsHostileStacksDir(t *testing.T) {
	body, _, _ := fixPaths(t, "host:\n  address: h\n  user: u\n  key: @KEY@\n  known_hosts: @KH@\nstacks_dir: \"$(evil)\"\n")
	_, err := Load(writeConfig(t, body))
	if err == nil {
		t.Fatal("Load accepted a hostile stacks_dir, want error")
	}
	if !strings.Contains(err.Error(), "stacks_dir") || !strings.Contains(err.Error(), "letters, digits, dot, underscore, slash") {
		t.Errorf("error %q is not the actionable stacks_dir error", err)
	}
}

func TestLoadRejectsMultipleYAMLDocuments(t *testing.T) {
	body, _, _ := fixPaths(t, validYAML+"---\nhost:\n  address: other.example.com\n")
	path := writeConfig(t, body)
	_, err := Load(path)
	if err == nil {
		t.Fatal("Load accepted a multi-document config, want error")
	}
	if !strings.Contains(err.Error(), "config contains multiple YAML documents") {
		t.Errorf("error %q does not call out multiple YAML documents", err)
	}
	if !strings.Contains(err.Error(), path) {
		t.Errorf("error %q does not carry the file path", err)
	}
}

// TestLoadRejectsMultipleYAMLDocumentsEvenIfSecondDocIsInvalid pins the spec
// decision: a parse error in the second document also surfaces as the
// multi-doc error, not as a YAML syntax error.
func TestLoadRejectsMultipleYAMLDocumentsEvenIfSecondDocIsInvalid(t *testing.T) {
	body, _, _ := fixPaths(t, validYAML+"---\n: :\n  - ]\n")
	if _, err := Load(writeConfig(t, body)); err == nil || !strings.Contains(err.Error(), "config contains multiple YAML documents") {
		t.Fatalf("Load = %v, want the multi-document error", err)
	}
}

func TestLoadWarnsOnGroupWorldWritableKnownHosts(t *testing.T) {
	dir := t.TempDir()
	key := filepath.Join(dir, "id_ed25519")
	kh := filepath.Join(dir, "known_hosts")
	for _, p := range []string{key, kh} {
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(kh, 0o666); err != nil {
		t.Fatal(err)
	}
	var buf strings.Builder
	old := warnOut
	warnOut = &buf
	defer func() { warnOut = old }()

	cfgPath := writeConfig(t, "host:\n  address: h\n  user: u\n  key: "+key+"\n  known_hosts: "+kh+"\n")
	if _, err := Load(cfgPath); err != nil {
		t.Fatalf("Load should not fail on a writable known_hosts: %v", err)
	}
	out := buf.String()
	for _, want := range []string{"warning", "known_hosts " + kh, "group/world-writable", "host-key verification", "chmod 600 " + kh} {
		if !strings.Contains(out, want) {
			t.Errorf("warning %q lacks %q", out, want)
		}
	}
}

func TestValidateAddressLoadLevel(t *testing.T) {
	tests := []struct {
		name    string
		address string
		want    string
	}{
		{name: "user embedded in address", address: "user@host", want: "put the user in host.user, not in the address"},
		{name: "leading whitespace", address: " host", want: "whitespace"},
		{name: "trailing whitespace", address: "host ", want: "whitespace"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body, _, _ := fixPaths(t, "host:\n  address: \""+tt.address+"\"\n  user: ctmgr\n  key: @KEY@\n  known_hosts: @KH@\n")
			_, err := Load(writeConfig(t, body))
			if err == nil {
				t.Fatalf("Load accepted address %q, want error", tt.address)
			}
			if !strings.Contains(err.Error(), tt.want) || !strings.Contains(err.Error(), "host.address") {
				t.Errorf("error %q is not the actionable address error (want %q)", err, tt.want)
			}
		})
	}
}

// TestLoadTrimsOtherFields pins that user/key/known_hosts are trimmed before
// validation, so a stray space in a quoted YAML scalar does not create a
// phantom file path.
func TestLoadTrimsOtherFields(t *testing.T) {
	body, key, kh := fixPaths(t, "host:\n  address: h\n  user: \" ctmgr \"\n  key: \" @KEY@ \"\n  known_hosts: \" @KH@ \"\n")
	cfg, err := Load(writeConfig(t, body))
	if err != nil {
		t.Fatalf("Load with padded fields: %v", err)
	}
	if cfg.Host.User != "ctmgr" {
		t.Errorf("User = %q, want trimmed %q", cfg.Host.User, "ctmgr")
	}
	if cfg.Host.Key != key {
		t.Errorf("Key = %q, want trimmed %q", cfg.Host.Key, key)
	}
	if cfg.Host.KnownHosts != kh {
		t.Errorf("KnownHosts = %q, want trimmed %q", cfg.Host.KnownHosts, kh)
	}
}

func TestValidateAddress(t *testing.T) {
	valid := []string{"host.example.com", "10.0.0.1", "host.example.com:2222", "localhost:1", "localhost:65535"}
	for _, addr := range valid {
		if err := validateAddress(addr); err != nil {
			t.Errorf("validateAddress(%q) = %v, want nil", addr, err)
		}
	}
	invalid := []string{"", "host.example.com:0", "host.example.com:65536", "host.example.com:-1", "host.example.com:x", ":2222", "::1", "a:b:c",
		"user@host", // user belongs in host.user, not the address
		" host",     // leading whitespace
		"host ",     // trailing whitespace
		"ho st",     // internal whitespace
	}
	for _, addr := range invalid {
		err := validateAddress(addr)
		if err == nil {
			t.Errorf("validateAddress(%q) succeeded, want error", addr)
			continue
		}
		switch addr {
		case "user@host":
			if !strings.Contains(err.Error(), "put the user in host.user, not in the address") {
				t.Errorf("error %q lacks the user@host fix", err)
			}
		case " host", "host ", "ho st":
			if !strings.Contains(err.Error(), "whitespace") {
				t.Errorf("error %q does not call out the whitespace", err)
			}
		}
	}
}

func TestValidateShapeAllowsNonexistentPaths(t *testing.T) {
	// ValidateShape is format-only: it must pass with paths that do not
	// exist yet (internal/onboard runs it before writing a config), while a
	// full Load of the same file must still fail on them.
	cfg := Config{
		Host:      HostConfig{Address: "host.example.com:2222", User: "ctmgr", Key: "/definitely/not/here/id_ed25519", KnownHosts: "/definitely/not/here/known_hosts"},
		StacksDir: "containers",
	}
	if err := ValidateShape(cfg); err != nil {
		t.Fatalf("ValidateShape(%+v) = %v, want nil", cfg, err)
	}

	body := "host:\n  address: host.example.com:2222\n  user: ctmgr\n  key: /definitely/not/here/id_ed25519\n  known_hosts: /definitely/not/here/known_hosts\n"
	_, err := Load(writeConfig(t, body))
	if err == nil {
		t.Fatal("Load with nonexistent key/known_hosts succeeded, want error")
	}
	if !strings.Contains(err.Error(), "/definitely/not/here/id_ed25519") {
		t.Errorf("error %q does not name the missing key path", err)
	}
}

func TestValidateShapeEmptyStacksDirIsValid(t *testing.T) {
	// Load defaults an empty stacks_dir, so the shape rules accept it;
	// init substitutes the default before writing.
	cfg := Config{Host: HostConfig{Address: "h", User: "u", Key: "k", KnownHosts: "kh"}}
	if err := ValidateShape(cfg); err != nil {
		t.Fatalf("ValidateShape with empty stacks_dir = %v, want nil", err)
	}
}

func TestValidateShapeRejects(t *testing.T) {
	cases := []struct {
		name string
		cfg  Config
		want string // substring of the expected error
	}{
		{"missing address", Config{}, "host.address is required"},
		{"address with @", Config{Host: HostConfig{Address: "u@h", User: "u", Key: "k", KnownHosts: "kh"}}, "put the user in host.user"},
		{"address with whitespace", Config{Host: HostConfig{Address: "h ", User: "u", Key: "k", KnownHosts: "kh"}}, "whitespace"},
		{"missing user", Config{Host: HostConfig{Address: "h", Key: "k", KnownHosts: "kh"}}, "host.user is required"},
		{"missing key", Config{Host: HostConfig{Address: "h", User: "u", KnownHosts: "kh"}}, "host.key is required"},
		{"missing known_hosts", Config{Host: HostConfig{Address: "h", User: "u", Key: "k"}}, "host.known_hosts is required"},
		{"hostile stacks_dir", Config{Host: HostConfig{Address: "h", User: "u", Key: "k", KnownHosts: "kh"}, StacksDir: "$(evil)"}, "letters, digits, dot, underscore, slash"},
		{"stacks_dir dash prefix", Config{Host: HostConfig{Address: "h", User: "u", Key: "k", KnownHosts: "kh"}, StacksDir: "-x"}, "must not start with"},
	}
	for _, tc := range cases {
		err := ValidateShape(tc.cfg)
		if err == nil {
			t.Errorf("%s: ValidateShape succeeded, want error", tc.name)
			continue
		}
		if !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: error %q lacks %q", tc.name, err, tc.want)
		}
	}
}
