package upgrade

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/epiclabs-cc/ctmgr/internal/config"
)

// sidecarProbeCmd is the exact sidecar-existence command of the rollback
// flow (stack "web" in stacks_dir "containers").
const sidecarProbeCmd = "[ -f 'containers/web/.ctmgr-rollback.env' ]"

// rollbackRunner wires the full successful rollback of web 1.3.0 → 1.2.3:
// the .env is at the upgraded tag (1.3.0, From), the sidecar holds the
// pre-upgrade one (1.2.3, To), and after the restore the OLD image set
// (nginx:1.2.3 + postgres:16) deploys and verifies.
func rollbackRunner() *fakeRunner {
	return newFakeRunner().
		expect(probeCmd, result(0, "compose.yml\n", "")).
		expect(sidecarProbeCmd, result(0, "", "")).
		expectOnce(catCmd, result(0, "IMG_TAG=1.3.0\n", "")). // current tag (From)
		expect(restoreCmd, result(0, "", "")).
		expect(catCmd, result(0, "IMG_TAG=1.2.3\n", "")). // restored tag (To)
		expect(pullCmd, result(0, "", "")).
		expect(upCmd, result(0, "", "")).
		expect(imagesCmd, result(0, "nginx:1.2.3\npostgres:16\n", "")).
		expect(psCmd, result(0, psJSON("nginx:1.2.3", "postgres:16"), "")).
		expect(rmCmd, result(0, "", "")) // sidecar consumed
}

// rollbackHappyOrder is the exact command sequence of the happy rollback.
var rollbackHappyOrder = []string{
	probeCmd,        // core.ComposeFile
	sidecarProbeCmd, // sidecar existence
	catCmd,          // From: current .env tag
	restoreCmd,      // cp sidecar → .env
	catCmd,          // To: restored .env tag
	pullCmd,         // shared deploy/verify core
	upCmd,
	imagesCmd,
	psCmd,
	rmCmd, // sidecar consumed
}

func TestRollbackHappyPath(t *testing.T) {
	f := rollbackRunner()
	res := Rollback(context.Background(), f, testCfg(), "web")

	if res.State != StateOK {
		t.Fatalf("State = %v, want ok (Detail: %s)", res.State, res.Detail)
	}
	if res.From != "1.3.0" || res.To != "1.2.3" {
		t.Errorf("From/To = %q/%q, want 1.3.0/1.2.3", res.From, res.To)
	}
	if !strings.Contains(res.Detail, "rolled back web: 1.3.0 → 1.2.3") {
		t.Errorf("Detail %q missing the rollback summary", res.Detail)
	}
	if !reflect.DeepEqual(f.ran, rollbackHappyOrder) {
		t.Errorf("command sequence mismatch:\n got %v\nwant %v", f.ran, rollbackHappyOrder)
	}
	// The sidecar is consumed: the rm is the LAST command.
	if f.ran[len(f.ran)-1] != rmCmd {
		t.Errorf("last command = %q, want the sidecar rm", f.ran[len(f.ran)-1])
	}
}

func TestRollbackMissingSidecar(t *testing.T) {
	f := newFakeRunner().
		expect(probeCmd, result(0, "compose.yml\n", "")).
		expect(sidecarProbeCmd, result(1, "", ""))

	res := Rollback(context.Background(), f, testCfg(), "web")
	if res.State != StateError {
		t.Fatalf("State = %v, want error", res.State)
	}
	want := "no rollback point for web (containers/web/.ctmgr-rollback.env does not exist); only the most recent upgrade is restorable"
	if !strings.Contains(res.Detail, want) {
		t.Errorf("Detail %q missing the actionable no-rollback-point message", res.Detail)
	}
	// Zero further commands after the missing sidecar.
	if want := []string{probeCmd, sidecarProbeCmd}; !reflect.DeepEqual(f.ran, want) {
		t.Errorf("ran = %v, want %v", f.ran, want)
	}
}

func TestRollbackSidecarProbeTransportFailure(t *testing.T) {
	// The probe itself failing (transport) is an error with the sidecar
	// ASSUMED kept: nothing else runs, and the cause is surfaced.
	f := newFakeRunner().
		expect(probeCmd, result(0, "compose.yml\n", ""))
	f.errs[sidecarProbeCmd] = errors.New("ssh: connection refused")

	res := Rollback(context.Background(), f, testCfg(), "web")
	if res.State != StateError {
		t.Fatalf("State = %v, want error", res.State)
	}
	for _, want := range []string{
		"no rollback point for web",
		"checking containers/web/.ctmgr-rollback.env failed",
		"remote error: ssh: connection refused",
	} {
		if !strings.Contains(res.Detail, want) {
			t.Errorf("Detail %q missing %q", res.Detail, want)
		}
	}
	if want := []string{probeCmd, sidecarProbeCmd}; !reflect.DeepEqual(f.ran, want) {
		t.Errorf("ran = %v, want %v", f.ran, want)
	}
}

func TestRollbackRestoreFailureKeepsSidecar(t *testing.T) {
	f := rollbackRunner().expect(restoreCmd, result(1, "", "cp: permission denied"))

	res := Rollback(context.Background(), f, testCfg(), "web")
	if res.State != StateError {
		t.Fatalf("State = %v, want error", res.State)
	}
	for _, want := range []string{
		"could not restore .env from the sidecar",
		"sidecar kept at containers/web/.ctmgr-rollback.env",
		"cp: permission denied",
	} {
		if !strings.Contains(res.Detail, want) {
			t.Errorf("Detail %q missing %q", res.Detail, want)
		}
	}
	// Sidecar kept: no rm, and the flow stops at the failed restore.
	if want := []string{probeCmd, sidecarProbeCmd, catCmd, restoreCmd}; !reflect.DeepEqual(f.ran, want) {
		t.Errorf("ran = %v, want the flow to stop at the failed restore", f.ran)
	}
}

func TestRollbackPullFailureKeepsSidecar(t *testing.T) {
	f := rollbackRunner().expect(pullCmd, result(1, "", "manifest for nginx:1.2.3 not found"))

	res := Rollback(context.Background(), f, testCfg(), "web")
	if res.State != StateError {
		t.Fatalf("State = %v, want error", res.State)
	}
	want := "rollback pull failed; .env restored to 1.2.3; sidecar kept — re-run 'ctmgr rollback web'"
	if !strings.Contains(res.Detail, want) {
		t.Errorf("Detail %q missing the exact pull-failure guidance", res.Detail)
	}
	if !strings.Contains(res.Detail, "manifest for nginx:1.2.3 not found") {
		t.Errorf("Detail %q missing the remote cause", res.Detail)
	}
	// No `up -d` after a failed pull, and the sidecar is kept (no rm).
	for _, cmd := range f.ran {
		if strings.Contains(cmd, "up -d") {
			t.Errorf("command %q ran after a failed pull", cmd)
		}
		if cmd == rmCmd {
			t.Errorf("the sidecar rm ran on a pull failure (sidecar must be kept)")
		}
	}
	wantTail := []string{restoreCmd, catCmd, pullCmd}
	if gotTail := f.ran[len(f.ran)-3:]; !reflect.DeepEqual(gotTail, wantTail) {
		t.Errorf("command tail = %v, want %v", gotTail, wantTail)
	}
}

func TestRollbackDeployFailureKeepsSidecar(t *testing.T) {
	f := rollbackRunner().expect(upCmd, result(1, "", "container exited"))

	res := Rollback(context.Background(), f, testCfg(), "web")
	if res.State != StateError {
		t.Fatalf("State = %v, want error", res.State)
	}
	want := "rollback deploy failed; .env is at 1.2.3; sidecar kept — re-run 'ctmgr rollback web'"
	if !strings.Contains(res.Detail, want) {
		t.Errorf("Detail %q missing the exact deploy-failure guidance", res.Detail)
	}
	for _, cmd := range f.ran {
		if cmd == rmCmd {
			t.Errorf("the sidecar rm ran on a deploy failure (sidecar must be kept)")
		}
	}
	wantTail := []string{pullCmd, upCmd}
	if gotTail := f.ran[len(f.ran)-2:]; !reflect.DeepEqual(gotTail, wantTail) {
		t.Errorf("command tail = %v, want %v", gotTail, wantTail)
	}
}

func TestRollbackVerifyFailureKeepsSidecar(t *testing.T) {
	// Nothing is running after the deploy: the superset check fails loudly,
	// the state is uncertain, and the sidecar survives for a re-run.
	f := rollbackRunner().expect(psCmd, result(0, "[]", ""))

	res := Rollback(context.Background(), f, testCfg(), "web")
	if res.State != StateError {
		t.Fatalf("State = %v, want error", res.State)
	}
	for _, want := range []string{
		"rollback not verified — stack state uncertain; sidecar kept; re-run 'ctmgr rollback web'",
		"cause: image(s) in the compose file but not running: nginx:1.2.3, postgres:16",
		"sidecar kept at containers/web/.ctmgr-rollback.env",
	} {
		if !strings.Contains(res.Detail, want) {
			t.Errorf("Detail %q missing %q", res.Detail, want)
		}
	}
	for _, cmd := range f.ran {
		if cmd == rmCmd {
			t.Errorf("the sidecar rm ran on a verification failure (sidecar must be kept)")
		}
	}
	wantTail := []string{imagesCmd, psCmd}
	if gotTail := f.ran[len(f.ran)-2:]; !reflect.DeepEqual(gotTail, wantTail) {
		t.Errorf("command tail = %v, want %v", gotTail, wantTail)
	}
}

func TestRollbackFallbackHeuristic(t *testing.T) {
	// config --images unavailable (old compose): the suffix heuristic
	// verifies against the running set and the rollback still succeeds.
	f := rollbackRunner().
		expect(imagesCmd, result(1, "", "unknown flag: --images"))

	res := Rollback(context.Background(), f, testCfg(), "web")
	if res.State != StateOK {
		t.Fatalf("State = %v, want ok (Detail: %s)", res.State, res.Detail)
	}
	if !strings.Contains(res.Detail, "verification used the running-image tag heuristic") {
		t.Errorf("Detail %q missing the fallback note", res.Detail)
	}
	if res.Affected != nil || res.Untouched != nil {
		t.Errorf("Affected/Untouched = %v/%v, want nil for a rollback", res.Affected, res.Untouched)
	}
}

func TestRollbackFallbackHeuristicFails(t *testing.T) {
	f := rollbackRunner().
		expect(imagesCmd, result(1, "", "unknown flag: --images")).
		expect(psCmd, result(0, psJSON("nginx:1.3.0"), ""))

	res := Rollback(context.Background(), f, testCfg(), "web")
	if res.State != StateError {
		t.Fatalf("State = %v, want error", res.State)
	}
	if !strings.Contains(res.Detail, "no running image ends in :1.2.3") {
		t.Errorf("Detail %q missing the fallback failure cause", res.Detail)
	}
	for _, cmd := range f.ran {
		if cmd == rmCmd {
			t.Errorf("the sidecar rm ran on a verification failure")
		}
	}
}

func TestRollbackRestoredEnvHasNoIMGTag(t *testing.T) {
	// The sidecar holds no IMG_TAG (it is a full .env copy; anything could
	// be in it): loud error, sidecar kept, no deploy.
	f := newFakeRunner().
		expect(probeCmd, result(0, "compose.yml\n", "")).
		expect(sidecarProbeCmd, result(0, "", "")).
		expectOnce(catCmd, result(0, "IMG_TAG=1.3.0\n", "")).
		expect(restoreCmd, result(0, "", "")).
		expect(catCmd, result(0, "OTHER=x\n", ""))

	res := Rollback(context.Background(), f, testCfg(), "web")
	if res.State != StateError {
		t.Fatalf("State = %v, want error", res.State)
	}
	if !strings.Contains(res.Detail, "restored .env has no IMG_TAG; sidecar kept at containers/web/.ctmgr-rollback.env") {
		t.Errorf("Detail %q missing the no-IMG_TAG error", res.Detail)
	}
	want := []string{probeCmd, sidecarProbeCmd, catCmd, restoreCmd, catCmd}
	if !reflect.DeepEqual(f.ran, want) {
		t.Errorf("ran = %v, want %v (no deploy after a bad restore)", f.ran, want)
	}
}

func TestRollbackCurrentTagNotConfigured(t *testing.T) {
	// The pre-rollback .env has no IMG_TAG (e.g. the upgrade left it that
	// way): From is empty with a Detail note, and the rollback proceeds.
	f := newFakeRunner().
		expect(probeCmd, result(0, "compose.yml\n", "")).
		expect(sidecarProbeCmd, result(0, "", "")).
		expectOnce(catCmd, result(0, "OTHER=x\n", "")).
		expect(restoreCmd, result(0, "", "")).
		expect(catCmd, result(0, "IMG_TAG=1.2.3\n", "")).
		expect(pullCmd, result(0, "", "")).
		expect(upCmd, result(0, "", "")).
		expect(imagesCmd, result(0, "nginx:1.2.3\npostgres:16\n", "")).
		expect(psCmd, result(0, psJSON("nginx:1.2.3", "postgres:16"), "")).
		expect(rmCmd, result(0, "", ""))

	res := Rollback(context.Background(), f, testCfg(), "web")
	if res.State != StateOK {
		t.Fatalf("State = %v, want ok (Detail: %s)", res.State, res.Detail)
	}
	if res.From != "" || res.To != "1.2.3" {
		t.Errorf("From/To = %q/%q, want \"\"/1.2.3", res.From, res.To)
	}
	for _, want := range []string{
		"has no IMG_TAG; the pre-rollback tag is unknown",
		"rolled back web:  → 1.2.3",
	} {
		if !strings.Contains(res.Detail, want) {
			t.Errorf("Detail %q missing %q", res.Detail, want)
		}
	}
}

func TestRollbackSidecarRemovalFailureIsAWarning(t *testing.T) {
	// The rollback verified; a failed rm cannot undo it, so it downgrades
	// to a loud warning instead of a failure.
	f := rollbackRunner().expect(rmCmd, result(1, "", "rm: permission denied"))

	res := Rollback(context.Background(), f, testCfg(), "web")
	if res.State != StateOK {
		t.Fatalf("State = %v, want ok (Detail: %s)", res.State, res.Detail)
	}
	for _, want := range []string{
		"WARNING: removing the rollback sidecar FAILED",
		"rolled back web: 1.3.0 → 1.2.3",
	} {
		if !strings.Contains(res.Detail, want) {
			t.Errorf("Detail %q missing %q", res.Detail, want)
		}
	}
}

func TestRollbackBadStackNameRunsZeroCommands(t *testing.T) {
	for _, stack := range []string{"web; rm -rf /", ".", ".."} {
		f := newFakeRunner()
		res := Rollback(context.Background(), f, testCfg(), stack)
		if res.State != StateError {
			t.Errorf("stack %q: State = %v, want error", stack, res.State)
		}
		if !strings.Contains(res.Detail, `invalid stack name "`) {
			t.Errorf("stack %q: Detail %q does not call out the invalid stack name", stack, res.Detail)
		}
		if len(f.ran) != 0 {
			t.Errorf("stack %q: ran %v, want zero commands", stack, f.ran)
		}
	}
}

func TestRollbackEmptyStacksDirRunsZeroCommands(t *testing.T) {
	f := newFakeRunner()
	res := Rollback(context.Background(), f, config.Config{}, "web")
	if res.State != StateError || len(f.ran) != 0 {
		t.Errorf("got State=%v ran=%v, want error with zero commands", res.State, f.ran)
	}
}

func TestRollbackNoComposeFile(t *testing.T) {
	f := newFakeRunner().expect(probeCmd, result(0, "", ""))
	res := Rollback(context.Background(), f, testCfg(), "web")
	if res.State != StateError {
		t.Fatalf("State = %v, want error", res.State)
	}
	if !strings.Contains(res.Detail, "no compose.yml or docker-compose.yml") {
		t.Errorf("Detail %q missing the not-a-stack message", res.Detail)
	}
	if !reflect.DeepEqual(f.ran, []string{probeCmd}) {
		t.Errorf("ran = %v, want %v", f.ran, []string{probeCmd})
	}
}

func TestRollbackFromReadFailureStopsBeforeRestore(t *testing.T) {
	// Reading the CURRENT .env fails (transport): abort BEFORE the restore,
	// sidecar kept.
	f := rollbackRunner()
	f.errs[catCmd] = errors.New("ssh: reset connection")

	res := Rollback(context.Background(), f, testCfg(), "web")
	if res.State != StateError {
		t.Fatalf("State = %v, want error", res.State)
	}
	want := []string{probeCmd, sidecarProbeCmd, catCmd}
	if !reflect.DeepEqual(f.ran, want) {
		t.Errorf("ran = %v, want %v", f.ran, want)
	}
	for _, cmd := range f.ran {
		if cmd == restoreCmd || cmd == rmCmd {
			t.Errorf("command %q must not run when the pre-restore read fails", cmd)
		}
	}
}
