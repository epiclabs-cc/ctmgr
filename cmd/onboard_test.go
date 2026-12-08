package cmd

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/epiclabs-cc/ctmgr/internal/ssh"
)

// initFlags is a complete non-interactive flag set for runInit. stacks_dir is
// non-default ("services"): init leaves the default "containers" implicit in
// the new hosts-form format (ADR-0012), so a default value would not appear
// in the written file for the assertions below to find.
func initFlags(dir string) (string, string, string, string, string) {
	return "host.example.com", "ctmgr",
		filepath.Join(dir, "key"), filepath.Join(dir, "kh"), "services"
}

func TestRunInitNonInteractiveWritesConfig(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "sub", "config.yaml") // parent dir must be created
	var out, errOut bytes.Buffer

	addr, user, key, kh, stacks := initFlags(dir)
	err := runInit(cfgPath, "ct-a", addr, user, key, kh, stacks, bytes.NewReader(nil), &out, &errOut)
	if err != nil {
		t.Fatalf("runInit: %v", err)
	}
	data, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf("config not written at the --config path: %v", err)
	}
	body := string(data)
	for _, want := range []string{"hosts:", "address: host.example.com", "user: ctmgr", "stacks_dir: services"} {
		if !strings.Contains(body, want) {
			t.Errorf("config %q: missing %q", body, want)
		}
	}
	if strings.Contains(body, "\nhost:") || strings.HasPrefix(body, "host:") {
		t.Errorf("config %q carries the legacy host: key", body)
	}
	if !strings.Contains(body, "    ct-a:\n") {
		t.Errorf("config %q lacks the ct-a hosts entry", body)
	}
	if !strings.Contains(out.String(), "wrote "+cfgPath) {
		t.Errorf("output %q lacks the written-path line", out.String())
	}
	if !strings.Contains(out.String(), "ssh-keyscan host.example.com >> "+filepath.Join(dir, "kh")) {
		t.Errorf("output %q lacks the port-aware keyscan reminder", out.String())
	}
	if !strings.Contains(out.String(), "ctmgr host check") || !strings.Contains(out.String(), "docs/deployment.md") {
		t.Errorf("output %q lacks the host-check/docs pointers", out.String())
	}
	if errOut.Len() != 0 {
		t.Errorf("non-interactive init wrote to stderr: %q", errOut.String())
	}
}

func TestRunInitRefusesExistingFile(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(cfgPath, []byte("untouched"), 0o600); err != nil {
		t.Fatal(err)
	}
	addr, user, key, kh, stacks := initFlags(dir)
	err := runInit(cfgPath, "", addr, user, key, kh, stacks, bytes.NewReader(nil), &bytes.Buffer{}, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "never overwrites") {
		t.Fatalf("runInit on an existing file = %v, want the no-overwrite error", err)
	}
	data, _ := os.ReadFile(cfgPath)
	if string(data) != "untouched" {
		t.Errorf("existing config was modified: %q", data)
	}
}

func TestRunInitInteractivePromptsOnStderr(t *testing.T) {
	// Only --address is given, so the rest is prompted: the labels go to
	// stderr, the answers come from stdin, and an empty answer selects the
	// shown default. The leading empty line answers the host-name prompt
	// (ADR-0012), selecting the "default" entry name.
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	var out, errOut bytes.Buffer

	in := strings.NewReader("\n\n\n\n\n") // host name, user, key, known_hosts, stacks_dir → defaults
	err := runInit(cfgPath, "", "host.example.com", "", "", "", "", in, &out, &errOut)
	if err != nil {
		t.Fatalf("runInit: %v", err)
	}
	data, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	body := string(data)
	if !strings.Contains(body, "hosts:") {
		t.Errorf("written config %q lacks the hosts: key", body)
	}
	if !strings.Contains(body, "address: host.example.com") {
		t.Errorf("written config %q lacks the given address", body)
	}
	// The empty stacks_dir answer selected the default "containers", which
	// stays implicit in the new format (never written).
	if strings.Contains(body, "stacks_dir") {
		t.Errorf("written config %q writes the default stacks_dir (must stay implicit)", body)
	}
	for _, label := range []string{"host name", "SSH user to connect as", "Path to the private SSH key", "Remote stacks directory"} {
		if !strings.Contains(errOut.String(), label) {
			t.Errorf("prompts %q: missing the %q label", errOut.String(), label)
		}
	}
	if !strings.Contains(errOut.String(), "[containers]:") {
		t.Errorf("prompts %q: missing the shown default", errOut.String())
	}
}

func TestOnboardCommandsRegistered(t *testing.T) {
	found := map[string]bool{}
	for _, c := range rootCmd.Commands() {
		found[c.Name()] = true
	}
	for _, name := range []string{"init", "ssh-keygen"} {
		if !found[name] {
			t.Errorf("%q is not registered on the root command", name)
		}
	}
}

func TestOnboardCommandsHelp(t *testing.T) {
	for _, args := range [][]string{{"init", "--help"}, {"ssh-keygen", "--help"}} {
		var out bytes.Buffer
		rootCmd.SetOut(&out)
		rootCmd.SetErr(&out)
		rootCmd.SetArgs(args)
		err := rootCmd.Execute()
		rootCmd.SetArgs(nil)
		if err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		if !strings.Contains(out.String(), "Usage:") || !strings.Contains(out.String(), args[0]) {
			t.Errorf("--help output for %v is not sane: %q", args, out.String())
		}
	}
}

func TestRunSSHKeygenRefusesExistingKey(t *testing.T) {
	dir := t.TempDir()
	key := filepath.Join(dir, "key")
	if err := os.WriteFile(key, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(dir, "config.yaml")
	body := "host:\n  address: host.example.com\n  user: ctmgr\n  key: " + key + "\n  known_hosts: " + filepath.Join(dir, "kh") + "\n"
	if err := os.WriteFile(cfgPath, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	err := runSSHKeygen(cfgPath, "", &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "refusing to overwrite") {
		t.Fatalf("runSSHKeygen with an existing key = %v, want the no-overwrite error", err)
	}
}

func TestRunSSHKeygenEndToEnd(t *testing.T) {
	// Both end-to-end tests shell out to the real ssh-keygen.
	if _, err := exec.LookPath("ssh-keygen"); err != nil {
		t.Skip("ssh-keygen not installed")
	}
	dir := t.TempDir()

	t.Run("missing config falls back to --key only", func(t *testing.T) {
		key := filepath.Join(dir, "fallback_key")
		var out bytes.Buffer
		err := runSSHKeygen(filepath.Join(dir, "nope.yaml"), key, &out)
		if err != nil {
			t.Fatalf("runSSHKeygen: %v", err)
		}
		if _, err := os.Stat(key); err != nil {
			t.Fatalf("key not generated: %v", err)
		}
		if !strings.Contains(out.String(), "ssh-copy-id -i "+ssh.QuotePOSIX(key+".pub")+" <user>@<host>") {
			t.Errorf("output %q lacks the placeholder ssh-copy-id command", out.String())
		}
	})

	t.Run("config defaults with --key override", func(t *testing.T) {
		// The config's own key path does not exist yet (fine), and --key
		// overrides it; user/address flow into the ssh-copy-id line.
		cfgPath := filepath.Join(dir, "config.yaml")
		body := "host:\n  address: host.example.com:2222\n  user: ctmgr\n  key: " + filepath.Join(dir, "cfg_key") + "\n  known_hosts: " + filepath.Join(dir, "kh") + "\n"
		if err := os.WriteFile(cfgPath, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		key := filepath.Join(dir, "override_key")
		var out bytes.Buffer
		err := runSSHKeygen(cfgPath, key, &out)
		if err != nil {
			t.Fatalf("runSSHKeygen: %v", err)
		}
		if _, err := os.Stat(key); err != nil {
			t.Fatalf("key not generated: %v", err)
		}
		if !strings.Contains(out.String(), "ssh-copy-id -i "+ssh.QuotePOSIX(key+".pub")+" -p 2222 ctmgr@host.example.com") {
			t.Errorf("output %q lacks the config-sourced, port-aware ssh-copy-id command", out.String())
		}
	})
}

func TestRunSSHKeygenBrokenConfigSurfaces(t *testing.T) {
	// A config file that exists but is broken must surface as an error, not
	// silently fall back to defaults.
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(cfgPath, []byte("host:\n  address: h\n  user: u\n  key: /k\n  bogus: x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := runSSHKeygen(cfgPath, filepath.Join(dir, "k"), &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "bogus") {
		t.Fatalf("runSSHKeygen with a broken config = %v, want the strict-decode error", err)
	}
}
