package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/epiclabs-cc/ctmgr/internal/config"
	"github.com/epiclabs-cc/ctmgr/internal/ssh"
)

// fakeRunner is a minimal canned ssh.Runner for cmd-layer tests: results are
// matched by exact command string; unexpected commands error. It records
// every command in order (same seam the core tests fake, ADR-0008).
type fakeRunner struct {
	results map[string]ssh.Result
	ran     []string
}

func (f *fakeRunner) Run(_ context.Context, cmd string) (ssh.Result, error) {
	f.ran = append(f.ran, cmd)
	res, ok := f.results[cmd]
	if !ok {
		return ssh.Result{}, fmt.Errorf("fakeRunner: unexpected command: %s", cmd)
	}
	return res, nil
}

// Stream is part of ssh.Runner since M3; the host-check command never
// streams, so any Stream call here is a bug and fails the test loudly.
func (f *fakeRunner) Stream(_ context.Context, cmd string, _ io.Writer) (ssh.Result, error) {
	f.ran = append(f.ran, cmd)
	return ssh.Result{}, fmt.Errorf("fakeRunner: unexpected Stream call: %s", cmd)
}

func fakeCfg() config.Config {
	return config.Config{
		Host:      config.HostConfig{Address: "host.example.com", User: "ctmgr", Key: "/k", KnownHosts: "/kh"},
		StacksDir: "containers",
	}
}

func allPass() map[string]ssh.Result {
	return map[string]ssh.Result{
		"whoami":                 {Stdout: "ctmgr\n", ExitCode: 0},
		"command -v docker":      {Stdout: "/usr/bin/docker\n", ExitCode: 0},
		"docker compose version": {Stdout: "Docker Compose version v2.29.1\n", ExitCode: 0},
		"[ -d 'containers' ]":    {ExitCode: 0},
		"command -v tar":         {Stdout: "/usr/bin/tar\n", ExitCode: 0},
	}
}

func TestRunChecksAllPass(t *testing.T) {
	f := &fakeRunner{results: allPass()}
	var out strings.Builder
	err := runChecks(context.Background(), fakeCfg(), f, &out)

	if err != nil {
		t.Fatalf("runChecks = %v, want nil on an all-pass run", err)
	}
	for _, line := range []string{"✓ whoami", "✓ docker CLI", "✓ docker compose", "✓ stacks dir", "✓ tar"} {
		if !strings.Contains(out.String(), line) {
			t.Errorf("output %q: missing %q", out.String(), line)
		}
	}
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

func TestRunChecksFailureMapsToExitError(t *testing.T) {
	// A failing probe must surface as ExitError{1} (never os.Exit) with the
	// ✓/✗ lines on the captured writer.
	f := &fakeRunner{results: allPass()}
	f.results["docker compose version"] = ssh.Result{ExitCode: 127, Stderr: "docker: 'compose' is not a docker command"}
	var out strings.Builder
	err := runChecks(context.Background(), fakeCfg(), f, &out)

	var ee ExitError
	if !errors.As(err, &ee) {
		t.Fatalf("runChecks = %v (%T), want ExitError", err, err)
	}
	if ee.Code != 1 {
		t.Errorf("ExitError.Code = %d, want 1", ee.Code)
	}
	if ee.Error() != "exit status 1" {
		t.Errorf("ExitError.Error() = %q, want %q", ee.Error(), "exit status 1")
	}
	if !strings.Contains(out.String(), "✓ whoami") {
		t.Errorf("output %q: missing the passing whoami line", out.String())
	}
	if !strings.Contains(out.String(), "✗ docker compose") || !strings.Contains(out.String(), "not a docker command") {
		t.Errorf("output %q: missing the failing compose line with its detail", out.String())
	}
}

func TestRunChecksWarnDoesNotFail(t *testing.T) {
	// The stacks-dir finding is a warning: printed with ✗ but must NOT map to
	// a non-zero exit.
	f := &fakeRunner{results: allPass()}
	f.results["[ -d 'containers' ]"] = ssh.Result{ExitCode: 1}
	var out strings.Builder
	err := runChecks(context.Background(), fakeCfg(), f, &out)

	if err != nil {
		t.Fatalf("runChecks = %v, want nil (warn-only)", err)
	}
	if !strings.Contains(out.String(), "✗ stacks dir") {
		t.Errorf("output %q: missing the stacks-dir warning line", out.String())
	}
}

func TestRunChecksTarWarnDoesNotFail(t *testing.T) {
	// The tar finding is a warning too: printed with ✗ but must NOT map to a
	// non-zero exit.
	f := &fakeRunner{results: allPass()}
	f.results["command -v tar"] = ssh.Result{ExitCode: 1}
	var out strings.Builder
	err := runChecks(context.Background(), fakeCfg(), f, &out)

	if err != nil {
		t.Fatalf("runChecks = %v, want nil (warn-only)", err)
	}
	if !strings.Contains(out.String(), "✗ tar") || !strings.Contains(out.String(), "backups need it") {
		t.Errorf("output %q: missing the tar warning line", out.String())
	}
}
