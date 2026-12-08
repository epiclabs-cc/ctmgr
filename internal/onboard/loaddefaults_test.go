package onboard

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/epiclabs-cc/ctmgr/internal/config"
)

// writeLoadConfig writes a config file and returns its path.
func writeLoadConfig(t *testing.T, dir, body string) string {
	t.Helper()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadConfigDefaultsKeyNeedNotExist(t *testing.T) {
	// The core leniency contract: a valid config pointing at key/known_hosts
	// files that do not exist yet must load fine.
	dir := t.TempDir()
	path := writeLoadConfig(t, dir, "host:\n  address: host.example.com\n  user: ctmgr\n  key: "+filepath.Join(dir, "missing_key")+"\n  known_hosts: "+filepath.Join(dir, "missing_kh")+"\n")

	cfg, err := LoadConfigDefaults(path)
	if err != nil {
		t.Fatalf("LoadConfigDefaults: %v", err)
	}
	if cfg.Host.Address != "host.example.com" || cfg.Host.User != "ctmgr" {
		t.Errorf("cfg = %+v, want address/user carried through", cfg)
	}
	if cfg.Host.Key != filepath.Join(dir, "missing_key") || cfg.Host.KnownHosts != filepath.Join(dir, "missing_kh") {
		t.Errorf("key paths = %q / %q, want the written (absolute) paths", cfg.Host.Key, cfg.Host.KnownHosts)
	}
}

func TestLoadConfigDefaultsHostsFormProjectsSingleEntry(t *testing.T) {
	// ADR-0012: a hosts-form config with ONE entry must populate the legacy
	// view ssh-keygen reads — user/address/key real, not placeholders — so
	// the printed ssh-copy-id line is directly runnable. The printed line is
	// proven further down by feeding the loaded defaults into GenerateKey.
	dir := t.TempDir()
	key := filepath.Join(dir, "key")
	kh := filepath.Join(dir, "kh")
	for _, f := range []string{key, kh} {
		if err := os.WriteFile(f, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	path := writeLoadConfig(t, dir, "hosts:\n  ct-a:\n    address: host.example.com\n    user: ctmgr\n    key: "+key+"\n    known_hosts: "+kh+"\n")

	cfg, err := LoadConfigDefaults(path)
	if err != nil {
		t.Fatalf("LoadConfigDefaults: %v", err)
	}
	if cfg.Host.Address != "host.example.com" || cfg.Host.User != "ctmgr" {
		t.Errorf("Host = %+v, want the ct-a entry projected into the legacy view", cfg.Host)
	}
	if cfg.Host.Key != key || cfg.Host.KnownHosts != kh {
		t.Errorf("key paths = %q / %q, want the ct-a entry's (absolute) paths", cfg.Host.Key, cfg.Host.KnownHosts)
	}

	// The printed ssh-copy-id line is real, not placeholders: GenerateKey
	// fed with the loaded defaults must produce user@address. GenerateKey
	// refuses existing keys, so it points at a fresh (non-existent) path.
	fresh := filepath.Join(dir, "generated")
	run := func(args []string) error { return nil }
	msg, err := GenerateKey(fresh, cfg.Host.User, cfg.Host.Address, run)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	if !strings.Contains(msg, "ssh-copy-id -i '"+fresh+".pub' ctmgr@host.example.com") {
		t.Errorf("message %q: want the real ssh-copy-id line (no <user>/<host> placeholders)", msg)
	}
	if strings.Contains(msg, "<user>") || strings.Contains(msg, "<host>") {
		t.Errorf("message %q: placeholders leaked into a hosts-form config's defaults", msg)
	}
}

func TestLoadConfigDefaultsHostsFormTwoEntriesDefaultsToDefaultEntry(t *testing.T) {
	// Several hosts: the projection picks the "default" entry when the
	// config defines one (documented choice in LoadConfigDefaults).
	dir := t.TempDir()
	key := filepath.Join(dir, "key")
	kh := filepath.Join(dir, "kh")
	for _, f := range []string{key, kh} {
		if err := os.WriteFile(f, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	path := writeLoadConfig(t, dir, "hosts:\n  ct-a:\n    address: a.example.com\n    user: ua\n    key: "+key+"\n    known_hosts: "+kh+"\n  default:\n    address: d.example.com\n    user: ud\n    key: "+key+"\n    known_hosts: "+kh+"\n")

	cfg, err := LoadConfigDefaults(path)
	if err != nil {
		t.Fatalf("LoadConfigDefaults: %v", err)
	}
	if cfg.Host.Address != "d.example.com" || cfg.Host.User != "ud" {
		t.Errorf("Host = %+v, want the \"default\" entry projected (documented choice)", cfg.Host)
	}
}

func TestLoadConfigDefaultsHostsFormNoDefaultEntryLeavesLegacyEmpty(t *testing.T) {
	// Several hosts, no "default" entry: the legacy fields stay empty —
	// ssh-keygen cannot guess which host a multi-host key is for, so the
	// printed commands carry the <user>/<host> placeholders (the Detail
	// note). Shape validation still applies to every entry.
	dir := t.TempDir()
	path := writeLoadConfig(t, dir, "hosts:\n  ct-a:\n    address: a.example.com\n    user: ua\n    key: "+filepath.Join(dir, "k")+"\n    known_hosts: "+filepath.Join(dir, "kh")+"\n  ct-b:\n    address: b.example.com\n    user: ub\n    key: "+filepath.Join(dir, "k")+"\n    known_hosts: "+filepath.Join(dir, "kh")+"\n")

	cfg, err := LoadConfigDefaults(path)
	if err != nil {
		t.Fatalf("LoadConfigDefaults: %v", err)
	}
	if cfg.Host != (config.HostConfig{}) {
		t.Errorf("Host = %+v, want the zero value (placeholders path)", cfg.Host)
	}
}

func TestLoadConfigDefaultsMissingFileWrapsErrNotExist(t *testing.T) {
	_, err := LoadConfigDefaults(filepath.Join(t.TempDir(), "nope.yaml"))
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("LoadConfigDefaults(missing) = %v, want an error wrapping os.ErrNotExist", err)
	}
}

func TestLoadConfigDefaultsEmptyFileWrapsErrNotExist(t *testing.T) {
	_, err := LoadConfigDefaults(writeLoadConfig(t, t.TempDir(), ""))
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("LoadConfigDefaults(empty) = %v, want an error wrapping os.ErrNotExist", err)
	}
	if !strings.Contains(err.Error(), "empty") {
		t.Errorf("error %q should mention the empty file", err)
	}
}

func TestLoadConfigDefaultsMatchesLoad(t *testing.T) {
	// With the referenced files present, the defaults loader must agree with
	// config.Load on every field it promises to mirror (host + stacks_dir).
	// Backup is deliberately NOT compared field-for-field since M3: Load
	// applies the backup defaults (dir/remote_dir/mode/keep_remote/timezone),
	// while LoadConfigDefaults is lenient and shape-only — it carries backup
	// fields through as written and defaults nothing.
	dir := t.TempDir()
	key := filepath.Join(dir, "key")
	kh := filepath.Join(dir, "kh")
	for _, f := range []string{key, kh} {
		if err := os.WriteFile(f, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	body := "host:\n  address: host.example.com\n  user: ctmgr\n  key: " + key + "\n  known_hosts: " + kh + "\nstacks_dir: containers\n"
	path := writeLoadConfig(t, dir, body)

	fromLoad, err := config.Load(path)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	fromDefaults, err := LoadConfigDefaults(path)
	if err != nil {
		t.Fatalf("LoadConfigDefaults: %v", err)
	}
	// reflect.DeepEqual (not ==): Config gained a map field (stacks, M3),
	// making the struct non-comparable. Compare the mirrored subsets only.
	if !reflect.DeepEqual(fromLoad.Host, fromDefaults.Host) {
		t.Errorf("LoadConfigDefaults.Host = %+v, want config.Load's %+v", fromDefaults.Host, fromLoad.Host)
	}
	if fromLoad.StacksDir != fromDefaults.StacksDir {
		t.Errorf("LoadConfigDefaults.StacksDir = %q, want config.Load's %q", fromDefaults.StacksDir, fromLoad.StacksDir)
	}
}

func TestLoadConfigDefaultsSSHKeyEnvAndTilde(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CTMGR_SSH_KEY", "/env/key")
	path := writeLoadConfig(t, t.TempDir(), "host:\n  address: h\n  user: ctmgr\n  key: ~/.ssh/ctmgr_ed25519\n  known_hosts: ~/.ssh/known_hosts\n")

	cfg, err := LoadConfigDefaults(path)
	if err != nil {
		t.Fatalf("LoadConfigDefaults: %v", err)
	}
	if cfg.Host.Key != "/env/key" {
		t.Errorf("Key = %q, want the CTMGR_SSH_KEY override", cfg.Host.Key)
	}
	if want := filepath.Join(home, ".ssh", "known_hosts"); cfg.Host.KnownHosts != want {
		t.Errorf("KnownHosts = %q, want %q", cfg.Host.KnownHosts, want)
	}
}

func TestLoadConfigDefaultsInvalidShapeSurfaces(t *testing.T) {
	// A config error that is NOT "no config yet" must surface as-is: the user
	// should fix the file rather than silently lose its defaults.
	dir := t.TempDir()
	kh := filepath.Join(dir, "kh")
	if err := os.WriteFile(kh, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Run("missing key field", func(t *testing.T) {
		path := writeLoadConfig(t, dir, "host:\n  address: h\n  user: ctmgr\n  known_hosts: "+kh+"\n")
		_, err := LoadConfigDefaults(path)
		if err == nil || !strings.Contains(err.Error(), "host.key is required") {
			t.Fatalf("LoadConfigDefaults(no key field) = %v, want the actionable ValidateShape error", err)
		}
	})
	t.Run("unknown field", func(t *testing.T) {
		path := writeLoadConfig(t, dir, "host:\n  address: h\n  user: ctmgr\n  key: "+filepath.Join(dir, "k")+"\n  known_hosts: "+kh+"\nunknown: x\n")
		_, err := LoadConfigDefaults(path)
		if !errors.Is(err, os.ErrNotExist) && (err == nil || !strings.Contains(err.Error(), "invalid config")) {
			t.Fatalf("LoadConfigDefaults(unknown field) = %v, want the strict-decode error", err)
		}
		if err == nil || errors.Is(err, os.ErrNotExist) {
			t.Fatalf("LoadConfigDefaults(unknown field) = %v, want a hard error (not ErrNotExist fallback)", err)
		}
	})
	t.Run("bad address", func(t *testing.T) {
		path := writeLoadConfig(t, dir, "host:\n  address: bad@host\n  user: ctmgr\n  key: "+filepath.Join(dir, "k")+"\n  known_hosts: "+kh+"\n")
		_, err := LoadConfigDefaults(path)
		if err == nil || errors.Is(err, os.ErrNotExist) || !strings.Contains(err.Error(), "host.address") {
			t.Fatalf("LoadConfigDefaults(bad address) = %v, want the ValidateShape error", err)
		}
	})
	t.Run("multiple documents", func(t *testing.T) {
		path := writeLoadConfig(t, dir, "host:\n  address: h\n  user: ctmgr\n  key: "+filepath.Join(dir, "k")+"\n  known_hosts: "+kh+"\n---\nhost:\n  address: h2\n  user: u\n  key: k\n  known_hosts: kh\n")
		_, err := LoadConfigDefaults(path)
		if err == nil || !strings.Contains(err.Error(), "multiple YAML documents") {
			t.Fatalf("LoadConfigDefaults(multi-doc) = %v, want the multi-doc error", err)
		}
	})
}
