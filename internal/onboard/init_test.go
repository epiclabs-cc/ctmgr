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

// promptCall records one prompt invocation.
type promptCall struct {
	label string
	def   string
}

// promptRule answers prompts whose label matches; the first matching rule
// wins, and a prompt with no matching rule answers "" (the default).
type promptRule struct {
	match  func(label string) bool
	answer string
}

// scriptedPrompt returns a prompt func driven by rules plus a pointer to the
// recorded calls, so tests can assert which fields were prompted with which
// defaults.
func scriptedPrompt(rules ...promptRule) (func(label, def string) (string, error), *[]promptCall) {
	calls := []promptCall{}
	return func(label, def string) (string, error) {
		calls = append(calls, promptCall{label, def})
		for _, r := range rules {
			if r.match(label) {
				return r.answer, nil
			}
		}
		return "", nil
	}, &calls
}

// fullCfg is a complete, valid flag-driven config (paths under a temp dir
// that does not exist yet — ValidateShape has no file checks).
func fullCfg(dir string) config.Config {
	return config.Config{
		Host: config.HostConfig{
			Address:    "host.example.com",
			User:       "ctmgr",
			Key:        filepath.Join(dir, "key"),
			KnownHosts: filepath.Join(dir, "known_hosts"),
		},
		StacksDir: "services",
	}
}

func mustWrite(t *testing.T, path, body string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
}

func TestInitConfigRefusesExistingFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	const original = "host:\n  address: keep-me\n"
	mustWrite(t, path, original, 0o600)

	_, err := InitConfig(path, fullCfg(dir), nil)
	if err == nil {
		t.Fatal("InitConfig over an existing file succeeded, want error")
	}
	if !strings.Contains(err.Error(), path) || !strings.Contains(err.Error(), "never overwrites") {
		t.Errorf("error %q must name the path and the no-overwrite policy", err)
	}
	if got, _ := os.ReadFile(path); string(got) != original {
		t.Errorf("existing file changed: %q, want %q untouched", got, original)
	}
}

func TestInitConfigNonInteractiveWrite(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sub", "config.yaml")

	written, err := InitConfig(path, fullCfg(dir), nil)
	if err != nil {
		t.Fatalf("InitConfig: %v", err)
	}
	if written != path {
		t.Errorf("written = %q, want the resolved path %q", written, path)
	}
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"address: host.example.com", "user: ctmgr",
		"key: " + filepath.Join(dir, "key"),
		"known_hosts: " + filepath.Join(dir, "known_hosts"),
		"stacks_dir: services",
	} {
		if !strings.Contains(string(body), want) {
			t.Errorf("written config %q: missing %q", body, want)
		}
	}
}

func TestInitConfigNonInteractiveMissingFields(t *testing.T) {
	dir := t.TempDir()
	for name, cfg := range map[string]config.Config{
		"empty address": {Host: config.HostConfig{User: "u", Key: "k", KnownHosts: "kh"}},
		"empty user":    {Host: config.HostConfig{Address: "h", Key: "k", KnownHosts: "kh"}},
		"empty key":     {Host: config.HostConfig{Address: "h", User: "u", KnownHosts: "kh"}},
	} {
		path := filepath.Join(dir, name+".yaml")
		_, err := InitConfig(path, cfg, nil)
		if err == nil {
			t.Errorf("%s: InitConfig succeeded non-interactively, want validation error", name)
		}
		if _, serr := os.Stat(path); !errors.Is(serr, os.ErrNotExist) {
			t.Errorf("%s: config file was written despite the error", name)
		}
	}
}

func TestInitConfigInteractiveDefaults(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	// Answer only the address; everything else takes its default.
	prompt, calls := scriptedPrompt(promptRule{
		match:  func(label string) bool { return strings.HasPrefix(label, "Container host address") },
		answer: "host.example.com",
	})

	written, err := InitConfig(path, config.Config{}, prompt)
	if err != nil {
		t.Fatalf("InitConfig: %v", err)
	}
	wantKey, _ := config.ExpandPath("~/.ssh/ctmgr_ed25519")
	wantKH, _ := config.ExpandPath("~/.ssh/known_hosts")
	for _, want := range []promptCall{
		{label: "Container host address (\"host\" or \"host:port\")"},
		{label: "SSH user to connect as", def: currentUserForTest(t)},
		{label: "Path to the private SSH key", def: "~/.ssh/ctmgr_ed25519"},
		{label: "Path to the known_hosts file", def: "~/.ssh/known_hosts"},
		{label: "Remote stacks directory", def: "containers"},
	} {
		found := false
		for _, c := range *calls {
			if c.label == want.label && c.def == want.def {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("prompts %v: missing %v", *calls, want)
		}
	}
	body, _ := os.ReadFile(written)
	for _, want := range []string{
		"address: host.example.com",
		"user: " + currentUserForTest(t),
		"key: " + wantKey,
		"known_hosts: " + wantKH,
		"stacks_dir: containers",
	} {
		if !strings.Contains(string(body), want) {
			t.Errorf("written config %q: missing %q", body, want)
		}
	}
}

func TestInitConfigRepromptsInvalidField(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	// First address answer is invalid (user@ form); the re-prompt (whose
	// label carries the validation error) fixes it.
	prompt, _ := scriptedPrompt(
		promptRule{
			match:  func(label string) bool { return label == "Container host address (\"host\" or \"host:port\")" },
			answer: "ops@host.example.com",
		},
		promptRule{
			match:  func(label string) bool { return strings.Contains(label, "contains \"@\"") },
			answer: "host.example.com",
		},
	)

	written, err := InitConfig(path, config.Config{}, prompt)
	if err != nil {
		t.Fatalf("InitConfig: %v", err)
	}
	body, _ := os.ReadFile(written)
	if !strings.Contains(string(body), "address: host.example.com") {
		t.Errorf("written config %q: want the corrected address", body)
	}
}

func TestInitConfigRepromptBounded(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	// Always answer an invalid address: the loop must give up, not spin.
	alwaysBad := func(label, def string) (string, error) { return "bad@host", nil }

	_, err := InitConfig(path, config.Config{}, alwaysBad)
	if err == nil {
		t.Fatal("InitConfig with a permanently invalid answer succeeded, want error")
	}
	if !strings.Contains(err.Error(), "host.address") {
		t.Errorf("error %q does not name the offending field", err)
	}
	if _, serr := os.Stat(path); !errors.Is(serr, os.ErrNotExist) {
		t.Error("config file was written despite the error")
	}
}

func TestInitConfigInvalidShapeNoFile(t *testing.T) {
	dir := t.TempDir()
	cfg := fullCfg(dir)
	cfg.Host.Address = "host example" // whitespace → invalid shape
	path := filepath.Join(dir, "config.yaml")
	_, err := InitConfig(path, cfg, nil)
	if err == nil {
		t.Fatal("InitConfig with an invalid address succeeded, want error")
	}
	if !strings.Contains(err.Error(), "whitespace") {
		t.Errorf("error %q does not carry the shape rule", err)
	}
	if _, serr := os.Stat(path); !errors.Is(serr, os.ErrNotExist) {
		t.Error("config file was written despite invalid shape")
	}
}

func TestInitConfigModesAndRoundTrip(t *testing.T) {
	dir := t.TempDir()
	key := filepath.Join(dir, "key")
	kh := filepath.Join(dir, "known_hosts")
	mustWrite(t, key, "PRIVATE", 0o600)
	mustWrite(t, kh, "host ssh-ed25519 AAAA", 0o600)
	// config.Load applies CTMGR_SSH_KEY; keep the test hermetic.
	t.Setenv("CTMGR_SSH_KEY", "")

	cfg := fullCfg(dir)
	path := filepath.Join(dir, "deep", "nested", "config.yaml")
	written, err := InitConfig(path, cfg, nil)
	if err != nil {
		t.Fatalf("InitConfig: %v", err)
	}

	fi, err := os.Stat(written)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("config file mode = %04o, want 0600", fi.Mode().Perm())
	}
	dirFi, err := os.Stat(filepath.Dir(written))
	if err != nil {
		t.Fatal(err)
	}
	if dirFi.Mode().Perm() != 0o700 {
		t.Errorf("parent dir mode = %04o, want 0700", dirFi.Mode().Perm())
	}

	loaded, err := config.Load(written)
	if err != nil {
		t.Fatalf("config.Load on the file init wrote: %v", err)
	}
	cfg.Host.Key = key // loaded form has ~ expanded; ours was already absolute
	cfg.Host.KnownHosts = kh
	// M3: config.Load applies the backup defaults (dir/remote_dir/mode/
	// keep_remote/timezone); fullCfg writes no backup section, so mirror those
	// defaults onto the want side. DefaultBackupDir is ~-prefixed and gets
	// expanded locally by Load.
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	cfg.Backup = config.BackupConfig{
		Dir:        filepath.Join(home, "backups", "ctmgr"),
		RemoteDir:  config.DefaultBackupRemoteDir,
		Mode:       config.DefaultBackupMode,
		Timezone:   config.DefaultBackupTimezone,
		KeepRemote: config.DefaultBackupKeep,
	}
	// ADR-0012: config.Load normalizes the legacy block into the multi-host
	// model — one implicit host named "default" (with the resolved stacks
	// dir) and the (empty) per-host stacks map under it.
	legacy := cfg.Host
	legacy.StacksDir = "services" // resolved: the global stacks_dir
	cfg.Hosts = map[string]config.HostConfig{"default": legacy}
	cfg.StacksByHost = map[string]map[string]config.StackConfig{"default": nil}
	// reflect.DeepEqual (not ==): Config gained a map field (stacks, M3),
	// making the struct non-comparable.
	if !reflect.DeepEqual(loaded, cfg) {
		t.Errorf("round trip mismatch:\n got %+v\nwant %+v", loaded, cfg)
	}
}

func TestInitConfigTildeExpansion(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	dir := t.TempDir()
	cfg := fullCfg(dir)
	cfg.Host.Key = "~/.ssh/ctmgr_ed25519"
	cfg.Host.KnownHosts = "~/known_hosts"
	path := filepath.Join(dir, "config.yaml")

	written, err := InitConfig(path, cfg, nil)
	if err != nil {
		t.Fatalf("InitConfig: %v", err)
	}
	body, _ := os.ReadFile(written)
	if !strings.Contains(string(body), "key: "+filepath.Join(home, ".ssh", "ctmgr_ed25519")) {
		t.Errorf("written config %q: key ~ was not expanded", body)
	}
	if !strings.Contains(string(body), "known_hosts: "+filepath.Join(home, "known_hosts")) {
		t.Errorf("written config %q: known_hosts ~ was not expanded", body)
	}
}

// currentUserForTest returns the OS user name the same way the default
// prompt does, for asserting prompted defaults.
func currentUserForTest(t *testing.T) string {
	t.Helper()
	name, err := currentUser()
	if err != nil || name == "" {
		t.Fatalf("currentUser: %v (%q)", err, name)
	}
	return name
}
