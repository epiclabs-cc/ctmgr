package config

import (
	"errors"
	"reflect"
	"strings"
	"testing"
)

func TestHostViewProjectsNamedHost(t *testing.T) {
	cfg := loadMultiHost(t)

	view, err := cfg.HostView("ct01")
	if err != nil {
		t.Fatalf("HostView(ct01): %v", err)
	}
	hc := view.Host
	if hc.Address != "ct01.example.com" || hc.User != "ctmgr" {
		t.Errorf("view.Host = %+v, want the ct01 connection block", hc)
	}
	// The per-host stacks_dir override wins — on BOTH places a consumer
	// reads it (the Host block and the top-level dir).
	if hc.StacksDir != "srv/ct01stacks" || view.StacksDir != "srv/ct01stacks" {
		t.Errorf("view stacks dirs = (%q, %q), want the ct01 override on both", hc.StacksDir, view.StacksDir)
	}
	// The host's stacks are flattened into the legacy mirror, so the
	// pre-multi-host EffectiveBackup works unchanged on the view.
	if len(view.Stacks) != 1 || view.Stacks["web"].Backup == nil || view.Stacks["web"].Backup.KeepRemote != 3 {
		t.Errorf("view.Stacks = %+v, want ct01's nested stacks flattened", view.Stacks)
	}
	if got := view.EffectiveBackup("web"); got.KeepRemote != 3 {
		t.Errorf("view.EffectiveBackup(web).KeepRemote = %d, want the ct01 override 3", got.KeepRemote)
	}
	if got := view.EffectiveBackup("web"); got.Mode != DefaultBackupMode {
		t.Errorf("view.EffectiveBackup(web).Mode = %q, want the global default", got.Mode)
	}
	// ct02's stacks must NOT leak into ct01's view.
	if _, ok := view.Stacks["api"]; ok {
		t.Errorf("view.Stacks = %+v: ct02's api override leaked into ct01's view", view.Stacks)
	}
	// The projection IS a single-host config: the maps are cleared and the
	// global backup policy is carried over.
	if len(view.Hosts) != 0 || len(view.StacksByHost) != 0 {
		t.Errorf("view = Hosts:%v StacksByHost:%v, want both cleared", view.Hosts, view.StacksByHost)
	}
	if !reflect.DeepEqual(view.Backup, cfg.Backup) {
		t.Errorf("view.Backup = %+v, want the global policy %+v", view.Backup, cfg.Backup)
	}
}

func TestHostViewPerHostStacksDirFallback(t *testing.T) {
	// ct02 has no stacks_dir override: the view carries the global one — and
	// ct02's own stacks overrides, not ct01's.
	cfg := loadMultiHost(t)
	view, err := cfg.HostView("ct02")
	if err != nil {
		t.Fatalf("HostView(ct02): %v", err)
	}
	if view.Host.StacksDir != "services" || view.StacksDir != "services" {
		t.Errorf("view stacks dirs = (%q, %q), want the global fallback", view.Host.StacksDir, view.StacksDir)
	}
	if view.Host.Address != "ct02.example.com:2222" {
		t.Errorf("view.Host.Address = %q, want ct02's", view.Host.Address)
	}
	if len(view.Stacks) != 1 || view.Stacks["api"].Backup == nil || view.Stacks["api"].Backup.Mode != ModeStopStart {
		t.Errorf("view.Stacks = %+v, want ct02's api override", view.Stacks)
	}
	if got := view.EffectiveBackup("api"); got.Mode != ModeStopStart {
		t.Errorf("view.EffectiveBackup(api).Mode = %q, want stop-start", got.Mode)
	}
}

func TestHostViewIsACopy(t *testing.T) {
	// Mutating the view must never touch the config it was projected from.
	cfg := loadMultiHost(t)
	view, err := cfg.HostView("ct01")
	if err != nil {
		t.Fatalf("HostView(ct01): %v", err)
	}
	view.Host.User = "changed"
	view.StacksDir = "changed"
	if cfg.Hosts["ct01"].User != "ctmgr" || cfg.Hosts["ct01"].StacksDir != "srv/ct01stacks" {
		t.Errorf("mutating the view changed cfg.Hosts[ct01] = %+v", cfg.Hosts["ct01"])
	}
}

func TestHostViewLegacyProjectionEquivalence(t *testing.T) {
	// On a legacy config the view IS the legacy mirror shape — and both
	// spellings of the host name ("", the implicit "default") agree.
	body, key, kh := fixPaths(t, validYAML+"stacks:\n  web:\n    backup:\n      keep_remote: 3\n")
	cfg, err := Load(writeConfig(t, body))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	implicit, err := cfg.HostView("")
	if err != nil {
		t.Fatalf("HostView(\"\"): %v", err)
	}
	named, err := cfg.HostView("default")
	if err != nil {
		t.Fatalf("HostView(default): %v", err)
	}
	if !reflect.DeepEqual(implicit, named) {
		t.Errorf("HostView(\"\") = %+v, HostView(default) = %+v, want identical legacy projections", implicit, named)
	}
	// Mirror semantics: exactly the legacy Host/Stacks/StacksDir/Backup. The
	// one deliberate difference: the view's Host.StacksDir is RESOLVED (the
	// legacy block has no stacks_dir of its own; the mirror leaves it empty
	// while Hosts[default] carries the resolved global).
	if implicit.Host.Address != cfg.Host.Address || implicit.Host.User != cfg.Host.User ||
		implicit.Host.Key != key || implicit.Host.KnownHosts != kh {
		t.Errorf("view.Host = %+v, want the legacy block's values", implicit.Host)
	}
	if implicit.Host.StacksDir != cfg.StacksDir {
		t.Errorf("view.Host.StacksDir = %q, want the resolved global %q", implicit.Host.StacksDir, cfg.StacksDir)
	}
	if !reflect.DeepEqual(implicit.Stacks, cfg.Stacks) {
		t.Errorf("view.Stacks = %+v, want the legacy mirror %+v", implicit.Stacks, cfg.Stacks)
	}
	if !reflect.DeepEqual(implicit.Backup, cfg.Backup) {
		t.Errorf("view.Backup = %+v, want the legacy %+v", implicit.Backup, cfg.Backup)
	}
	if len(implicit.Hosts) != 0 || len(implicit.StacksByHost) != 0 {
		t.Errorf("view = Hosts:%v StacksByHost:%v, want both cleared", implicit.Hosts, implicit.StacksByHost)
	}
	if got := implicit.EffectiveBackup("web"); got.KeepRemote != 3 {
		t.Errorf("view.EffectiveBackup(web).KeepRemote = %d, want the legacy override 3", got.KeepRemote)
	}
}

func TestHostViewImplicitSingleHost(t *testing.T) {
	// A hosts: config with exactly ONE host selects it implicitly — no name
	// needed (the multi-host ambiguity needs 2+ hosts).
	body, _, _ := fixPaths(t, `
stacks_dir: services
hosts:
  only:
    address: only.example.com
    user: ctmgr
    key: @KEY@
    known_hosts: @KH@
`)
	cfg, err := Load(writeConfig(t, body))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	view, err := cfg.HostView("")
	if err != nil {
		t.Fatalf("HostView(\"\") on a one-host config: %v", err)
	}
	if view.Host.Address != "only.example.com" || view.Host.StacksDir != "services" {
		t.Errorf("view.Host = %+v, want the only host with the resolved stacks dir", view.Host)
	}
}

func TestHostViewUnknownHost(t *testing.T) {
	cfg := loadMultiHost(t)
	_, err := cfg.HostView("ghost")
	if err == nil {
		t.Fatal("HostView(ghost) succeeded, want an error")
	}
	if errors.Is(err, ErrAmbiguousHost) {
		t.Errorf("HostView(ghost) = %v, must NOT be the ambiguous-host error", err)
	}
	if !strings.Contains(err.Error(), "ghost") || !strings.Contains(err.Error(), "ct01") {
		t.Errorf("error %q does not name the unknown host and the defined ones", err)
	}
}

func TestHostViewAmbiguous(t *testing.T) {
	// Two hosts, no name: the ambiguity is the error, distinguishable via
	// errors.Is, and it names the hosts and the fix.
	cfg := loadMultiHost(t)
	_, err := cfg.HostView("")
	if err == nil {
		t.Fatal("HostView(\"\") succeeded on a two-host config, want an error")
	}
	if !errors.Is(err, ErrAmbiguousHost) {
		t.Errorf("HostView(\"\") = %v, want an error wrapping ErrAmbiguousHost", err)
	}
	for _, want := range []string{"ct01", "ct02", "--host"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %q", err, want)
		}
	}
}

func TestHostViewNoHostAtAll(t *testing.T) {
	// An empty config errors with the add-a-host guidance, not a panic.
	_, err := Config{}.HostView("")
	if err == nil || !strings.Contains(err.Error(), "no host configured") {
		t.Errorf("HostView(\"\") on an empty config = %v, want the no-host error", err)
	}
}
