package cmd

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/epiclabs-cc/ctmgr/internal/config"
	"github.com/epiclabs-cc/ctmgr/internal/ssh"
)

// The tarball file name embeds internal/backup's unpinned clock (it stamps
// the local wall-clock time into the name), so the cmd-layer tests here
// cannot use the exact-string fakeRunner the status/host tests use: the
// commands would have to name a tarball that does not exist yet at setup
// time. patternRunner matches by predicate instead — first matching rule
// wins — and records every command in order so tests can still assert the
// command shapes (e.g. that a stop-start command never ran).
type patternRule struct {
	match func(cmd string) bool
	res   ssh.Result
	data  []byte // Stream writes these to the caller's writer
}

type patternRunner struct {
	rules []patternRule
	ran   []string
}

func (f *patternRunner) Run(_ context.Context, cmd string) (ssh.Result, error) {
	f.ran = append(f.ran, cmd)
	for _, r := range f.rules {
		if r.match(cmd) {
			return r.res, nil
		}
	}
	return ssh.Result{}, fmt.Errorf("patternRunner: unexpected command: %s", cmd)
}

func (f *patternRunner) Stream(_ context.Context, cmd string, w io.Writer) (ssh.Result, error) {
	f.ran = append(f.ran, cmd)
	for _, r := range f.rules {
		if r.match(cmd) {
			if _, err := w.Write(r.data); err != nil {
				return ssh.Result{}, fmt.Errorf("patternRunner: writing canned bytes: %w", err)
			}
			return r.res, nil
		}
	}
	return ssh.Result{}, fmt.Errorf("patternRunner: unexpected Stream call: %s", cmd)
}

func (f *patternRunner) ranAny(want string) bool {
	for _, c := range f.ran {
		if strings.Contains(c, want) {
			return true
		}
	}
	return false
}

func prefix(p string) func(string) bool {
	return func(c string) bool { return strings.HasPrefix(c, p) }
}
func contains(s string) func(string) bool {
	return func(c string) bool { return strings.Contains(c, s) }
}
func suffix(s string) func(string) bool {
	return func(c string) bool { return strings.HasSuffix(c, s) }
}

// gzPayload produces real gzip bytes: the pull assertions must survive the
// library's full gzip-stream verification (trailer CRC/ISIZE included).
func gzPayload(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := io.WriteString(zw, "tarball\n"); err != nil {
		t.Fatalf("gzip write: %v", err)
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	return buf.Bytes()
}

// backupCfg is fakeCfg plus a backup policy pointing at a per-test local dir.
func backupCfg(t *testing.T) config.Config {
	t.Helper()
	cfg := fakeCfg()
	cfg.Stacks = map[string]config.StackConfig{} // fakeCfg leaves Stacks nil
	cfg.Backup = config.BackupConfig{
		Dir:        t.TempDir(),
		RemoteDir:  "~/backups/ctmgr",
		Mode:       config.ModeLive,
		Timezone:   "UTC",
		KeepRemote: 7,
	}
	return cfg
}

// liveRules is the pattern set the live-tar backup flow needs: hostname,
// remote dir creation, tar to the staging part name, the atomic ln claim
// (L4: replaces the removed `[ -f ]` probe — the claim always wins here,
// so no collision), dropping the part link, the tarball pull, and
// retention. Stacks-specific rules (e.g. a failing tar for one stack) go
// BEFORE the generic rules — first match wins.
func liveRules(gz []byte) []patternRule {
	return []patternRule{
		{match: prefix("uname -n"), res: ssh.Result{Stdout: "host1\n"}},
		{match: prefix("[ -d "), res: ssh.Result{}},                    // mkdir remote dir
		{match: contains("tar czf "), res: ssh.Result{}},               // tar to the part name succeeds
		{match: prefix("ln "), res: ssh.Result{}},                      // atomic claim: no EEXIST, the ln wins
		{match: prefix("rm -f "), res: ssh.Result{}},                   // drop the part link (also the best-effort cleanup)
		{match: prefix("cat ~/backups/"), res: ssh.Result{}, data: gz}, // tarball pull
		{match: prefix("ls -1 "), res: ssh.Result{}},                   // retention: nothing to prune
	}
}

func TestValidateBackupTarget(t *testing.T) {
	tests := []struct {
		name    string
		stack   string
		all     bool
		wantStk string
		wantAll bool
		wantErr string // "" = no error
	}{
		{"stack", "web", false, "web", false, ""},
		{"all", "", true, "", true, ""},
		{"neither", "", false, "", false, "nothing to back up"},
		{"both", "web", true, "", false, "not both"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stack, useAll, err := validateBackupTarget(tt.stack, tt.all)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("validateBackupTarget = (%q, %v, %v), want an error containing %q", stack, useAll, err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("validateBackupTarget = %v, want nil", err)
			}
			if stack != tt.wantStk || useAll != tt.wantAll {
				t.Errorf("validateBackupTarget = (%q, %v), want (%q, %v)", stack, useAll, tt.wantStk, tt.wantAll)
			}
		})
	}
}

func TestValidateBackupMode(t *testing.T) {
	for _, ok := range []string{"", config.ModeLive, config.ModeStopStart} {
		if err := validateBackupMode(ok); err != nil {
			t.Errorf("validateBackupMode(%q) = %v, want nil", ok, err)
		}
	}
	// An unknown value must name the flag and the offending value.
	err := validateBackupMode("snapshot")
	if err == nil || !strings.Contains(err.Error(), "--mode") || !strings.Contains(err.Error(), "snapshot") {
		t.Errorf("validateBackupMode(\"snapshot\") = %v, want an actionable error naming the flag and the value", err)
	}
}

func TestRunBackupTargetsSingleStackHappyPath(t *testing.T) {
	cfg := backupCfg(t)
	f := &patternRunner{rules: liveRules(gzPayload(t))}

	var out strings.Builder
	err := runBackupTargets(context.Background(), cfg, f, "default", nil, "web", false, "", &out)
	if err != nil {
		t.Fatalf("runBackupTargets = %v, want nil", err)
	}

	// One ✓ line: stack name + the pulled tarball's local path.
	got := out.String()
	lineRe := regexp.MustCompile(`(?m)^✓ web (\S+\.tar\.gz)$`)
	m := lineRe.FindStringSubmatch(got)
	if m == nil {
		t.Fatalf("output %q: want a `✓ web <localpath>` line", got)
	}
	if _, statErr := os.Stat(m[1]); statErr != nil {
		t.Errorf("printed LocalPath %q does not exist on disk: %v", m[1], statErr)
	}
	if !strings.Contains(got, "1 ok, 0 failed") {
		t.Errorf("output %q: want the summary line", got)
	}
}

func TestRunBackupTargetsStackDownExitsOne(t *testing.T) {
	// stop-start with an always-empty ps: the stack never comes back up →
	// the loud stack-down Result (with the safety-net LocalPath), printed
	// with ✗, and ExitError{1}.
	cfg := backupCfg(t)
	cfg.Backup.Mode = config.ModeStopStart
	cfg.Stacks["web"] = config.StackConfig{} // the drift probe's discovery
	gz := gzPayload(t)
	f := &patternRunner{rules: append([]patternRule{
		{match: prefix("ls -1 'containers'"), res: ssh.Result{Stdout: "web\n"}}, // the drift probe's discovery
		{match: contains("ps -a --format json"), res: ssh.Result{}},             // nothing running, ever (L5: no running-state container)
		{match: contains("compose.yml' stop"), res: ssh.Result{}},
		{match: suffix("up -d"), res: ssh.Result{}},
		{match: prefix("cat 'containers/"), res: ssh.Result{Stdout: "IMG_TAG=1.0\n"}},
		{match: prefix("if [ -f "), res: ssh.Result{Stdout: "compose.yml\n"}},
	}, liveRules(gz)...)}

	var out strings.Builder
	err := runBackupTargets(context.Background(), cfg, f, "default", nil, "web", false, "", &out)

	var ee ExitError
	if !errors.As(err, &ee) || ee.Code != 1 {
		t.Fatalf("runBackupTargets = %v (%T), want ExitError{1}", err, err)
	}
	got := out.String()
	if !strings.Contains(got, "✗ web backup of web: STACK MAY BE DOWN") {
		t.Errorf("output %q: want the loud ✗ stack-down line", got)
	}
	// The safety net: the ✗ line names the local tarball, and it is real.
	pathRe := regexp.MustCompile(`local tarball is safe at (\S+\.tar\.gz)`)
	m := pathRe.FindStringSubmatch(got)
	if m == nil {
		t.Fatalf("output %q: want the local tarball named as the safety net", got)
	}
	if _, statErr := os.Stat(m[1]); statErr != nil {
		t.Errorf("safety net %q does not exist on disk: %v", m[1], statErr)
	}
	if !strings.Contains(got, "0 ok, 1 failed") {
		t.Errorf("output %q: want the summary line", got)
	}
}

func TestRunBackupTargetsAllMixed(t *testing.T) {
	// --all with two stacks: web succeeds, api's tar fails. Both lines are
	// printed (isolation: one failure never stops the run) and the exit is 1.
	cfg := backupCfg(t)
	gz := gzPayload(t)
	f := &patternRunner{rules: append([]patternRule{
		{match: prefix("ls -1 'containers'"), res: ssh.Result{Stdout: "web\napi\n"}},
		// api's tar fails BEFORE any pull: no cat for api.
		{match: contains("-C 'containers/api'"), res: ssh.Result{ExitCode: 1, Stderr: "tar: containers/api: Cannot open"}},
		// discovery's compose-file probe
		{match: prefix("if [ -f "), res: ssh.Result{Stdout: "compose.yml\n"}},
	}, liveRules(gz)...)}

	var out strings.Builder
	err := runBackupTargets(context.Background(), cfg, f, "default", nil, "", true, "", &out)

	var ee ExitError
	if !errors.As(err, &ee) || ee.Code != 1 {
		t.Fatalf("runBackupTargets = %v (%T), want ExitError{1}", err, err)
	}
	got := out.String()
	okRe := regexp.MustCompile(`(?m)^✓ web \S+\.tar\.gz$`)
	if !okRe.MatchString(got) {
		t.Errorf("output %q: want web's ✓ line with its local path", got)
	}
	if !strings.Contains(got, "✗ api ") || !strings.Contains(got, "tar failed (exit 1)") {
		t.Errorf("output %q: want api's ✗ line with the tar failure", got)
	}
	if !strings.Contains(got, "1 ok, 1 failed") {
		t.Errorf("output %q: want the mixed summary line", got)
	}
	// api failed at tar: exactly one tarball pull happened (web's).
	pulls := 0
	for _, c := range f.ran {
		if strings.HasPrefix(c, "cat ~/backups/") {
			pulls++
		}
	}
	if pulls != 1 {
		t.Errorf("tarball pulls = %d, want 1 (api must never reach the pull)", pulls)
	}
}

func TestRunBackupTargetsAllZeroStacks(t *testing.T) {
	// An empty stacks dir is a valid "nothing to back up": an informative
	// message, no failure marking, exit 0.
	cfg := backupCfg(t)
	f := &patternRunner{rules: []patternRule{
		{match: prefix("ls -1 'containers'"), res: ssh.Result{Stdout: "\n"}},
	}}

	var out strings.Builder
	err := runBackupTargets(context.Background(), cfg, f, "default", nil, "", true, "", &out)
	if err != nil {
		t.Fatalf("runBackupTargets = %v, want nil for zero stacks", err)
	}
	got := out.String()
	if !strings.Contains(got, "no stacks found") || !strings.Contains(got, "nothing to back up") {
		t.Errorf("output %q: want the informative zero-stacks message", got)
	}
	if strings.Contains(got, "✓") || strings.Contains(got, "✗") {
		t.Errorf("output %q: want no result lines for zero stacks", got)
	}
}

func TestRunBackupTargetsModeOverride(t *testing.T) {
	// --mode live must win over a stop-start config INCLUDING a per-stack
	// stacks.web.backup.mode override. The fake only knows the live flow: if
	// the override failed, backup.Run would dispatch stop-start and hit
	// unexpected compose commands, failing the run.
	cfg := backupCfg(t)
	cfg.Backup.Mode = config.ModeStopStart
	cfg.Stacks["web"] = config.StackConfig{Backup: &config.BackupConfig{Mode: config.ModeStopStart}}
	f := &patternRunner{rules: liveRules(gzPayload(t))}

	var out strings.Builder
	err := runBackupTargets(context.Background(), cfg, f, "default", nil, "web", false, config.ModeLive, &out)
	if err != nil {
		t.Fatalf("runBackupTargets = %v, want nil (the override must reach the library)", err)
	}
	if f.ranAny("docker compose") {
		t.Errorf("a stop-start command ran despite --mode live:\n%s", strings.Join(f.ran, "\n"))
	}
	if got := out.String(); !strings.Contains(got, "✓ web") {
		t.Errorf("output %q: want web's ✓ line", got)
	}
}
