//go:build integration

package itests

import (
	"bytes"
	"context"
	"errors"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// TestHostCheckAllGreen runs the REAL ctmgr binary against the fixture host:
// `ctmgr host check` must exit 0 with all five probes ✓. The fixture image
// deliberately ships everything a green check needs: root over SSH with the
// throwaway pubkey, docker CLI + compose plugin (operating the dind daemon),
// the mounted stacks dir, and tar (ADR-0008).
func TestHostCheckAllGreen(t *testing.T) {
	fx := suite(t)

	out, _, code := fx.runBinary(t, "host", "check")
	if code != 0 {
		t.Fatalf("ctmgr host check exit = %d, want 0\nstdout:\n%s", code, out)
	}
	for _, want := range []string{
		"✓ whoami",
		"✓ docker CLI",
		"✓ docker compose",
		"✓ stacks dir",
		"✓ tar",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("host check output lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "✗") {
		t.Errorf("host check reported a failed probe:\n%s", out)
	}
}

// TestStatusRealStack is the end-to-end status path over the SSH layer: a
// real stack is deployed on the fixture's dind engine and reported by the
// REAL ctmgr binary (web OK with 1.0); then the configured IMG_TAG is
// rewritten to 2.0 while 1.0 keeps running and status must report DRIFT
// (informational: exit code 0 per ADR-0003).
func TestStatusRealStack(t *testing.T) {
	fx := suite(t)

	// A real stack under the mounted stacks dir: image :1.0 from the
	// suite-seeded insecure registry (kept running by a long sleep — the
	// alpine entrypoint would exit immediately otherwise), deployed through
	// the SSH layer exactly the way a user's own tooling would.
	deployWebStack(t, fx, "1.0")

	// status: web must report OK with 1.0 configured and running. The very
	// first invocation may race the container's visible start, hence retry.
	out, code := fx.statusRetry(t, 5)
	if code != 0 {
		t.Fatalf("ctmgr status exit = %d, want 0\nstdout:\n%s", code, out)
	}
	assertRow(t, out, "web", "1.0", "OK")
	if strings.Contains(out, "DRIFT") || strings.Contains(out, "✗") {
		t.Errorf("status after deploy shows drift or failure:\n%s", out)
	}

	// Drift: IMG_TAG now says 2.0 while 1.0 is still running (the .env is
	// rewritten directly on the stacks mount; the running container keeps
	// the image it was created with). Status never auto-corrects, drift is
	// informational (exit 0), and the row must show the configured 2.0
	// against the running 1.0.
	writeStackFile(t, fx, ".env", "IMG_TAG=2.0\n")
	out, code = fx.statusRetry(t, 2)
	if code != 0 {
		t.Fatalf("ctmgr status (drift) exit = %d, want 0 (drift is informational)\nstdout:\n%s", code, out)
	}
	assertRow(t, out, "web", "2.0", "DRIFT")
	if !strings.Contains(out, "1.0") {
		t.Errorf("drift row lost the running tag 1.0:\n%s", out)
	}
	if !strings.Contains(out, "no running image ends in :2.0") {
		t.Errorf("drift detail missing:\n%s", out)
	}
}

// statusRetry runs `ctmgr status` until it exits 0 with the web row present,
// retrying briefly to absorb the moment between `up -d` returning and the
// container showing up in compose ps. The final outcome is returned as-is.
func (f *fixture) statusRetry(t *testing.T, attempts int) (out string, code int) {
	t.Helper()
	for i := 0; i < attempts; i++ {
		out, _, code = f.runBinary(t, "status")
		if code == 0 && strings.Contains(out, "web") {
			return out, code
		}
		if i < attempts-1 {
			t.Logf("status attempt %d did not show web (exit %d), retrying: %s", i+1, code, out)
			time.Sleep(2 * time.Second)
		}
	}
	return out, code
}

// assertRow checks the status table has a row for stack with the configured
// tag and the state, wherever the columns land.
func assertRow(t *testing.T, out, stack, configured, state string) {
	t.Helper()
	for _, line := range strings.Split(out, "\n") {
		if !strings.HasPrefix(line, stack+" ") {
			continue
		}
		for _, cell := range strings.Fields(line) {
			if cell == configured {
				if strings.Contains(line, state) {
					return
				}
				t.Errorf("row %q lacks state %q\nfull output:\n%s", line, state, out)
				return
			}
		}
	}
	t.Errorf("no status row starting with %q (%s=%s) in output:\n%s", stack, configured, state, out)
}

// runBinary runs the built ctmgr binary with --config pointed at the fixture
// config, returning stdout, stderr, and the process exit code. A binary that
// cannot be executed at all fails the test; a real non-zero exit (cobra
// mapped ExitError or otherwise) is returned for the caller to assert.
func (f *fixture) runBinary(t *testing.T, args ...string) (stdout, stderr string, code int) {
	t.Helper()
	return f.runBinaryConfig(t, f.cfgPath, args...)
}

// runBinaryConfig is runBinary with an explicit config path: the fixture
// config, or a per-test derivative carrying stack overrides (see
// stackBackupOverrideConfig in e2e_test.go).
func (f *fixture) runBinaryConfig(t *testing.T, cfgPath string, args ...string) (stdout, stderr string, code int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	full := append([]string{"--config", cfgPath}, args...)
	cmd := exec.CommandContext(ctx, f.binPath, full...)
	var so, se bytes.Buffer
	cmd.Stdout, cmd.Stderr = &so, &se
	err := cmd.Run()
	if err != nil {
		var ee *exec.ExitError
		if !errors.As(err, &ee) {
			t.Fatalf("running %s: %v", f.binPath, err)
		}
		code = ee.ExitCode()
	}
	return so.String(), se.String(), code
}
