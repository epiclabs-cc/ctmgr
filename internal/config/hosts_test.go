package config

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// multiHostYAML is a two-host config: ct01 overrides stacks_dir per host,
// ct02 falls back to the global stacks_dir. fixPaths fills @KEY@/@KH@.
const multiHostYAML = `
stacks_dir: services
hosts:
  ct01:
    address: ct01.example.com
    user: ctmgr
    key: @KEY@
    known_hosts: @KH@
    stacks_dir: srv/ct01stacks
  ct02:
    address: ct02.example.com:2222
    user: admin
    key: @KEY@
    known_hosts: @KH@
backup:
  timezone: UTC
stacks:
  ct01:
    web:
      backup:
        keep_remote: 3
  ct02:
    api:
      backup:
        mode: stop-start
`

// loadMultiHost loads multiHostYAML (both hosts share one key/known_hosts
// pair — Load checks existence, not uniqueness).
func loadMultiHost(t *testing.T) Config {
	t.Helper()
	body, _, _ := fixPaths(t, multiHostYAML)
	cfg, err := Load(writeConfig(t, body))
	if err != nil {
		t.Fatalf("Load(multi-host): %v", err)
	}
	return cfg
}

func TestLoadMultiHostSelectsEachHost(t *testing.T) {
	cfg := loadMultiHost(t)

	if len(cfg.Hosts) != 2 {
		t.Fatalf("len(Hosts) = %d, want 2", len(cfg.Hosts))
	}
	ct01, ok := cfg.Hosts["ct01"]
	if !ok {
		t.Fatal("Hosts[ct01] missing")
	}
	if ct01.Address != "ct01.example.com" || ct01.User != "ctmgr" {
		t.Errorf("Hosts[ct01] = %+v", ct01)
	}
	// Per-host stacks_dir override wins…
	if ct01.StacksDir != "srv/ct01stacks" {
		t.Errorf("Hosts[ct01].StacksDir = %q, want the override", ct01.StacksDir)
	}
	// …and a host without one falls back to the global stacks_dir.
	ct02 := cfg.Hosts["ct02"]
	if ct02.StacksDir != "services" {
		t.Errorf("Hosts[ct02].StacksDir = %q, want the global fallback %q", ct02.StacksDir, "services")
	}

	name, hc, stacksDir, err := cfg.SelectHost("ct01")
	if err != nil {
		t.Fatalf("SelectHost(ct01): %v", err)
	}
	if name != "ct01" || hc.Address != "ct01.example.com" || stacksDir != "srv/ct01stacks" {
		t.Errorf("SelectHost(ct01) = (%q, %+v, %q)", name, hc, stacksDir)
	}
	name, hc, stacksDir, err = cfg.SelectHost("ct02")
	if err != nil {
		t.Fatalf("SelectHost(ct02): %v", err)
	}
	if name != "ct02" || hc.Address != "ct02.example.com:2222" || stacksDir != "services" {
		t.Errorf("SelectHost(ct02) = (%q, %+v, %q) — want the global stacks_dir fallback", name, hc, stacksDir)
	}
}

func TestSelectHostAmbiguousWithoutName(t *testing.T) {
	cfg := loadMultiHost(t)
	_, _, _, err := cfg.SelectHost("")
	if err == nil {
		t.Fatal("SelectHost(\"\") succeeded on a two-host config, want the actionable error")
	}
	if !errors.Is(err, ErrAmbiguousHost) {
		t.Errorf("SelectHost(\"\") = %v, want an error wrapping ErrAmbiguousHost", err)
	}
	for _, want := range []string{"ct01", "ct02", "--host"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %q", err, want)
		}
	}
}

func TestSelectHostUnknownName(t *testing.T) {
	cfg := loadMultiHost(t)
	_, _, _, err := cfg.SelectHost("ghost")
	if err == nil {
		t.Fatal("SelectHost(ghost) succeeded, want an error")
	}
	if errors.Is(err, ErrAmbiguousHost) {
		t.Errorf("SelectHost(ghost) = %v, must NOT be the ambiguous-host error", err)
	}
	if !strings.Contains(err.Error(), "ghost") || !strings.Contains(err.Error(), "ct01") {
		t.Errorf("error %q does not name the unknown host and the defined ones", err)
	}
}

func TestSelectHostLegacyDefault(t *testing.T) {
	body, key, kh := fixPaths(t, validYAML)
	cfg, err := Load(writeConfig(t, body))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	// Implicit selection on a legacy config: the one host, named "default".
	name, hc, stacksDir, err := cfg.SelectHost("")
	if err != nil {
		t.Fatalf("SelectHost(\"\"): %v", err)
	}
	if name != "default" {
		t.Errorf("hostName = %q, want %q", name, "default")
	}
	if hc.Address != "host.example.com" || hc.Key != key || hc.KnownHosts != kh {
		t.Errorf("host config = %+v, want the legacy block's values", hc)
	}
	if stacksDir != "services" {
		t.Errorf("stacksDir = %q, want the global %q", stacksDir, "services")
	}
	// The explicit name works too…
	if name, _, _, err = cfg.SelectHost("default"); err != nil || name != "default" {
		t.Errorf("SelectHost(default) = (%q, %v)", name, err)
	}
	// …and an unknown name lists the one host the config defines.
	_, _, _, err = cfg.SelectHost("other")
	if err == nil || !strings.Contains(err.Error(), "default") {
		t.Errorf("SelectHost(other) = %v, want an error naming the defined host", err)
	}
}

func TestLoadLegacyNormalizedModelAndMirrors(t *testing.T) {
	// The transitional contract pass 2 relies on: a legacy config keeps its
	// flat mirrors (Host/Stacks) AND gains the normalized model
	// (Hosts["default"], StacksByHost["default"]).
	body, _, _ := fixPaths(t, validYAML+"stacks:\n  web:\n    backup:\n      keep_remote: 3\n")
	cfg, err := Load(writeConfig(t, body))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	// Mirrors populated.
	if cfg.Host.Address != "host.example.com" || cfg.Host.User != "ctmgr" {
		t.Errorf("legacy mirror Host = %+v, want it populated", cfg.Host)
	}
	if len(cfg.Stacks) != 1 || cfg.Stacks["web"].Backup == nil || cfg.Stacks["web"].Backup.KeepRemote != 3 {
		t.Errorf("legacy mirror Stacks = %+v, want the flat web override", cfg.Stacks)
	}
	// Normalized model populated: one implicit host named "default".
	legacy, ok := cfg.Hosts["default"]
	if !ok {
		t.Fatalf("Hosts[default] missing; Hosts = %+v", cfg.Hosts)
	}
	if legacy.Address != "host.example.com" || legacy.User != "ctmgr" || legacy.StacksDir != "services" {
		t.Errorf("Hosts[default] = %+v, want the legacy block with the resolved stacks dir", legacy)
	}
	defStacks, ok := cfg.StacksByHost["default"]
	if !ok || len(defStacks) != 1 || defStacks["web"].Backup == nil || defStacks["web"].Backup.KeepRemote != 3 {
		t.Errorf("StacksByHost[default] = %+v, want the flat stacks mirrored under it", cfg.StacksByHost)
	}
	// Both views agree on the backup policy.
	if got := cfg.EffectiveBackupFor("default", "web"); got.KeepRemote != 3 {
		t.Errorf("EffectiveBackupFor(default, web).KeepRemote = %d, want 3", got.KeepRemote)
	}
	if got := cfg.EffectiveBackupFor("default", "web"); !reflect.DeepEqual(got, cfg.EffectiveBackup("web")) {
		t.Errorf("EffectiveBackupFor(default, web) = %+v, want the legacy EffectiveBackup's %+v", got, cfg.EffectiveBackup("web"))
	}
}

func TestLoadMultiHostLeavesLegacyMirrorsEmpty(t *testing.T) {
	// Multi-host configs are new: the legacy mirrors must stay empty so a
	// not-yet-migrated consumer can never silently read the wrong host.
	cfg := loadMultiHost(t)
	if cfg.Host != (HostConfig{}) {
		t.Errorf("legacy mirror Host = %+v, want it empty on a hosts: config", cfg.Host)
	}
	if len(cfg.Stacks) != 0 {
		t.Errorf("legacy mirror Stacks = %+v, want it empty on a hosts: config", cfg.Stacks)
	}
}

func TestEffectiveBackupForMergeMatrix(t *testing.T) {
	base := BackupConfig{
		Dir:        "~/bk",
		RemoteDir:  "~/rbk",
		Mode:       ModeLive,
		Timezone:   "UTC",
		KeepRemote: 7,
	}
	mk := func(o func(host, stack string) *BackupConfig) Config {
		return Config{
			Backup: base,
			Hosts: map[string]HostConfig{
				"ct01": {Address: "ct01", User: "u", Key: "k", KnownHosts: "kh", StacksDir: "s"},
				"ct02": {Address: "ct02", User: "u", Key: "k", KnownHosts: "kh"},
				"ct03": {Address: "ct03", User: "u", Key: "k", KnownHosts: "kh"},
			},
			StacksByHost: map[string]map[string]StackConfig{
				"ct01": {
					"web": {Backup: o("ct01", "web")},
					"api": {}, // present, no override
				},
				"ct02": {"web": {Backup: o("ct02", "web")}}, // same stack name, other host
				"ct03": nil,                                 // host without any stacks entry
			},
		}
	}

	t.Run("no override inherits everything", func(t *testing.T) {
		got := mk(func(string, string) *BackupConfig { return nil }).EffectiveBackupFor("ct01", "web")
		if !reflect.DeepEqual(got, base) {
			t.Errorf("EffectiveBackupFor = %+v, want the base %+v", got, base)
		}
	})
	t.Run("mode only", func(t *testing.T) {
		got := mk(func(string, string) *BackupConfig { return &BackupConfig{Mode: ModeStopStart} }).EffectiveBackupFor("ct01", "web")
		want := base
		want.Mode = ModeStopStart
		if !reflect.DeepEqual(got, want) {
			t.Errorf("EffectiveBackupFor = %+v, want %+v", got, want)
		}
	})
	t.Run("keep only", func(t *testing.T) {
		got := mk(func(string, string) *BackupConfig { return &BackupConfig{KeepRemote: 3} }).EffectiveBackupFor("ct01", "web")
		want := base
		want.KeepRemote = 3
		if !reflect.DeepEqual(got, want) {
			t.Errorf("EffectiveBackupFor = %+v, want %+v", got, want)
		}
	})
	t.Run("same stack name on different hosts keeps overrides apart", func(t *testing.T) {
		got := mk(func(host, stack string) *BackupConfig {
			if host == "ct02" {
				return &BackupConfig{KeepRemote: 1}
			}
			return nil
		}).EffectiveBackupFor("ct02", "web")
		if got.KeepRemote != 1 {
			t.Errorf("EffectiveBackupFor(ct02, web).KeepRemote = %d, want the ct02 override 1", got.KeepRemote)
		}
	})
	t.Run("zero keep inherits", func(t *testing.T) {
		got := mk(func(string, string) *BackupConfig { return &BackupConfig{KeepRemote: 0} }).EffectiveBackupFor("ct01", "web")
		if got.KeepRemote != base.KeepRemote {
			t.Errorf("KeepRemote = %d, want the inherited %d", got.KeepRemote, base.KeepRemote)
		}
	})
	t.Run("unknown stack inherits", func(t *testing.T) {
		got := mk(func(string, string) *BackupConfig { return &BackupConfig{KeepRemote: 3} }).EffectiveBackupFor("ct01", "other")
		if !reflect.DeepEqual(got, base) {
			t.Errorf("EffectiveBackupFor = %+v, want the base %+v", got, base)
		}
	})
	t.Run("unknown host inherits", func(t *testing.T) {
		got := mk(func(string, string) *BackupConfig { return &BackupConfig{KeepRemote: 3} }).EffectiveBackupFor("ghost", "web")
		if !reflect.DeepEqual(got, base) {
			t.Errorf("EffectiveBackupFor = %+v, want the base %+v", got, base)
		}
	})
	t.Run("host without stacks entries inherits", func(t *testing.T) {
		got := mk(func(string, string) *BackupConfig { return &BackupConfig{KeepRemote: 3} }).EffectiveBackupFor("ct03", "web")
		if !reflect.DeepEqual(got, base) {
			t.Errorf("EffectiveBackupFor = %+v, want the base %+v", got, base)
		}
	})
	t.Run("result is a copy", func(t *testing.T) {
		cfg := mk(func(string, string) *BackupConfig { return &BackupConfig{KeepRemote: 3} })
		got := cfg.EffectiveBackupFor("ct01", "web")
		got.KeepRemote = 99
		if cfg.StacksByHost["ct01"]["web"].Backup.KeepRemote != 3 {
			t.Error("mutating the result changed the config")
		}
	})
	t.Run("merge over loaded defaults", func(t *testing.T) {
		// On a loaded hosts: config, the override merges over the APPLIED
		// defaults (not zero values).
		cfg := loadMultiHost(t)
		got := cfg.EffectiveBackupFor("ct01", "web")
		if got.KeepRemote != 3 {
			t.Errorf("KeepRemote = %d, want the override 3", got.KeepRemote)
		}
		if got.Mode != DefaultBackupMode {
			t.Errorf("Mode = %q, want the default %q", got.Mode, DefaultBackupMode)
		}
		if got.RemoteDir != DefaultBackupRemoteDir {
			t.Errorf("RemoteDir = %q, want the default %q", got.RemoteDir, DefaultBackupRemoteDir)
		}
		if got.Timezone != "UTC" {
			t.Errorf("Timezone = %q, want the config's %q", got.Timezone, "UTC")
		}
	})
}

func TestLoadRejectsFlatStacksWithHosts(t *testing.T) {
	// The legacy flat stacks form is ambiguous once hosts: exists — rejected
	// with the actionable per-host keying hint.
	body, _, _ := fixPaths(t, `
hosts:
  ct01:
    address: ct01.example.com
    user: ctmgr
    key: @KEY@
    known_hosts: @KH@
  ct02:
    address: ct02.example.com
    user: ctmgr
    key: @KEY@
    known_hosts: @KH@
stacks:
  web:
    backup:
      keep_remote: 3
`)
	_, err := Load(writeConfig(t, body))
	if err == nil {
		t.Fatal("Load accepted flat stacks with hosts:, want the ambiguity error")
	}
	if !strings.Contains(err.Error(), "stacks are keyed per host") || !strings.Contains(err.Error(), "stacks.<host>.<stack>") {
		t.Errorf("error %q is not the flat-stacks-under-hosts rejection", err)
	}
}

func TestLoadRejectsEmptyFlatStackEntriesUnderHosts(t *testing.T) {
	// The truly ambiguous shape: stacks.<name>: {} fits BOTH forms. Under
	// hosts: it parses as a host with no stacks — and then trips the
	// unknown-host rule, which is the right call for a flat block.
	body, _, _ := fixPaths(t, `
hosts:
  ct01:
    address: ct01.example.com
    user: ctmgr
    key: @KEY@
    known_hosts: @KH@
  ct02:
    address: ct02.example.com
    user: ctmgr
    key: @KEY@
    known_hosts: @KH@
stacks:
  web: {}
`)
	_, err := Load(writeConfig(t, body))
	if err == nil || !strings.Contains(err.Error(), "stacks.web: unknown host") {
		t.Fatalf("Load = %v, want the unknown-host error for the flat-looking entry", err)
	}
}

func TestLoadRejectsHostAndHosts(t *testing.T) {
	body, _, _ := fixPaths(t, `
host:
  address: legacy.example.com
  user: ctmgr
  key: @KEY@
  known_hosts: @KH@
hosts:
  ct01:
    address: ct01.example.com
    user: ctmgr
    key: @KEY@
    known_hosts: @KH@
`)
	_, err := Load(writeConfig(t, body))
	if err == nil {
		t.Fatal("Load accepted host: and hosts: together, want the mutual-exclusion error")
	}
	// Loud: names both forms and says legacy configs keep working.
	for _, want := range []string{"host:", "hosts:", "mutually exclusive", "keeps working"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %q", err, want)
		}
	}
}

func TestLoadRejectsBadHostNames(t *testing.T) {
	for _, name := range []string{"ct.01", "ct 01", "ct/01", "höst", "ct..01", ""} {
		body, _, _ := fixPaths(t, `
stacks_dir: services
hosts:
  "`+name+`":
    address: ct01.example.com
    user: ctmgr
    key: @KEY@
    known_hosts: @KH@
`)
		_, err := Load(writeConfig(t, body))
		if err == nil {
			t.Errorf("Load accepted host name %q, want a rejection", name)
			continue
		}
		if !strings.Contains(err.Error(), "invalid host name") {
			t.Errorf("error for host name %q = %q, want the host-name rule", name, err)
		}
	}
	// "." and ".." are excluded by the charset alone (no dot is allowlisted)
	// — no special-casing involved.
	for _, name := range []string{".", ".."} {
		body, _, _ := fixPaths(t, `
hosts:
  "`+name+`":
    address: ct01.example.com
    user: ctmgr
    key: @KEY@
    known_hosts: @KH@
`)
		if _, err := Load(writeConfig(t, body)); err == nil || !strings.Contains(err.Error(), "invalid host name") {
			t.Errorf("Load(%q as host name) = %v, want the charset rejection", name, err)
		}
	}
}

func TestLoadValidHostNames(t *testing.T) {
	for _, name := range []string{"ct01", "CT-01_a", "a", "_hidden", "-dash"} {
		body, _, _ := fixPaths(t, `
hosts:
  `+name+`:
    address: ct01.example.com
    user: ctmgr
    key: @KEY@
    known_hosts: @KH@
`)
		if _, err := Load(writeConfig(t, body)); err != nil {
			t.Errorf("Load(host name %q) = %v, want nil (charset allows it)", name, err)
		}
	}
}

func TestLoadRejectsUnknownHostInNestedStacks(t *testing.T) {
	body, _, _ := fixPaths(t, multiHostYAML+"  ghost:\n    db:\n      backup:\n        keep_remote: 1\n")
	_, err := Load(writeConfig(t, body))
	if err == nil {
		t.Fatal("Load accepted stacks for an unknown host, want an error")
	}
	if !strings.Contains(err.Error(), "stacks.ghost: unknown host") {
		t.Errorf("error %q does not name stacks.ghost as unknown", err)
	}
}

func TestLoadHostsEntryFieldRules(t *testing.T) {
	tests := []struct {
		name   string
		entry  string
		fields []string // substrings the error must contain
	}{
		{
			name:   "missing address",
			entry:  "user: ctmgr\n    key: @KEY@\n    known_hosts: @KH@\n",
			fields: []string{"hosts.ct01.address", "is required"},
		},
		{
			name:   "missing user",
			entry:  "address: ct01.example.com\n    key: @KEY@\n    known_hosts: @KH@\n",
			fields: []string{"hosts.ct01.user"},
		},
		{
			name:   "missing key",
			entry:  "address: ct01.example.com\n    user: ctmgr\n    known_hosts: @KH@\n",
			fields: []string{"hosts.ct01.key"},
		},
		{
			name:   "missing known_hosts",
			entry:  "address: ct01.example.com\n    user: ctmgr\n    key: @KEY@\n",
			fields: []string{"hosts.ct01.known_hosts", "ssh-keyscan"},
		},
		{
			name:   "user@host in address",
			entry:  "address: ctmgr@ct01.example.com\n    user: ctmgr\n    key: @KEY@\n    known_hosts: @KH@\n",
			fields: []string{"hosts.ct01.address", "put the user in hosts.ct01.user"},
		},
		{
			name:   "bad port",
			entry:  "address: ct01.example.com:99999\n    user: ctmgr\n    key: @KEY@\n    known_hosts: @KH@\n",
			fields: []string{"hosts.ct01.address", "port"},
		},
		{
			name:   "hostile stacks_dir",
			entry:  "address: ct01.example.com\n    user: ctmgr\n    key: @KEY@\n    known_hosts: @KH@\n    stacks_dir: \"$(evil)\"\n",
			fields: []string{"hosts.ct01.stacks_dir", "letters, digits, dot, underscore, slash"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			body, _, _ := fixPaths(t, "stacks_dir: services\nhosts:\n  ct01:\n    "+tt.entry)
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

func TestLoadRequiresPerHostKeyFiles(t *testing.T) {
	// Like the legacy block, each host's key and known_hosts must exist at
	// Load time; the error carries the hosts.<name> path.
	dir := t.TempDir()
	kh := filepath.Join(dir, "known_hosts")
	if err := os.WriteFile(kh, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	body := "hosts:\n  ct01:\n    address: ct01.example.com\n    user: ctmgr\n    key: " +
		filepath.Join(dir, "missing_key") + "\n    known_hosts: " + kh + "\n"
	_, err := Load(writeConfig(t, body))
	if err == nil {
		t.Fatal("Load succeeded with a missing per-host key, want error")
	}
	if !strings.Contains(err.Error(), "hosts.ct01.key") || !strings.Contains(err.Error(), "missing_key") {
		t.Errorf("error %q does not name hosts.ct01.key and the path", err)
	}
}

func TestDecodeStrictAcceptsHostsAndNestedStacks(t *testing.T) {
	// The stacks disambiguation must survive KnownFields strictness: a
	// hosts: config with nested stacks decodes without unknown-field
	// complaints, populating the normalized map but NOT the legacy mirrors.
	body, _, _ := fixPaths(t, multiHostYAML)
	cfg, err := DecodeStrict("config.yaml", strings.NewReader(body))
	if err != nil {
		t.Fatalf("DecodeStrict(hosts: + nested stacks) = %v, want it accepted under strict decoding", err)
	}
	if len(cfg.Hosts) != 2 || len(cfg.StacksByHost) != 2 {
		t.Fatalf("decoded = hosts:%d, stacksByHost:%d", len(cfg.Hosts), len(cfg.StacksByHost))
	}
	if cfg.StacksByHost["ct01"]["web"].Backup == nil || cfg.StacksByHost["ct01"]["web"].Backup.KeepRemote != 3 {
		t.Errorf("StacksByHost[ct01][web] = %+v, want the nested override decoded", cfg.StacksByHost["ct01"]["web"])
	}
	if cfg.Host != (HostConfig{}) || len(cfg.Stacks) != 0 {
		t.Errorf("legacy mirrors on a hosts: config: Host=%+v Stacks=%+v, want both empty", cfg.Host, cfg.Stacks)
	}
}

func TestDecodeStrictRejectsUnknownFieldInNestedStack(t *testing.T) {
	// Strict checking reaches INTO the nested stacks subtree.
	body, _, _ := fixPaths(t, multiHostYAML+"  ct02:\n    db:\n      backup:\n        bogus: 1\n")
	if _, err := DecodeStrict("config.yaml", strings.NewReader(body)); err == nil {
		t.Error("DecodeStrict accepted an unknown field inside a nested stack, want error")
	}
	body, _, _ = fixPaths(t, multiHostYAML+"  ct02:\n    db:\n      bogus: 1\n")
	if _, err := DecodeStrict("config.yaml", strings.NewReader(body)); err == nil {
		t.Error("DecodeStrict accepted an unknown field inside a nested stack entry, want error")
	}
}

func TestLoadRejectsNestedStacksWithLegacyHost(t *testing.T) {
	// Nested stacks under the legacy host: block — the host names would be
	// silently meaningless; the error points at the forms.
	body, _, _ := fixPaths(t, `
host:
  address: host.example.com
  user: ctmgr
  key: @KEY@
  known_hosts: @KH@
stacks:
  default:
    web:
      backup:
        keep_remote: 3
`)
	_, err := Load(writeConfig(t, body))
	if err == nil {
		t.Fatal("Load accepted a nested stacks block with the legacy host:, want error")
	}
	if !strings.Contains(err.Error(), "keyed per host") || !strings.Contains(err.Error(), "hosts:") {
		t.Errorf("error %q is not the nested-under-legacy callout", err)
	}
}

func TestLoadHostsIgnoresCTMGRSSHKeyEnv(t *testing.T) {
	// One environment key cannot stand in for several hosts' keys: the
	// override applies to the legacy block only (documented pass-1 rule).
	body, key, kh := fixPaths(t, `
hosts:
  ct01:
    address: ct01.example.com
    user: ctmgr
    key: @KEY@
    known_hosts: @KH@
`)
	envKey := filepath.Join(t.TempDir(), "env_key")
	if err := os.WriteFile(envKey, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CTMGR_SSH_KEY", envKey)

	cfg, err := Load(writeConfig(t, body))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Hosts["ct01"].Key != key {
		t.Errorf("Hosts[ct01].Key = %q, want the config value %q (env must not touch hosts: entries)", cfg.Hosts["ct01"].Key, key)
	}
	if cfg.Hosts["ct01"].KnownHosts != kh {
		t.Errorf("Hosts[ct01].KnownHosts = %q, want %q", cfg.Hosts["ct01"].KnownHosts, kh)
	}
}

func TestOverrideBackupModeClearsNestedOverrides(t *testing.T) {
	// The --mode run override beats config and per-stack overrides in BOTH
	// forms: the nested stacks.<host>.<stack> mode is cleared too.
	cfg := Config{
		Backup: BackupConfig{Mode: ModeStopStart},
		StacksByHost: map[string]map[string]StackConfig{
			"ct01": {
				"web": {Backup: &BackupConfig{Mode: ModeStopStart, KeepRemote: 3}},
				"api": {},
			},
		},
	}
	cfg.OverrideBackupMode(ModeLive)
	if got := cfg.EffectiveBackupFor("ct01", "web"); got.Mode != ModeLive {
		t.Errorf("EffectiveBackupFor(ct01, web).Mode = %q, want %q (nested override cleared)", got.Mode, ModeLive)
	}
	if got := cfg.EffectiveBackupFor("ct01", "web"); got.KeepRemote != 3 {
		t.Errorf("KeepRemote = %d, want 3 (only mode is cleared)", got.KeepRemote)
	}
	if got := cfg.EffectiveBackupFor("ct01", "api"); got.Mode != ModeLive {
		t.Errorf("EffectiveBackupFor(ct01, api).Mode = %q, want %q", got.Mode, ModeLive)
	}
}

func TestMarshalConfigLegacyOutputUnchanged(t *testing.T) {
	// internal/onboard marshals a hand-built legacy config (ctmgr init): the
	// new normalized/mirror fields must not leak into the written file.
	cfg := Config{
		Host:      HostConfig{Address: "host.example.com", User: "ctmgr", Key: "/home/u/.ssh/id_ed25519", KnownHosts: "/home/u/.ssh/known_hosts"},
		StacksDir: "containers",
	}
	out, err := yaml.Marshal(&cfg)
	if err != nil {
		t.Fatal(err)
	}
	// Inspect the TOP-LEVEL keys of the written document (substring checks
	// would false-positive: known_hosts contains "hosts").
	var doc yaml.Node
	if err := yaml.Unmarshal(out, &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.Content) != 1 || doc.Content[0].Kind != yaml.MappingNode {
		t.Fatalf("marshaled config is not a mapping:\n%s", out)
	}
	keys := map[string]bool{}
	for _, k := range doc.Content[0].Content {
		keys[k.Value] = true
	}
	for _, unwanted := range []string{"hosts", "stacksByHost", "stacks"} {
		if keys[unwanted] {
			t.Errorf("marshaled config contains the %q key:\n%s", unwanted, out)
		}
	}
	for _, want := range []string{"host", "stacks_dir"} {
		if !keys[want] {
			t.Errorf("marshaled config lacks the %q key:\n%s", want, out)
		}
	}
}
