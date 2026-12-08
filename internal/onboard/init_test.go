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

	_, err := InitConfig(path, "default", fullCfg(dir), nil)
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

	written, err := InitConfig(path, "default", fullCfg(dir), nil)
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
		_, err := InitConfig(path, "default", cfg, nil)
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
	// Answer the host name and the address; everything else takes its
	// default — except stacks_dir, which is answered non-default ("services")
	// so the written file carries it (the default "containers" stays
	// implicit in the new format).
	prompt, calls := scriptedPrompt(
		promptRule{
			match:  func(label string) bool { return strings.HasPrefix(label, "Container host address") },
			answer: "host.example.com",
		},
		promptRule{
			match:  func(label string) bool { return label == "Remote stacks directory" },
			answer: "services",
		},
	)

	written, err := InitConfig(path, "", config.Config{}, prompt)
	if err != nil {
		t.Fatalf("InitConfig: %v", err)
	}
	wantKey, _ := config.ExpandPath("~/.ssh/ctmgr_ed25519")
	wantKH, _ := config.ExpandPath("~/.ssh/known_hosts")
	for _, want := range []promptCall{
		{label: "host name", def: "default"},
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
		"hosts:",
		"address: host.example.com",
		"user: " + currentUserForTest(t),
		"key: " + wantKey,
		"known_hosts: " + wantKH,
		"stacks_dir: services",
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

	written, err := InitConfig(path, "default", config.Config{}, prompt)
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
	// Always answer an invalid value: the loop must give up, not spin.
	// With the hosts-form scaffold projection, stacks_dir is validated
	// before the hosts entries (config.ValidateShape), so the first
	// offending field is stacks_dir.
	alwaysBad := func(label, def string) (string, error) { return "bad@host", nil }

	_, err := InitConfig(path, "default", config.Config{}, alwaysBad)
	if err == nil {
		t.Fatal("InitConfig with a permanently invalid answer succeeded, want error")
	}
	if !strings.Contains(err.Error(), "stacks_dir") {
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
	_, err := InitConfig(path, "default", cfg, nil)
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

	path := filepath.Join(dir, "deep", "nested", "config.yaml")
	written, err := InitConfig(path, "ct-a", fullCfg(dir), nil)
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
	// The written shape is the NEW hosts: form (ADR-0012): after Load the
	// entry named by init's host-name argument is populated, with the
	// resolved stacks dir; the legacy mirrors stay empty. M3: config.Load
	// applies the backup defaults (dir/remote_dir/mode/keep_remote/
	// timezone); init writes no backup section, so mirror those defaults.
	// DefaultBackupDir is ~-prefixed and gets expanded locally by Load.
	// Phase 2 (ADR-0013): config.Load applies the serve defaults the same
	// way — init writes no serve section, so mirror those too (DB path
	// expanded locally, loopback listen).
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	want := config.Config{
		StacksDir: "services", // the global stacks_dir init wrote
		Backup: config.BackupConfig{
			Dir:        filepath.Join(home, "backups", "ctmgr"),
			RemoteDir:  config.DefaultBackupRemoteDir,
			Mode:       config.DefaultBackupMode,
			Timezone:   config.DefaultBackupTimezone,
			KeepRemote: config.DefaultBackupKeep,
		},
		Serve: config.ServeConfig{
			DB:     filepath.Join(home, ".local", "share", "ctmgr", "ctmgr.db"),
			Listen: config.DefaultServeListen,
		},
		Hosts: map[string]config.HostConfig{
			"ct-a": {
				Address:    "host.example.com",
				User:       "ctmgr",
				Key:        key,
				KnownHosts: kh,
				StacksDir:  "services", // resolved: the global stacks_dir
			},
		},
		StacksByHost: map[string]map[string]config.StackConfig{"ct-a": nil},
	}
	// reflect.DeepEqual (not ==): Config carries map fields, making the
	// struct non-comparable.
	if !reflect.DeepEqual(loaded, want) {
		t.Errorf("round trip mismatch:\n got %+v\nwant %+v", loaded, want)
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

	written, err := InitConfig(path, "default", cfg, nil)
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

// TestInitConfigHostsShape asserts the written YAML shape in the NEW format
// (ADR-0012): the hosts: map with the one scaffolded entry, the default
// stacks_dir left implicit, and NO legacy host: key. The file round-trips
// through config.Load with Hosts["default"] populated.
func TestInitConfigHostsShape(t *testing.T) {
	dir := t.TempDir()
	key := filepath.Join(dir, "key")
	kh := filepath.Join(dir, "known_hosts")
	mustWrite(t, key, "PRIVATE", 0o600)
	mustWrite(t, kh, "host ssh-ed25519 AAAA", 0o600)
	t.Setenv("CTMGR_SSH_KEY", "")

	path := filepath.Join(dir, "config.yaml")
	written, err := InitConfig(path, "", config.Config{
		Host: config.HostConfig{
			Address:    "host.example.com",
			User:       "ctmgr",
			Key:        key,
			KnownHosts: kh,
		},
		// stacks_dir left empty → the default "containers" must stay
		// implicit (not written).
	}, nil)
	if err != nil {
		t.Fatalf("InitConfig: %v", err)
	}
	body, err := os.ReadFile(written)
	if err != nil {
		t.Fatal(err)
	}
	got := string(body)
	if !strings.HasPrefix(got, "hosts:\n") {
		t.Errorf("written config %q does not start with the hosts: key", got)
	}
	if !strings.Contains(got, "    default:\n") {
		t.Errorf("written config %q lacks the default host entry", got)
	}
	if strings.Contains(got, "\nhost:") || strings.HasPrefix(got, "host:") {
		t.Errorf("written config %q carries the legacy host: key", got)
	}
	if strings.Contains(got, "stacks_dir") {
		t.Errorf("written config %q writes the default stacks_dir (must stay implicit)", got)
	}

	loaded, err := config.Load(written)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	hc, ok := loaded.Hosts["default"]
	if !ok {
		t.Fatalf("loaded.Hosts = %+v, want a \"default\" entry", loaded.Hosts)
	}
	if hc.Address != "host.example.com" || hc.User != "ctmgr" || hc.Key != key || hc.KnownHosts != kh {
		t.Errorf("loaded.Hosts[\"default\"] = %+v, want the scaffolded fields", hc)
	}
	if loaded.StacksDir != config.DefaultStacksDir {
		t.Errorf("loaded.StacksDir = %q, want the default %q", loaded.StacksDir, config.DefaultStacksDir)
	}
}

// TestInitConfigHostNameFlag proves a --host-name-style name flows into the
// written hosts: map key and round-trips through config.Load.
func TestInitConfigHostNameFlag(t *testing.T) {
	dir := t.TempDir()
	key := filepath.Join(dir, "key")
	kh := filepath.Join(dir, "known_hosts")
	mustWrite(t, key, "PRIVATE", 0o600)
	mustWrite(t, kh, "host ssh-ed25519 AAAA", 0o600)
	t.Setenv("CTMGR_SSH_KEY", "")

	path := filepath.Join(dir, "config.yaml")
	written, err := InitConfig(path, "ct-b", fullCfg(dir), nil)
	if err != nil {
		t.Fatalf("InitConfig: %v", err)
	}
	body, _ := os.ReadFile(written)
	if !strings.Contains(string(body), "    ct-b:\n") {
		t.Errorf("written config %q lacks the ct-b hosts entry", body)
	}
	loaded, err := config.Load(written)
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	if _, ok := loaded.Hosts["ct-b"]; !ok {
		t.Errorf("loaded.Hosts = %+v, want a \"ct-b\" entry", loaded.Hosts)
	}
}

// TestInitConfigHostNameInvalidRefusal proves a non-interactive host name
// outside the charset is refused (no file written), naming the rule.
func TestInitConfigHostNameInvalidRefusal(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	_, err := InitConfig(path, "bad.name", fullCfg(dir), nil)
	if err == nil {
		t.Fatal("InitConfig with an invalid host name succeeded, want error")
	}
	if !strings.Contains(err.Error(), "invalid host name") {
		t.Errorf("error %q does not carry the host-name rule", err)
	}
	if _, serr := os.Stat(path); !errors.Is(serr, os.ErrNotExist) {
		t.Error("config file was written despite the invalid host name")
	}
}

// TestInitConfigHostNameRepromptAndBounded proves the interactive host-name
// charset check re-asks (bounded): an invalid first answer is corrected on
// the re-ask, and a permanently invalid answer gives up with the rule named.
func TestInitConfigHostNameRepromptAndBounded(t *testing.T) {
	dir := t.TempDir()

	t.Run("re-ask fixes an invalid name", func(t *testing.T) {
		path := filepath.Join(dir, "fixed.yaml")
		prompt, _ := scriptedPrompt(
			promptRule{
				match:  func(label string) bool { return strings.HasPrefix(label, "Container host address") },
				answer: "host.example.com",
			},
			promptRule{
				match:  func(label string) bool { return strings.HasPrefix(label, "SSH user") },
				answer: "ctmgr",
			},
			promptRule{
				match:  func(label string) bool { return strings.HasPrefix(label, "Path to the private SSH key") },
				answer: filepath.Join(dir, "key"),
			},
			promptRule{
				match:  func(label string) bool { return strings.HasPrefix(label, "Path to the known_hosts file") },
				answer: filepath.Join(dir, "kh"),
			},
			promptRule{
				match:  func(label string) bool { return strings.HasPrefix(label, "host name — ") },
				answer: "ct-b",
			},
		)
		// First answer ("bad name") hits the charset rule; the re-ask (whose
		// label carries the error) answers "ct-b".
		answerHost := []string{"bad name"}
		prompt2 := func(label, def string) (string, error) {
			if strings.HasPrefix(label, "host name") {
				if len(answerHost) == 1 {
					v := answerHost[0]
					answerHost = nil
					return v, nil
				}
			}
			return prompt(label, def)
		}
		written, err := InitConfig(path, "", config.Config{}, prompt2)
		if err != nil {
			t.Fatalf("InitConfig: %v", err)
		}
		body, _ := os.ReadFile(written)
		if !strings.Contains(string(body), "    ct-b:\n") {
			t.Errorf("written config %q lacks the corrected ct-b entry", body)
		}
	})

	t.Run("permanently invalid name gives up", func(t *testing.T) {
		path := filepath.Join(dir, "stubborn.yaml")
		alwaysBad := func(label, def string) (string, error) { return "bad name", nil }
		_, err := InitConfig(path, "", config.Config{}, alwaysBad)
		if err == nil {
			t.Fatal("InitConfig with a permanently invalid host name succeeded, want error")
		}
		if !strings.Contains(err.Error(), "invalid host name") {
			t.Errorf("error %q does not carry the host-name rule", err)
		}
		if _, serr := os.Stat(path); !errors.Is(serr, os.ErrNotExist) {
			t.Error("config file was written despite the invalid host name")
		}
	})
}

// TestInitConfigRepromptTargetsAddressField runs the hosts-form bad-address
// case end to end: the @-form address error's fix text names host.user, but
// the FieldError's Field says host.address — so the re-prompt must target
// the ADDRESS prompt (routed via errors.As on Field), never the user prompt.
func TestInitConfigRepromptTargetsAddressField(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	cfg := fullCfg(dir)
	cfg.Host.Address = "ops@host.example.com" // invalid @-form; the fix text says "put the user in host.user"
	prompt, calls := scriptedPrompt(
		promptRule{
			match:  func(label string) bool { return strings.Contains(label, `contains "@"`) },
			answer: "host.example.com",
		},
	)

	written, err := InitConfig(path, "default", cfg, prompt)
	if err != nil {
		t.Fatalf("InitConfig: %v", err)
	}
	if len(*calls) != 1 {
		t.Fatalf("prompts %v: want exactly one call — the address re-prompt", *calls)
	}
	c := (*calls)[0]
	if !strings.HasPrefix(c.label, "Container host address") {
		t.Errorf("re-prompt label %q: routed away from the address field", c.label)
	}
	// The label carries the error text, which mentions host.user — proof
	// that routing did not substring-match on that mention.
	if !strings.Contains(c.label, `put the user in host.user`) {
		t.Errorf("re-prompt label %q: lost the offending error text", c.label)
	}
	body, _ := os.ReadFile(written)
	if !strings.Contains(string(body), "address: host.example.com") {
		t.Errorf("written config %q: want the corrected address", body)
	}
	if strings.Contains(string(body), "ops@") {
		t.Errorf("written config %q still carries the invalid address", body)
	}
}

// TestRepromptOffendingFieldRoutesOnFieldNotText is the misroute trap
// inverted: the FieldError's Field says host.user while its TEXT mentions
// host.address. Exact-Field routing must re-ask the USER prompt.
func TestRepromptOffendingFieldRoutesOnFieldNotText(t *testing.T) {
	fe := &config.FieldError{
		Field: "host.user",
		Err:   errors.New(`host.user is required: the SSH user to connect as (e.g. "ctmgr"); the user belongs here, not in host.address`),
	}
	cfg := config.Config{Host: config.HostConfig{Address: "host.example.com"}}
	prompt, calls := scriptedPrompt(
		promptRule{
			match:  func(label string) bool { return strings.HasPrefix(label, "SSH user") },
			answer: "ctmgr",
		},
	)

	if err := repromptOffendingField(&cfg, fe, prompt); err != nil {
		t.Fatalf("repromptOffendingField: %v", err)
	}
	if len(*calls) != 1 {
		t.Fatalf("prompts %v: want exactly one call — the user re-prompt", *calls)
	}
	if !strings.HasPrefix((*calls)[0].label, "SSH user") {
		t.Errorf("re-prompt label %q: misrouted off the host.user field", (*calls)[0].label)
	}
	if cfg.Host.User != "ctmgr" {
		t.Errorf("cfg.Host.User = %q, want the re-prompt answer", cfg.Host.User)
	}
	if cfg.Host.Address != "host.example.com" {
		t.Errorf("cfg.Host.Address = %q, want it untouched by the text's host.address mention", cfg.Host.Address)
	}
}

// TestRepromptOffendingFieldSubstringFallback proves the fallback still
// routes for a PLAIN (non-FieldError) error whose text names a prompted
// field — the path left untyped by the L7 design (backup schema fields &c.).
func TestRepromptOffendingFieldSubstringFallback(t *testing.T) {
	plain := errors.New(`host.address is required: the container host to connect to`)
	cfg := config.Config{}
	prompt, calls := scriptedPrompt(
		promptRule{
			match:  func(label string) bool { return strings.HasPrefix(label, "Container host address") },
			answer: "host.example.com",
		},
	)

	if err := repromptOffendingField(&cfg, plain, prompt); err != nil {
		t.Fatalf("repromptOffendingField: %v", err)
	}
	if len(*calls) != 1 {
		t.Fatalf("prompts %v: want exactly one call — the substring-matched address prompt", *calls)
	}
	if !strings.HasPrefix((*calls)[0].label, "Container host address") {
		t.Errorf("re-prompt label %q: substring fallback matched the wrong field", (*calls)[0].label)
	}
	if cfg.Host.Address != "host.example.com" {
		t.Errorf("cfg.Host.Address = %q, want the re-prompt answer", cfg.Host.Address)
	}
}

// TestRepromptOffendingFieldRefusesUnmatchedField proves a typed error whose
// Field matches no prompted field (the hosts map key error) takes the
// generic refusal path WITHOUT prompting — substring guessing would re-ask
// the wrong field.
func TestRepromptOffendingFieldRefusesUnmatchedField(t *testing.T) {
	fe := &config.FieldError{
		Field: "hosts",
		Err:   errors.New(`hosts: invalid host name "bad.name"; host names may contain only letters, digits, underscore, dash (they must be file-name-safe and are used in stacks.<host> keys)`),
	}
	cfg := config.Config{}
	prompt, calls := scriptedPrompt() // no rules: any prompt would answer the default

	err := repromptOffendingField(&cfg, fe, prompt)
	if err == nil {
		t.Fatal("repromptOffendingField succeeded, want the generic refusal")
	}
	if !strings.Contains(err.Error(), "invalid config") {
		t.Errorf("error %q does not carry the generic refusal", err)
	}
	if !strings.Contains(err.Error(), "invalid host name") {
		t.Errorf("error %q lost the offending error text", err)
	}
	if len(*calls) != 0 {
		t.Errorf("prompts %v: the refusal path must not prompt", *calls)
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
