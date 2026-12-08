package config

import (
	"reflect"
	"strings"
	"testing"
)

// backupHostYAML is the minimal host section backup tests need; fixPaths
// fills in real key/known_hosts paths.
const backupHostYAML = "host:\n  address: host.example.com\n  user: ctmgr\n  key: @KEY@\n  known_hosts: @KH@\n"

func TestLoadBackupDefaults(t *testing.T) {
	// A config with no backup section gets all five defaults applied.
	body, _, _ := fixPaths(t, backupHostYAML)
	cfg, err := Load(writeConfig(t, body))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Backup.Mode != DefaultBackupMode {
		t.Errorf("Mode = %q, want default %q", cfg.Backup.Mode, DefaultBackupMode)
	}
	if cfg.Backup.KeepRemote != DefaultBackupKeep {
		t.Errorf("KeepRemote = %d, want default %d", cfg.Backup.KeepRemote, DefaultBackupKeep)
	}
	if cfg.Backup.Timezone != DefaultBackupTimezone {
		t.Errorf("Timezone = %q, want default %q", cfg.Backup.Timezone, DefaultBackupTimezone)
	}
	if cfg.Backup.RemoteDir != DefaultBackupRemoteDir {
		t.Errorf("RemoteDir = %q, want default %q (raw, ~ NOT expanded)", cfg.Backup.RemoteDir, DefaultBackupRemoteDir)
	}
	// keep_local has NO default to apply: 0 IS the default (unlimited local
	// retention — the v0.1.x posture), so it must decode as 0 untouched.
	if cfg.Backup.KeepLocal != 0 {
		t.Errorf("KeepLocal = %d, want the default 0 (unlimited; pruning is opt-in)", cfg.Backup.KeepLocal)
	}
	// Dir is a local path: its ~ must have been expanded, so it must not
	// start with "~" anymore.
	if strings.HasPrefix(cfg.Backup.Dir, "~") {
		t.Errorf("Dir = %q, want the ~ expanded to the local home", cfg.Backup.Dir)
	}
}

func TestLoadBackupOverridesTopLevel(t *testing.T) {
	// Every field overridable at the top level; dir's ~ is expanded locally,
	// remote_dir's ~ is deliberately NOT (it must reach the remote shell
	// unexpanded).
	t.Setenv("HOME", "/home/ctmgrlocal")
	body, _, _ := fixPaths(t, backupHostYAML+`
backup:
  dir: ~/bk
  remote_dir: ~/remotebk
  mode: stop-start
  timezone: Europe/Berlin
  keep_remote: 3
`)
	cfg, err := Load(writeConfig(t, body))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Backup.Dir != "/home/ctmgrlocal/bk" {
		t.Errorf("Dir = %q, want the ~ expanded locally", cfg.Backup.Dir)
	}
	if cfg.Backup.RemoteDir != "~/remotebk" {
		t.Errorf("RemoteDir = %q, want the raw ~/remotebk (never expanded at load)", cfg.Backup.RemoteDir)
	}
	if cfg.Backup.Mode != ModeStopStart {
		t.Errorf("Mode = %q, want %q", cfg.Backup.Mode, ModeStopStart)
	}
	if cfg.Backup.Timezone != "Europe/Berlin" {
		t.Errorf("Timezone = %q, want Europe/Berlin", cfg.Backup.Timezone)
	}
	if cfg.Backup.KeepRemote != 3 {
		t.Errorf("KeepRemote = %d, want 3", cfg.Backup.KeepRemote)
	}
}

func TestLoadBackupRemoteDirTildePreserved(t *testing.T) {
	// The core tilde asymmetry: backup.dir is expanded, backup.remote_dir is
	// not — assert the raw ~ survives on the DEFAULT value too.
	body, _, _ := fixPaths(t, backupHostYAML+"backup:\n  remote_dir: ~/backups/stacks\n")
	cfg, err := Load(writeConfig(t, body))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Backup.RemoteDir != "~/backups/stacks" {
		t.Errorf("RemoteDir = %q, want the raw ~/backups/stacks (never expanded at load)", cfg.Backup.RemoteDir)
	}
}

func TestLoadBackupDirExpandedViaExpandPath(t *testing.T) {
	t.Setenv("HOME", "/home/ctmgrlocal")
	body, _, _ := fixPaths(t, backupHostYAML+"backup:\n  dir: ~/backups/ctmgr\n")
	cfg, err := Load(writeConfig(t, body))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	// The expansion must go through ExpandPath (one home for the rule).
	want, err := ExpandPath("~/backups/ctmgr")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Backup.Dir != want {
		t.Errorf("Dir = %q, want ExpandPath's %q", cfg.Backup.Dir, want)
	}
}

func TestEffectiveBackupMergeMatrix(t *testing.T) {
	base := BackupConfig{
		Dir:        "~/bk",
		RemoteDir:  "~/rbk",
		Mode:       ModeLive,
		Timezone:   "UTC",
		KeepRemote: 7,
	}
	stackOnly := func(o *BackupConfig) Config {
		return Config{Backup: base, Stacks: map[string]StackConfig{"web": {Backup: o}}}
	}

	t.Run("no override", func(t *testing.T) {
		// stacks entry present but no backup override → inherit everything.
		got := stackOnly(nil).EffectiveBackup("web")
		if !reflect.DeepEqual(got, base) {
			t.Errorf("EffectiveBackup = %+v, want the base %+v", got, base)
		}
	})
	t.Run("unknown stack", func(t *testing.T) {
		got := Config{Backup: base}.EffectiveBackup("other")
		if !reflect.DeepEqual(got, base) {
			t.Errorf("EffectiveBackup = %+v, want the base %+v", got, base)
		}
	})
	t.Run("mode only", func(t *testing.T) {
		got := stackOnly(&BackupConfig{Mode: ModeStopStart}).EffectiveBackup("web")
		want := base
		want.Mode = ModeStopStart
		if !reflect.DeepEqual(got, want) {
			t.Errorf("EffectiveBackup = %+v, want %+v", got, want)
		}
	})
	t.Run("keep only", func(t *testing.T) {
		got := stackOnly(&BackupConfig{KeepRemote: 3}).EffectiveBackup("web")
		want := base
		want.KeepRemote = 3
		if !reflect.DeepEqual(got, want) {
			t.Errorf("EffectiveBackup = %+v, want %+v", got, want)
		}
	})
	t.Run("both mode and keep", func(t *testing.T) {
		got := stackOnly(&BackupConfig{Mode: ModeStopStart, KeepRemote: 14}).EffectiveBackup("web")
		want := base
		want.Mode = ModeStopStart
		want.KeepRemote = 14
		if !reflect.DeepEqual(got, want) {
			t.Errorf("EffectiveBackup = %+v, want %+v", got, want)
		}
	})
	t.Run("zero keep inherits", func(t *testing.T) {
		// keep_remote: 0 in an override is indistinguishable from unset and
		// must inherit (documented limitation on BackupConfig).
		got := stackOnly(&BackupConfig{KeepRemote: 0}).EffectiveBackup("web")
		if got.KeepRemote != base.KeepRemote {
			t.Errorf("KeepRemote = %d, want the inherited %d", got.KeepRemote, base.KeepRemote)
		}
	})
	t.Run("result is a copy", func(t *testing.T) {
		cfg := stackOnly(&BackupConfig{KeepRemote: 3})
		got := cfg.EffectiveBackup("web")
		got.KeepRemote = 99
		if cfg.Backup.KeepRemote != 7 {
			t.Errorf("mutating the result changed the config: KeepRemote = %d, want 7", cfg.Backup.KeepRemote)
		}
	})
	t.Run("override over loaded defaults", func(t *testing.T) {
		// On a config that went through Load, an override merges over the
		// applied defaults, not over zero values.
		t.Setenv("HOME", "/home/ctmgrlocal")
		body, _, _ := fixPaths(t, backupHostYAML+`
stacks:
  web:
    backup:
      keep_remote: 2
`)
		cfg, err := Load(writeConfig(t, body))
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		got := cfg.EffectiveBackup("web")
		if got.KeepRemote != 2 {
			t.Errorf("KeepRemote = %d, want the override 2", got.KeepRemote)
		}
		if got.Mode != DefaultBackupMode {
			t.Errorf("Mode = %q, want the default %q", got.Mode, DefaultBackupMode)
		}
		if got.RemoteDir != DefaultBackupRemoteDir {
			t.Errorf("RemoteDir = %q, want the default %q", got.RemoteDir, DefaultBackupRemoteDir)
		}
	})
}

func TestLoadBackupInvalidMode(t *testing.T) {
	body, _, _ := fixPaths(t, backupHostYAML+"backup:\n  mode: snapshot\n")
	_, err := Load(writeConfig(t, body))
	if err == nil {
		t.Fatal("Load = nil error, want an invalid-mode error")
	}
	if !strings.Contains(err.Error(), `backup.mode "snapshot"`) || !strings.Contains(err.Error(), "live") {
		t.Errorf("err = %v, want it to name backup.mode and the valid values", err)
	}
}

func TestLoadBackupNegativeKeepRemote(t *testing.T) {
	body, _, _ := fixPaths(t, backupHostYAML+"backup:\n  keep_remote: -1\n")
	_, err := Load(writeConfig(t, body))
	if err == nil {
		t.Fatal("Load = nil error, want a negative-keep_remote error")
	}
	if !strings.Contains(err.Error(), "keep_remote") {
		t.Errorf("err = %v, want it to name keep_remote", err)
	}
}

func TestLoadBackupKeepLocal(t *testing.T) {
	// keep_local: 2 opts into local pruning: the top-level value decodes
	// as-is (no default is ever applied to it — 0 means unlimited).
	body, _, _ := fixPaths(t, backupHostYAML+"backup:\n  keep_local: 2\n")
	cfg, err := Load(writeConfig(t, body))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Backup.KeepLocal != 2 {
		t.Errorf("KeepLocal = %d, want 2", cfg.Backup.KeepLocal)
	}
}

func TestLoadBackupNegativeKeepLocal(t *testing.T) {
	// A negative keep_local is rejected at every YAML path it can appear
	// under: top level, the legacy flat per-stack form, and the multi-host
	// nested stacks.<host>.<stack> form.
	t.Run("top level", func(t *testing.T) {
		body, _, _ := fixPaths(t, backupHostYAML+"backup:\n  keep_local: -1\n")
		_, err := Load(writeConfig(t, body))
		if err == nil {
			t.Fatal("Load = nil error, want a negative-keep_local error")
		}
		if !strings.Contains(err.Error(), "keep_local") || !strings.Contains(err.Error(), "-1") {
			t.Errorf("err = %v, want it to name keep_local and the value", err)
		}
	})
	t.Run("per-stack flat", func(t *testing.T) {
		body, _, _ := fixPaths(t, backupHostYAML+"stacks:\n  web:\n    backup:\n      keep_local: -1\n")
		_, err := Load(writeConfig(t, body))
		if err == nil {
			t.Fatal("Load = nil error, want a negative-keep_local error")
		}
		if !strings.Contains(err.Error(), "stacks.web.backup.keep_local -1 is negative") {
			t.Errorf("err = %v, want the flat per-stack keep_local path named", err)
		}
	})
	t.Run("per-stack nested", func(t *testing.T) {
		// The multi-host nested path (ADR-0012): stacks.<host>.<stack>.backup.
		body, _, _ := fixPaths(t, `stacks_dir: services
hosts:
  ct01:
    address: ct01.example.com
    user: ctmgr
    key: @KEY@
    known_hosts: @KH@
backup:
  timezone: UTC
stacks:
  ct01:
    web:
      backup:
        keep_local: -1
`)
		_, err := Load(writeConfig(t, body))
		if err == nil {
			t.Fatal("Load = nil error, want a negative-keep_local error")
		}
		if !strings.Contains(err.Error(), "stacks.ct01.web.backup.keep_local -1 is negative") {
			t.Errorf("err = %v, want the nested keep_local path named", err)
		}
	})
}

func TestEffectiveBackupForKeepLocalMerge(t *testing.T) {
	// keep_local merges through EffectiveBackupFor from BOTH stack override
	// shapes: the flat legacy mirror (reachable as the "default" host on a
	// loaded legacy config) and the multi-host nested map.
	t.Run("flat override over loaded defaults", func(t *testing.T) {
		t.Setenv("HOME", "/home/ctmgrlocal")
		body, _, _ := fixPaths(t, backupHostYAML+`stacks:
  web:
    backup:
      keep_local: 2
`)
		cfg, err := Load(writeConfig(t, body))
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		got := cfg.EffectiveBackupFor("default", "web")
		if got.KeepLocal != 2 {
			t.Errorf("EffectiveBackupFor(default, web).KeepLocal = %d, want the flat override 2", got.KeepLocal)
		}
		if got.KeepRemote != DefaultBackupKeep {
			t.Errorf("EffectiveBackupFor(default, web).KeepRemote = %d, want the default %d", got.KeepRemote, DefaultBackupKeep)
		}
	})
	t.Run("nested override", func(t *testing.T) {
		body, _, _ := fixPaths(t, `stacks_dir: services
hosts:
  ct01:
    address: ct01.example.com
    user: ctmgr
    key: @KEY@
    known_hosts: @KH@
backup:
  timezone: UTC
stacks:
  ct01:
    web:
      backup:
        keep_local: 3
`)
		cfg, err := Load(writeConfig(t, body))
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		got := cfg.EffectiveBackupFor("ct01", "web")
		if got.KeepLocal != 3 {
			t.Errorf("EffectiveBackupFor(ct01, web).KeepLocal = %d, want the nested override 3", got.KeepLocal)
		}
		if got.KeepRemote != DefaultBackupKeep {
			t.Errorf("EffectiveBackupFor(ct01, web).KeepRemote = %d, want the default %d", got.KeepRemote, DefaultBackupKeep)
		}
	})
	t.Run("no override inherits the top level", func(t *testing.T) {
		t.Setenv("HOME", "/home/ctmgrlocal")
		body, _, _ := fixPaths(t, backupHostYAML+"backup:\n  keep_local: 5\n")
		cfg, err := Load(writeConfig(t, body))
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if got := cfg.EffectiveBackupFor("default", "web").KeepLocal; got != 5 {
			t.Errorf("EffectiveBackupFor(default, web).KeepLocal = %d, want the inherited 5", got)
		}
	})
	t.Run("zero keep_local inherits", func(t *testing.T) {
		// keep_local: 0 in an override is indistinguishable from unset and
		// must inherit (documented limitation on BackupConfig): 0 IS the
		// unlimited default, so no explicit per-stack "keep everything"
		// override exists. Hand-built through StacksByHost so the merge
		// actually runs.
		base := Config{
			Backup:       BackupConfig{KeepLocal: 4},
			StacksByHost: map[string]map[string]StackConfig{"default": {"web": {Backup: &BackupConfig{}}}},
		}
		if got := base.EffectiveBackupFor("default", "web").KeepLocal; got != 4 {
			t.Errorf("KeepLocal = %d, want the inherited 4", got)
		}
	})
}

func TestLoadBackupInvalidTimezone(t *testing.T) {
	body, _, _ := fixPaths(t, backupHostYAML+"backup:\n  timezone: Mars/Olympus\n")
	_, err := Load(writeConfig(t, body))
	if err == nil {
		t.Fatal("Load = nil error, want an invalid-timezone error")
	}
	if !strings.Contains(err.Error(), "Mars/Olympus") {
		t.Errorf("err = %v, want it to name the offending value", err)
	}
}

// TestValidateShapeValidatesBackupFieldsWithStacksDirSet (M5.2 review H1,
// CWE-1289 regression): with stacks_dir set — the normal case, in practice —
// ValidateShape used to return right after the stacks_dir check, so the
// backup.* rules and the stacks-key loop never ran: none of backup.mode,
// keep_remote, timezone, remote_dir, or the stack keys were validated. Every
// hostile field must be rejected by ValidateShape even when stacks_dir is
// set.
func TestValidateShapeValidatesBackupFieldsWithStacksDirSet(t *testing.T) {
	host := HostConfig{Address: "host.example.com", User: "ctmgr", Key: "k", KnownHosts: "kh"}
	cases := []struct {
		name string
		cfg  Config
		want string // substring of the expected error
	}{
		{
			"hostile remote_dir",
			Config{Host: host, StacksDir: "containers", Backup: BackupConfig{RemoteDir: "~/x$(evil);rm -rf ~"}},
			"remote_dir",
		},
		{
			"bogus mode",
			Config{Host: host, StacksDir: "containers", Backup: BackupConfig{Mode: "bogus"}},
			`backup.mode "bogus" is invalid`,
		},
		{
			"negative keep_remote",
			Config{Host: host, StacksDir: "containers", Backup: BackupConfig{KeepRemote: -5}},
			"keep_remote -5 is negative",
		},
		{
			"bogus timezone",
			Config{Host: host, StacksDir: "containers", Backup: BackupConfig{Timezone: "Mars/Olympus"}},
			"Mars/Olympus",
		},
		{
			"hostile per-stack remote_dir",
			Config{Host: host, StacksDir: "containers", Stacks: map[string]StackConfig{
				"web": {Backup: &BackupConfig{RemoteDir: "~/x$(evil);rm -rf ~"}},
			}},
			"remote_dir",
		},
		{
			"per-stack bogus mode",
			Config{Host: host, StacksDir: "containers", Stacks: map[string]StackConfig{
				"web": {Backup: &BackupConfig{Mode: "bogus"}},
			}},
			`stacks.web.backup.mode "bogus" is invalid`,
		},
		{
			"per-stack negative keep_remote",
			Config{Host: host, StacksDir: "containers", Stacks: map[string]StackConfig{
				"web": {Backup: &BackupConfig{KeepRemote: -5}},
			}},
			"keep_remote -5 is negative",
		},
		{
			"stack key path traversal",
			Config{Host: host, StacksDir: "containers", Stacks: map[string]StackConfig{
				"../evil": {},
			}},
			`"../evil"`,
		},
	}
	for _, tc := range cases {
		err := ValidateShape(tc.cfg)
		if err == nil {
			t.Errorf("%s: ValidateShape succeeded, want error", tc.name)
			continue
		}
		if !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: ValidateShape error %q lacks %q", tc.name, err, tc.want)
		}
	}
}

// TestLoadValidatesBackupFieldsWithStacksDirSet (M5.2 review H1 regression,
// Load side): the same hostile fields as the ValidateShape table above, but
// through a real config FILE with stacks_dir set — the configuration shape
// real users have, under which Load used to validate none of them.
func TestLoadValidatesBackupFieldsWithStacksDirSet(t *testing.T) {
	cases := []struct {
		name  string
		extra string // YAML appended after the stacks_dir line
		want  string // substring of the expected error
	}{
		{"hostile remote_dir", "backup:\n  remote_dir: ~/x$(evil);rm -rf ~\n", "remote_dir"},
		{"bogus mode", "backup:\n  mode: bogus\n", `backup.mode "bogus" is invalid`},
		{"negative keep_remote", "backup:\n  keep_remote: -5\n", "keep_remote -5 is negative"},
		{"bogus timezone", "backup:\n  timezone: Mars/Olympus\n", "Mars/Olympus"},
		{"per-stack bogus mode", "stacks:\n  web:\n    backup:\n      mode: bogus\n", `stacks.web.backup.mode "bogus" is invalid`},
		{"stack key path traversal", "stacks:\n  ../evil:\n    backup:\n      keep_remote: 1\n", `"../evil"`},
	}
	for _, tc := range cases {
		body, _, _ := fixPaths(t, backupHostYAML+"stacks_dir: containers\n"+tc.extra)
		_, err := Load(writeConfig(t, body))
		if err == nil {
			t.Errorf("%s: Load succeeded, want error", tc.name)
			continue
		}
		if !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: Load error %q lacks %q", tc.name, err, tc.want)
		}
	}
}

func TestLoadBackupInvalidStackKey(t *testing.T) {
	body, _, _ := fixPaths(t, backupHostYAML+`
stacks:
  "web api":
    backup:
      keep_remote: 3
`)
	_, err := Load(writeConfig(t, body))
	if err == nil {
		t.Fatal("Load = nil error, want an invalid stack-name error")
	}
	if !strings.Contains(err.Error(), "web api") {
		t.Errorf("err = %v, want it to name the offending stack key", err)
	}
}

func TestLoadBackupInvalidPerStackField(t *testing.T) {
	body, _, _ := fixPaths(t, backupHostYAML+`
stacks:
  web:
    backup:
      mode: snapshot
`)
	_, err := Load(writeConfig(t, body))
	if err == nil {
		t.Fatal("Load = nil error, want an invalid per-stack mode error")
	}
	if !strings.Contains(err.Error(), "stacks.web.backup.mode") {
		t.Errorf("err = %v, want it to name stacks.web.backup.mode", err)
	}
}

func TestOverrideBackupModeWinsOverEverything(t *testing.T) {
	// A CLI --mode flag overrides both the top-level backup.mode and every
	// per-stack stacks.<name>.backup.mode override.
	cfg := Config{
		Backup: BackupConfig{Mode: ModeStopStart},
		Stacks: map[string]StackConfig{
			"web": {Backup: &BackupConfig{Mode: ModeStopStart, KeepRemote: 3}},
			"api": {}, // no backup override at all
		},
	}
	cfg.OverrideBackupMode(ModeLive)
	if got := cfg.EffectiveBackup("web"); got.Mode != ModeLive {
		t.Errorf("EffectiveBackup(web).Mode = %q, want %q (per-stack override cleared)", got.Mode, ModeLive)
	}
	if got := cfg.EffectiveBackup("api"); got.Mode != ModeLive {
		t.Errorf("EffectiveBackup(api).Mode = %q, want %q", got.Mode, ModeLive)
	}
	// Non-mode override fields survive the clearing.
	if got := cfg.EffectiveBackup("web").KeepRemote; got != 3 {
		t.Errorf("EffectiveBackup(web).KeepRemote = %d, want 3 (only mode is cleared)", got)
	}
}

func TestValidateRemoteDir(t *testing.T) {
	valid := []string{
		"~/backups/ctmgr",
		"~",
		"~/",
		"/srv/bak",
		"containers_bak",
		"a/b_c-d.e",
		"/",
	}
	for _, dir := range valid {
		if err := ValidateRemoteDir(dir); err != nil {
			t.Errorf("ValidateRemoteDir(%q) = %v, want nil", dir, err)
		}
	}
	invalid := map[string]string{
		"~user/x":      "~user home paths are not allowlisted",
		"~/ x":         "space",
		"-leading":     "option",
		"a;b":          "metacharacter",
		"a$b":          "metacharacter",
		"a`b":          "metacharacter",
		"a|b":          "metacharacter",
		"quote'inside": "metacharacter",
		"a\\b":         "metacharacter",
		"*":            "metacharacter",
		"~/../y":       ".. escapes the home directory",
		"a/./b":        ". segment",
		"..":           "whole path is ..",
		"./x":          ". segment",
	}
	for dir, why := range invalid {
		if err := ValidateRemoteDir(dir); err == nil {
			t.Errorf("ValidateRemoteDir(%q) = nil error, want a rejection (%s)", dir, why)
		}
	}
	// Dot-segment rejections must name the rule.
	for _, dir := range []string{"~/../y", "a/./b", "..", "./x"} {
		err := ValidateRemoteDir(dir)
		if err == nil {
			t.Fatalf("ValidateRemoteDir(%q) succeeded, want a dot-segment rejection", dir)
		}
		if !strings.Contains(err.Error(), "path segments '.' and '..' are not allowed") {
			t.Errorf("ValidateRemoteDir(%q) error %q does not name the dot-segment rule", dir, err)
		}
	}
	// Legit multi-segment paths (with and without a leading ~) stay valid.
	for _, dir := range []string{"containers", "~/backups/ctmgr", "a/b"} {
		if err := ValidateRemoteDir(dir); err != nil {
			t.Errorf("ValidateRemoteDir(%q) = %v, want nil", dir, err)
		}
	}
	// A leading-dash rejection must explain the shell-option danger.
	if err := ValidateRemoteDir("-leading"); err == nil || !strings.Contains(err.Error(), "-") {
		t.Errorf("ValidateRemoteDir(\"-leading\") = %v, want an error mentioning the leading dash", err)
	}
}

func TestDecodeStrictAcceptsBackupSections(t *testing.T) {
	// Strict decoding must accept the new backup/stacks sections (not flag
	// them as unknown fields) while still rejecting genuinely unknown ones.
	body, _, _ := fixPaths(t, backupHostYAML+`
backup:
  dir: ~/bk
  remote_dir: ~/rbk
  mode: live
  timezone: UTC
  keep_remote: 7
stacks:
  web:
    backup:
      keep_remote: 3
`)
	cfg, err := DecodeStrict("config.yaml", strings.NewReader(body))
	if err != nil {
		t.Fatalf("DecodeStrict = %v, want the backup/stacks sections accepted", err)
	}
	if cfg.Backup.KeepRemote != 7 || cfg.Stacks["web"].Backup.KeepRemote != 3 {
		t.Errorf("decoded config = %+v, want the backup fields decoded", cfg)
	}
}

func TestDecodeStrictStillRejectsUnknownFields(t *testing.T) {
	body, _, _ := fixPaths(t, backupHostYAML+"backup:\n  keep_remote: 7\n  totally_unknown: x\n")
	if _, err := DecodeStrict("config.yaml", strings.NewReader(body)); err == nil {
		t.Error("DecodeStrict = nil error, want a rejection of the unknown backup field")
	}
	body, _, _ = fixPaths(t, backupHostYAML+"stacks:\n  web:\n    bogus: 1\n")
	if _, err := DecodeStrict("config.yaml", strings.NewReader(body)); err == nil {
		t.Error("DecodeStrict = nil error, want a rejection of the unknown per-stack field")
	}
}

func TestResolveTimezone(t *testing.T) {
	cases := []struct {
		in   string
		want string // String() of the resolved location
	}{
		{"local", "Local"},
		{"LOCAL", "Local"},
		{"Local", "Local"},
		{"UTC", "UTC"},
		{"utc", "UTC"},
		{"Europe/Berlin", "Europe/Berlin"},
		{"America/New_York", "America/New_York"},
	}
	for _, c := range cases {
		loc, err := ResolveTimezone(c.in)
		if err != nil {
			t.Errorf("ResolveTimezone(%q) = %v, want nil", c.in, err)
			continue
		}
		if got := loc.String(); got != c.want {
			t.Errorf("ResolveTimezone(%q).String() = %q, want %q", c.in, got, c.want)
		}
	}
	_, err := ResolveTimezone("Not/AZone")
	if err == nil || !strings.Contains(err.Error(), "Not/AZone") {
		t.Errorf("ResolveTimezone(\"Not/AZone\") err = %v, want an error naming the value", err)
	}
	_, err = ResolveTimezone("")
	if err == nil {
		t.Error("ResolveTimezone(\"\") = nil error, want an empty-value error")
	}
}

func TestResolveTimezoneCached(t *testing.T) {
	// Two lookups of the same IANA name must return the same cached
	// *time.Location (tzCache), not two separately parsed copies.
	a, err := ResolveTimezone("Pacific/Chatham")
	if err != nil {
		t.Fatal(err)
	}
	b, err := ResolveTimezone("Pacific/Chatham")
	if err != nil {
		t.Fatal(err)
	}
	if a != b {
		t.Errorf("second lookup returned %v, want the cached %v", b, a)
	}
}

func TestValidateShapeAllowsEmptyBackupFields(t *testing.T) {
	// Empty/zero backup fields are valid at shape level (Load defaults them);
	// a shape-only validation must not demand them.
	cfg := Config{
		Host: HostConfig{Address: "h", User: "u", Key: "k", KnownHosts: "kh"},
		Backup: BackupConfig{
			RemoteDir: "~/rbk",
		},
		Stacks: map[string]StackConfig{"web": {}},
	}
	if err := ValidateShape(cfg); err != nil {
		t.Errorf("ValidateShape = %v, want nil for unset backup fields", err)
	}
}
