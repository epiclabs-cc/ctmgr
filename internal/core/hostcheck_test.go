package core

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/epiclabs-cc/ctmgr/internal/config"
	"github.com/epiclabs-cc/ctmgr/internal/ssh"
)

// fakeRunner is the canned Runner used across core unit tests (ADR-0008).
// Results are matched by exact command string; unexpected commands fail the
// test. It records every command in order.
type fakeRunner struct {
	results map[string]ssh.Result
	errs    map[string]error
	ran     []string
}

func newFakeRunner() *fakeRunner {
	return &fakeRunner{
		results: map[string]ssh.Result{},
		errs:    map[string]error{},
	}
}

func (f *fakeRunner) expect(cmd string, res ssh.Result) *fakeRunner {
	f.results[cmd] = res
	return f
}

func (f *fakeRunner) expectErr(cmd string, err error) *fakeRunner {
	f.errs[cmd] = err
	return f
}

func (f *fakeRunner) Run(_ context.Context, cmd string) (ssh.Result, error) {
	f.ran = append(f.ran, cmd)
	if err, ok := f.errs[cmd]; ok {
		return ssh.Result{}, err
	}
	if res, ok := f.results[cmd]; ok {
		return res, nil
	}
	return ssh.Result{}, errors.New("fakeRunner: unexpected command: " + cmd)
}

// Stream is part of ssh.Runner since M3. These tests exercise Run-based
// probes only; a Stream call here means a code path reached for the wrong
// seam (tarball pulls must be asserted deliberately), so it fails the test
// loudly.
func (f *fakeRunner) Stream(_ context.Context, cmd string, _ io.Writer) (ssh.Result, error) {
	f.ran = append(f.ran, cmd)
	return ssh.Result{}, errors.New("fakeRunner: unexpected Stream call: " + cmd)
}

func testCfg() config.Config {
	return config.Config{
		Host:      config.HostConfig{Address: "host.example.com", User: "ctmgr", Key: "/k", KnownHosts: "/kh"},
		StacksDir: "containers",
	}
}

func result(exit int, stdout, stderr string) ssh.Result {
	return ssh.Result{Stdout: stdout, Stderr: stderr, ExitCode: exit}
}

func allPass(f *fakeRunner) *fakeRunner {
	return f.
		expect("whoami", result(0, "ctmgr\n", "")).
		expect("command -v docker", result(0, "/usr/bin/docker\n", "")).
		expect("docker compose version", result(0, "Docker Compose version v2.29.1\n", "")).
		expect("[ -d 'containers' ]", result(0, "", "")).
		expect("command -v tar", result(0, "/usr/bin/tar\n", ""))
}

func runChecks(t *testing.T, f *fakeRunner) []CheckResult {
	t.Helper()
	return HostCheck(context.Background(), f, testCfg())
}

func findCheck(t *testing.T, checks []CheckResult, name string) CheckResult {
	t.Helper()
	for _, c := range checks {
		if c.Name == name {
			return c
		}
	}
	t.Fatalf("no check named %q in %+v", name, checks)
	return CheckResult{}
}

func TestHostCheckAllPass(t *testing.T) {
	f := allPass(newFakeRunner())
	checks := runChecks(t, f)

	if len(checks) != 5 {
		t.Fatalf("got %d checks, want 5", len(checks))
	}
	for _, c := range checks {
		if !c.OK {
			t.Errorf("check %q: OK=false, detail=%q", c.Name, c.Detail)
		}
		if c.Warn {
			t.Errorf("check %q: Warn=true on an all-pass run", c.Name)
		}
	}
	if got := ExitCode(checks); got != 0 {
		t.Errorf("ExitCode = %d, want 0", got)
	}

	// Order and arguments as expected.
	want := []string{"whoami", "command -v docker", "docker compose version", "[ -d 'containers' ]", "command -v tar"}
	if len(f.ran) != len(want) {
		t.Fatalf("ran %v, want %v", f.ran, want)
	}
	for i, cmd := range want {
		if f.ran[i] != cmd {
			t.Errorf("command %d = %q, want %q", i, f.ran[i], cmd)
		}
	}
}

func TestHostCheckUserMismatch(t *testing.T) {
	f := allPass(newFakeRunner()).expect("whoami", result(0, "root\n", ""))
	checks := runChecks(t, f)

	c := findCheck(t, checks, "whoami")
	if c.OK {
		t.Error("whoami OK=true on user mismatch, want false")
	}
	if !strings.Contains(c.Detail, "connected as \"root\"") || !strings.Contains(c.Detail, "config expects \"ctmgr\"") {
		t.Errorf("Detail = %q, want both sides of the mismatch", c.Detail)
	}
	if got := ExitCode(checks); got != 1 {
		t.Errorf("ExitCode = %d, want 1", got)
	}
}

func TestHostCheckTransportErrorOnWhoami(t *testing.T) {
	f := allPass(newFakeRunner()).expectErr("whoami", errors.New("connection reset"))
	checks := runChecks(t, f)

	c := findCheck(t, checks, "whoami")
	if c.OK {
		t.Error("whoami OK=true on transport error, want false")
	}
	if !strings.Contains(c.Detail, "connection reset") {
		t.Errorf("Detail = %q, want the underlying error", c.Detail)
	}
	if got := ExitCode(checks); got != 1 {
		t.Errorf("ExitCode = %d, want 1", got)
	}
}

func TestHostCheckWhoamiNonZeroExit(t *testing.T) {
	// A missing whoami (or missing shell) reports a non-zero exit, sometimes
	// still printing something on stdout. The check must FAIL on the exit
	// code — never compare the stdout against the configured user (review L1).
	f := allPass(newFakeRunner()).expect("whoami", result(127, "root\n", "sh: whoami: command not found"))
	checks := runChecks(t, f)

	c := findCheck(t, checks, "whoami")
	if c.OK {
		t.Error("whoami OK=true on exit 127 with stdout, want false")
	}
	if !strings.Contains(c.Detail, "whoami") || !strings.Contains(c.Detail, "exit code 127") {
		t.Errorf("Detail = %q, want the command and its exit code", c.Detail)
	}
	if !strings.Contains(c.Detail, "command not found") {
		t.Errorf("Detail = %q, want the remote stderr tail", c.Detail)
	}
	if got := ExitCode(checks); got != 1 {
		t.Errorf("ExitCode = %d, want 1", got)
	}
}

func TestHostCheckDockerCLIMissing(t *testing.T) {
	f := allPass(newFakeRunner()).expect("command -v docker", result(1, "", ""))
	checks := runChecks(t, f)

	c := findCheck(t, checks, "docker CLI")
	if c.OK {
		t.Error("docker CLI OK=true when missing, want false")
	}
	if want := "docker CLI not found on the remote host; install Docker"; !strings.Contains(c.Detail, want) {
		t.Errorf("Detail = %q, want %q", c.Detail, want)
	}
	if got := ExitCode(checks); got != 1 {
		t.Errorf("ExitCode = %d, want 1", got)
	}
}

func TestHostCheckComposePluginMissing(t *testing.T) {
	f := allPass(newFakeRunner()).expect("docker compose version", result(1, "", ""))
	checks := runChecks(t, f)

	c := findCheck(t, checks, "docker compose")
	if c.OK {
		t.Error("docker compose OK=true when missing, want false")
	}
	if want := "docker compose plugin not found; install the compose plugin"; !strings.Contains(c.Detail, want) {
		t.Errorf("Detail = %q, want %q", c.Detail, want)
	}
	if got := ExitCode(checks); got != 1 {
		t.Errorf("ExitCode = %d, want 1", got)
	}
}

func TestHostCheckComposeFailsLooseOnStderr(t *testing.T) {
	// A broken plugin emits garbage on stderr and a non-zero exit; the check
	// must fail on the exit code, never on version text parsing.
	f := allPass(newFakeRunner()).
		expect("docker compose version", result(127, "", "docker: 'compose' is not a docker command"))
	checks := runChecks(t, f)

	c := findCheck(t, checks, "docker compose")
	if c.OK {
		t.Error("docker compose OK=true on exit 127, want false")
	}
	if !strings.Contains(c.Detail, "stderr") {
		t.Errorf("Detail = %q, want the remote stderr appended", c.Detail)
	}
}

func TestHostCheckStacksDirWarn(t *testing.T) {
	f := allPass(newFakeRunner()).expect("[ -d 'containers' ]", result(1, "", ""))
	checks := runChecks(t, f)

	c := findCheck(t, checks, "stacks dir")
	if c.OK {
		t.Error("stacks dir OK=true when missing, want false")
	}
	if !c.Warn {
		t.Error("stacks dir Warn=false, want true (non-fatal)")
	}
	want := "stacks dir containers not found (stack discovery needs it)"
	if c.Detail != want {
		t.Errorf("Detail = %q, want %q", c.Detail, want)
	}
	// The warn path must NOT affect the exit code.
	if got := ExitCode(checks); got != 0 {
		t.Errorf("ExitCode = %d, want 0 (warn-only)", got)
	}
}

func TestHostCheckTarMissingIsWarnOnly(t *testing.T) {
	// tar is a warning, not a failure: status/onboard pass without it, only
	// backup needs it — and the warn path must not touch the exit code.
	f := allPass(newFakeRunner()).expect("command -v tar", result(1, "", ""))
	checks := runChecks(t, f)

	c := findCheck(t, checks, "tar")
	if c.OK {
		t.Error("tar OK=true when missing, want false")
	}
	if !c.Warn {
		t.Error("tar Warn=false, want true (non-fatal)")
	}
	if want := "tar not found on the remote host; backups need it"; c.Detail != want {
		t.Errorf("Detail = %q, want %q", c.Detail, want)
	}
	// The warn path must NOT affect the exit code.
	if got := ExitCode(checks); got != 0 {
		t.Errorf("ExitCode = %d, want 0 (warn-only)", got)
	}
}

func TestHostCheckCustomStacksDir(t *testing.T) {
	f := allPass(newFakeRunner()).
		expect("[ -d 'services' ]", result(1, "", "")).
		expect("[ -d 'containers' ]", result(1, "", "")) // must NOT be used
	cfg := testCfg()
	cfg.StacksDir = "services"
	checks := HostCheck(context.Background(), f, cfg)

	c := findCheck(t, checks, "stacks dir")
	if c.Detail != "stacks dir services not found (stack discovery needs it)" {
		t.Errorf("Detail = %q, want the custom dir named", c.Detail)
	}
}

func TestHostCheckQuotesStacksDir(t *testing.T) {
	// HostCheck must never interpolate stacks_dir raw into the remote
	// command (CWE-78): the argument must arrive single-quoted, whatever the
	// value (config validation allowlists it, but HostCheck defends itself).
	f := allPass(newFakeRunner())
	cfg := testCfg()
	cfg.StacksDir = "my stacks" // would be rejected by config; HostCheck is tested in isolation
	f.expect("[ -d 'my stacks' ]", result(0, "", ""))
	checks := HostCheck(context.Background(), f, cfg)

	c := findCheck(t, checks, "stacks dir")
	if !c.OK {
		t.Errorf("stacks dir OK=false, detail=%q", c.Detail)
	}
	// The stacks-dir probe stays the 4th command; the tar probe runs after
	// it, so find the dir command in the log rather than assuming last.
	if got := f.ran[3]; got != "[ -d 'my stacks' ]" {
		t.Errorf("command 4 = %q, want the quoted argument", got)
	}
}

func TestHostCheckQuotesStacksDirWithSingleQuote(t *testing.T) {
	// An embedded single quote must be escaped, not just wrapped: the
	// quoted-in form must reach the runner byte-for-byte.
	f := allPass(newFakeRunner())
	cfg := testCfg()
	cfg.StacksDir = `a'b$(evil)` // bypasses config validation on purpose
	want := `[ -d 'a'\''b$(evil)' ]`
	f.expect(want, result(0, "", ""))
	checks := HostCheck(context.Background(), f, cfg)

	c := findCheck(t, checks, "stacks dir")
	if !c.OK {
		t.Errorf("stacks dir OK=false, detail=%q", c.Detail)
	}
	if got := f.ran[3]; got != want {
		t.Errorf("command 4 = %q, want %q", got, want)
	}
}

func TestExitCode(t *testing.T) {
	tests := []struct {
		name   string
		checks []CheckResult
		want   int
	}{
		{"empty", nil, 0},
		{"all ok", []CheckResult{{OK: true}}, 0},
		{"warn only", []CheckResult{{OK: true}, {Warn: true, Detail: "warn"}}, 0},
		{"one failure", []CheckResult{{OK: true}, {Detail: "bad"}}, 1},
		{"warn and failure", []CheckResult{{Warn: true}, {Detail: "bad"}}, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ExitCode(tt.checks); got != tt.want {
				t.Errorf("ExitCode = %d, want %d", got, tt.want)
			}
		})
	}
}
