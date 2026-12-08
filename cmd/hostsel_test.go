package cmd

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	xcrypto "golang.org/x/crypto/ssh"

	"github.com/epiclabs-cc/ctmgr/internal/config"
	"github.com/epiclabs-cc/ctmgr/internal/ssh"
)

// The hosts-config fixtures use dial-to-nowhere addresses (127.0.0.1 on
// distinct ports) so the connect preamble fails fast with connection
// refused: the port in the error proves WHICH host's address flowed into
// ssh.Connect, without any SSH server.

// writeHostsConfig writes a two-host (ct01/ct02) config: ct01 overrides
// stacks_dir per host, ct02 falls back to the global one; each host has its
// own nested stacks. Returns the config path.
func writeHostsConfig(t *testing.T) string {
	t.Helper()
	return writeHostsConfigBody(t, `
stacks_dir: services
hosts:
  ct01:
    address: 127.0.0.1:1
    user: ctmgr
    key: @KEY@
    known_hosts: @KH@
    stacks_dir: srv/ct01stacks
  ct02:
    address: 127.0.0.1:2
    user: admin
    key: @KEY@
    known_hosts: @KH@
stacks:
  ct01:
    web:
      backup:
        keep_remote: 3
  ct02:
    api:
      backup:
        mode: stop-start
`)
}

// writeSingleHostConfig writes a hosts: config with exactly one host.
func writeSingleHostConfig(t *testing.T) string {
	t.Helper()
	return writeHostsConfigBody(t, `
hosts:
  only:
    address: 127.0.0.1:3
    user: ctmgr
    key: @KEY@
    known_hosts: @KH@
`)
}

// writeLegacyConfig writes the legacy singular host: form.
func writeLegacyConfig(t *testing.T) string {
	t.Helper()
	return writeHostsConfigBody(t, `
host:
  address: 127.0.0.1:4
  user: ctmgr
  key: @KEY@
  known_hosts: @KH@
`)
}

// writeHostsConfigBody materializes @KEY@/@KH@ throwaway files and writes
// body as a config file, returning its path. The key is a real unencrypted
// ed25519 key: ssh.Connect parses it BEFORE dialing, and these tests assert
// on the dial error's port to prove which host flowed into Connect.
func writeHostsConfigBody(t *testing.T, body string) string {
	t.Helper()
	dir := t.TempDir()
	key := filepath.Join(dir, "id_ed25519")
	kh := filepath.Join(dir, "kh")
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	block, err := xcrypto.MarshalPrivateKey(priv, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(key, pem.EncodeToMemory(block), 0o600); err != nil {
		t.Fatal(err)
	}
	// Empty known_hosts, like internal/ssh's emptyKnownHosts: the dial fails
	// before the hostkey callback runs, but the callback is CONSTRUCTED from
	// the file first, and knownhosts.New rejects malformed lines ("x\n")
	// with "no valid entries" before any dialing happens.
	if err := os.WriteFile(kh, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	body = strings.ReplaceAll(body, "@KEY@", key)
	body = strings.ReplaceAll(body, "@KH@", kh)
	cfgPath := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(cfgPath, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return cfgPath
}

// loadConfigFile is the config.Load step of every command, for tests that
// exercise the selection seam directly.
func loadConfigFile(t *testing.T, path string) config.Config {
	t.Helper()
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatalf("config.Load(%s): %v", path, err)
	}
	return cfg
}

func TestSelectHostViewNamedHost(t *testing.T) {
	cfg := loadConfigFile(t, writeHostsConfig(t))

	view, err := selectHostView(cfg, "ct01")
	if err != nil {
		t.Fatalf("selectHostView(ct01): %v", err)
	}
	if view.Host.Address != "127.0.0.1:1" || view.Host.User != "ctmgr" {
		t.Errorf("view.Host = %+v, want ct01's connection block", view.Host)
	}
	if view.Host.StacksDir != "srv/ct01stacks" || view.StacksDir != "srv/ct01stacks" {
		t.Errorf("view stacks dirs = (%q, %q), want ct01's override on both", view.Host.StacksDir, view.StacksDir)
	}
	if _, ok := view.Stacks["web"]; !ok {
		t.Errorf("view.Stacks = %+v, want ct01's web stacks flattened in", view.Stacks)
	}
	if _, ok := view.Stacks["api"]; ok {
		t.Errorf("view.Stacks = %+v: ct02's api override leaked into ct01's view", view.Stacks)
	}
	if len(view.Hosts) != 0 || len(view.StacksByHost) != 0 {
		t.Errorf("view = Hosts:%v StacksByHost:%v, want both cleared", view.Hosts, view.StacksByHost)
	}
	if view.Backup.Mode != config.DefaultBackupMode {
		t.Errorf("view.Backup.Mode = %q, want the global default %q", view.Backup.Mode, config.DefaultBackupMode)
	}
	if got := view.EffectiveBackup("web"); got.KeepRemote != 3 {
		t.Errorf("view.EffectiveBackup(web).KeepRemote = %d, want ct01's override 3", got.KeepRemote)
	}

	// The other host: global stacks_dir fallback, its own stacks.
	view, err = selectHostView(cfg, "ct02")
	if err != nil {
		t.Fatalf("selectHostView(ct02): %v", err)
	}
	if view.Host.Address != "127.0.0.1:2" {
		t.Errorf("view.Host.Address = %q, want ct02's", view.Host.Address)
	}
	if view.StacksDir != "services" {
		t.Errorf("view.StacksDir = %q, want the global fallback", view.StacksDir)
	}
	if _, ok := view.Stacks["api"]; !ok {
		t.Errorf("view.Stacks = %+v, want ct02's api override", view.Stacks)
	}
}

func TestSelectHostViewAmbiguous(t *testing.T) {
	cfg := loadConfigFile(t, writeHostsConfig(t))
	_, err := selectHostView(cfg, "")
	if err == nil {
		t.Fatal("selectHostView(\"\") succeeded on a two-host config, want an error")
	}
	if !errors.Is(err, config.ErrAmbiguousHost) {
		t.Errorf("err = %v (%T), want an error wrapping config.ErrAmbiguousHost", err, err)
	}
	// Actionable: names the flag and the hosts in `--host a|b` form.
	for _, want := range []string{"--host", "ct01|ct02"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %q", err, want)
		}
	}
}

func TestSelectHostViewUnknownHost(t *testing.T) {
	cfg := loadConfigFile(t, writeHostsConfig(t))
	_, err := selectHostView(cfg, "ghost")
	if err == nil {
		t.Fatal("selectHostView(ghost) succeeded, want an error")
	}
	if errors.Is(err, config.ErrAmbiguousHost) {
		t.Errorf("err = %v, must NOT be the ambiguous-host error", err)
	}
	if !strings.Contains(err.Error(), "ghost") || !strings.Contains(err.Error(), "ct01") {
		t.Errorf("error %q does not name the unknown host and the defined ones", err)
	}
}

func TestSelectHostViewSingleHostImplicit(t *testing.T) {
	// A hosts: config with one host needs no --host flag.
	cfg := loadConfigFile(t, writeSingleHostConfig(t))
	view, err := selectHostView(cfg, "")
	if err != nil {
		t.Fatalf("selectHostView(\"\"): %v", err)
	}
	if view.Host.Address != "127.0.0.1:3" {
		t.Errorf("view.Host.Address = %q, want the only host's", view.Host.Address)
	}
}

func TestSelectHostViewLegacyImplicit(t *testing.T) {
	// A legacy config works with NO flag, both spellings of the host name.
	cfg := loadConfigFile(t, writeLegacyConfig(t))
	implicit, err := selectHostView(cfg, "")
	if err != nil {
		t.Fatalf("selectHostView(\"\"): %v", err)
	}
	if implicit.Host.Address != "127.0.0.1:4" || implicit.Host.User != "ctmgr" {
		t.Errorf("view.Host = %+v, want the legacy block", implicit.Host)
	}
	if implicit.StacksDir == "" {
		t.Error("view.StacksDir is empty, want the default")
	}
	named, err := selectHostView(cfg, "default")
	if err != nil || named.Host != implicit.Host {
		t.Errorf("selectHostView(default) = (%+v, %v), want the implicit legacy view", named.Host, err)
	}
}

func TestRunStatusAmbiguousBeforeConnect(t *testing.T) {
	// The ambiguous-host error is actionable and fires BEFORE any SSH: no
	// connection is attempted, so this runs without a reachable host.
	err := runStatus(context.Background(), writeHostsConfig(t), "", "")
	if err == nil {
		t.Fatal("runStatus on a two-host config without --host succeeded, want an error")
	}
	if !errors.Is(err, config.ErrAmbiguousHost) {
		t.Errorf("err = %v, want an error wrapping config.ErrAmbiguousHost", err)
	}
	for _, want := range []string{"--host", "ct01|ct02"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %q", err, want)
		}
	}
}

func TestRunBackupAmbiguousBeforeConnect(t *testing.T) {
	var out strings.Builder
	err := runBackup(context.Background(), writeHostsConfig(t), []string{"web"}, false, "", "", &out)
	if err == nil {
		t.Fatal("runBackup on a two-host config without --host succeeded, want an error")
	}
	if !errors.Is(err, config.ErrAmbiguousHost) || !strings.Contains(err.Error(), "ct01|ct02") {
		t.Errorf("err = %v, want the actionable ambiguous-host error", err)
	}
}

func TestConnectForFlowsSelectedHost(t *testing.T) {
	// Which host reached ssh.Connect is visible in the dial error's port —
	// the fixtures dial distinct localhost ports that refuse instantly.
	cfgPath := writeHostsConfig(t)

	_, _, _, err := connectFor(context.Background(), cfgPath, "ct02")
	if err == nil {
		t.Fatal("connectFor(ct02) succeeded against 127.0.0.1:2, want a dial error")
	}
	if !strings.Contains(err.Error(), "127.0.0.1:2") || strings.Contains(err.Error(), "127.0.0.1:1") {
		t.Errorf("err = %v, want a dial error naming ct02's address only", err)
	}

	_, _, _, err = connectFor(context.Background(), cfgPath, "ct01")
	if err == nil || !strings.Contains(err.Error(), "127.0.0.1:1") || strings.Contains(err.Error(), "127.0.0.1:2") {
		t.Errorf("err = %v, want a dial error naming ct01's address only", err)
	}
}

func TestConnectForImplicitSingleHost(t *testing.T) {
	// One host, no flag: implicit selection flows that host into Connect.
	_, _, _, err := connectFor(context.Background(), writeSingleHostConfig(t), "")
	if err == nil || !strings.Contains(err.Error(), "127.0.0.1:3") {
		t.Errorf("err = %v, want a dial error naming the only host's address", err)
	}
}

func TestConnectForLegacyConfigUnchanged(t *testing.T) {
	// Legacy configs behave exactly as before: no flag, the legacy block's
	// host is dialed; the explicit "default" spelling agrees.
	_, _, _, err := connectFor(context.Background(), writeLegacyConfig(t), "")
	if err == nil || !strings.Contains(err.Error(), "127.0.0.1:4") {
		t.Errorf("err = %v, want a dial error naming the legacy host's address", err)
	}
	_, _, _, err = connectFor(context.Background(), writeLegacyConfig(t), "default")
	if err == nil || !strings.Contains(err.Error(), "127.0.0.1:4") {
		t.Errorf("err = %v, want the same legacy host for --host default", err)
	}
}

func TestRunStatusTableOnSelectedHostsView(t *testing.T) {
	// The selected host's view flows into the status table: the fake runner
	// sees ct01's overridden stacks_dir probed, not the global one.
	cfg := loadConfigFile(t, writeHostsConfig(t))
	view, err := selectHostView(cfg, "ct01")
	if err != nil {
		t.Fatalf("selectHostView(ct01): %v", err)
	}

	f := &fakeRunner{results: map[string]ssh.Result{}}
	f.results["ls -1 'srv/ct01stacks'"] = ssh.Result{Stdout: "web\n", ExitCode: 0}
	f.results["if [ -f "+ssh.QuotePOSIX("srv/ct01stacks/web/compose.yml")+
		" ]; then echo compose.yml; elif [ -f "+ssh.QuotePOSIX("srv/ct01stacks/web/docker-compose.yml")+
		" ]; then echo docker-compose.yml; fi"] = ssh.Result{Stdout: "compose.yml\n", ExitCode: 0}
	f.results["cat "+ssh.QuotePOSIX("srv/ct01stacks/web/.env")] = ssh.Result{Stdout: "IMG_TAG=1.0\n", ExitCode: 0}
	f.results["cd "+ssh.QuotePOSIX("srv/ct01stacks/web")+
		" && docker compose -f 'compose.yml' ps -a --format json"] =
		ssh.Result{Stdout: `[{"Service":"app","Image":"app:1.0","State":"running"}]`, ExitCode: 0}
	f.results["grep -oE "+ssh.QuotePOSIX(`\$\{[A-Za-z_][A-Za-z0-9_]*\`)+" "+
		ssh.QuotePOSIX("srv/ct01stacks/web/compose.yml")] =
		ssh.Result{Stdout: "${IMG_TAG}\n", ExitCode: 0}

	var out strings.Builder
	if err := runStatusTable(context.Background(), view, f, "", &out); err != nil {
		t.Fatalf("runStatusTable(view(ct01)) = %v, want nil", err)
	}
	if got := out.String(); !strings.Contains(got, "web") || !strings.Contains(got, "OK") {
		t.Errorf("output %q: want ct01's web row OK", got)
	}
	ran := strings.Join(f.ran, "\n")
	if !strings.Contains(ran, "srv/ct01stacks") {
		t.Errorf("probed commands:\n%s\n— want ct01's stacks_dir", ran)
	}
	if strings.Contains(ran, "'services'") {
		t.Errorf("probed commands:\n%s\n— the global stacks_dir must not be probed for ct01", ran)
	}
}

func TestHostFlagRegistered(t *testing.T) {
	// The persistent --host flag exists on the root, so every subcommand
	// accepts it, with the multi-host guidance in its help.
	fl := rootCmd.PersistentFlags().Lookup("host")
	if fl == nil {
		t.Fatal("no persistent --host flag on the root command")
	}
	if fl.DefValue != "" {
		t.Errorf("--host default = %q, want empty (implicit selection)", fl.DefValue)
	}
	if !strings.Contains(fl.Usage, "multiple hosts") {
		t.Errorf("--host usage = %q, want the multi-host guidance", fl.Usage)
	}
}
