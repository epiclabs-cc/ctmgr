package upgrade

import (
	"context"
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"

	"github.com/epiclabs-cc/ctmgr/internal/config"
	"github.com/epiclabs-cc/ctmgr/internal/ssh"
)

// fakeRunner is the canned Runner for upgrade tests, matching the core and
// backup packages' pattern (ADR-0008): results are matched by exact command
// string, unexpected commands fail the test, and every command is recorded
// in order so callers can assert the full sequence.
//
// Some commands legitimately run twice per upgrade with different outcomes
// (docker compose config --images before/after the rewrite); the drift
// advisory's status probe (ps -a) and the final verification (ps) are
// separate commands. expectOnce queues a one-shot result consumed by the
// FIRST matching call; later calls fall through to the static results.
type fakeRunner struct {
	results map[string]ssh.Result
	once    map[string][]ssh.Result
	errs    map[string]error
	ran     []string
}

func newFakeRunner() *fakeRunner {
	return &fakeRunner{
		results: map[string]ssh.Result{},
		once:    map[string][]ssh.Result{},
		errs:    map[string]error{},
	}
}

func (f *fakeRunner) expect(cmd string, res ssh.Result) *fakeRunner {
	f.results[cmd] = res
	return f
}

// expectOnce queues one-shot results for cmd, consumed in order by
// successive matching calls (the last one sticks if more calls arrive).
func (f *fakeRunner) expectOnce(cmd string, res ssh.Result) *fakeRunner {
	f.once[cmd] = append(f.once[cmd], res)
	return f
}

func (f *fakeRunner) Run(_ context.Context, cmd string) (ssh.Result, error) {
	f.ran = append(f.ran, cmd)
	if err, ok := f.errs[cmd]; ok {
		return ssh.Result{}, err
	}
	if seq, ok := f.once[cmd]; ok {
		res := seq[0]
		if len(seq) > 1 {
			f.once[cmd] = seq[1:]
		} else {
			delete(f.once, cmd) // consumed: later calls fall through to results
		}
		return res, nil
	}
	if res, ok := f.results[cmd]; ok {
		return res, nil
	}
	return ssh.Result{}, errors.New("fakeRunner: unexpected command: " + cmd)
}

// Stream is not part of the upgrade flow (no file transfers); a Stream call
// here means a code path reached the wrong seam and fails loudly.
func (f *fakeRunner) Stream(_ context.Context, cmd string, _ io.Writer) (ssh.Result, error) {
	f.ran = append(f.ran, cmd)
	return ssh.Result{}, errors.New("fakeRunner: unexpected Stream call: " + cmd)
}

func result(exit int, stdout, stderr string) ssh.Result {
	return ssh.Result{Stdout: stdout, Stderr: stderr, ExitCode: exit}
}

func testCfg() config.Config {
	return config.Config{
		Host:      config.HostConfig{Address: "host.example.com", User: "ctmgr", Key: "/k", KnownHosts: "/kh"},
		StacksDir: "containers",
	}
}

// psJSON builds a compose ps --format json array response (both the status
// probe and the verification return this shape).
func psJSON(images ...string) string {
	var b strings.Builder
	b.WriteString("[")
	for i, img := range images {
		if i > 0 {
			b.WriteString(",")
		}
		b.WriteString(`{"Service":"s` + itoa(i) + `","Name":"web-s` + itoa(i) + `-1","Image":"` + img + `"}`)
	}
	return b.String() + "]"
}

// psJSONRunning is psJSON with compose's "State":"running" on every object —
// the shape the status probe (`ps -a`) reports for a running stack. The
// State field is what STOPPED vs DRIFT is decided on, so the status-probe
// fixture must carry it; the running-only verification ps ignores it.
func psJSONRunning(images ...string) string {
	var b strings.Builder
	b.WriteString("[")
	for i, img := range images {
		if i > 0 {
			b.WriteString(",")
		}
		b.WriteString(`{"Service":"s` + itoa(i) + `","Name":"web-s` + itoa(i) + `-1","Image":"` + img + `","State":"running"}`)
	}
	return b.String() + "]"
}

func itoa(i int) string {
	return string(rune('0' + i))
}

// The exact remote command contracts of the upgrade flow, stack "web" in
// stacks_dir "containers". These strings are the test oracle: the flow must
// issue them (and only them), in this shape, with every path quoted.
const (
	probeCmd  = "if [ -f 'containers/web/compose.yml' ]; then echo compose.yml; elif [ -f 'containers/web/docker-compose.yml' ]; then echo docker-compose.yml; fi"
	lsCmd     = "ls -1 'containers'"
	catCmd    = "cat 'containers/web/.env'"
	grepCmd   = "grep -qE '^[[:space:]]*(export[[:space:]]+)?IMG_TAG[[:space:]]*=' 'containers/web/.env'"
	sedCmd    = "sed -i -E 's|^[[:space:]]*(export[[:space:]]+)?IMG_TAG[[:space:]]*=.*|IMG_TAG=1.3.0|' 'containers/web/.env'"
	printfCmd = `printf '%s\n' 'IMG_TAG=1.3.0' >> 'containers/web/.env'`
	// (umask 077; cp ...) closes the 0644 create window; the chmod stays
	// because cp preserves an EXISTING destination's mode (a leftover
	// sidecar from a previous run could be wider than 0600).
	snapCmd    = "(umask 077; cp 'containers/web/.env' 'containers/web/.ctmgr-rollback.env') && chmod 600 'containers/web/.ctmgr-rollback.env'"
	restoreCmd = "cp 'containers/web/.ctmgr-rollback.env' 'containers/web/.env'"
	rmCmd      = "rm -f 'containers/web/.ctmgr-rollback.env'"
	imagesCmd  = "cd 'containers/web' && docker compose -f 'compose.yml' config --images"
	pullCmd    = "cd 'containers/web' && docker compose -f 'compose.yml' pull"
	upCmd      = "cd 'containers/web' && docker compose -f 'compose.yml' up -d"
	psCmd      = "cd 'containers/web' && docker compose -f 'compose.yml' ps --format json"
	// The status probe (drift advisory) now lists ALL containers via ps -a
	// (ADR-0003 amendment): a stopped stack is STOPPED, not drift. The
	// verification ps stays running-only (a stopped stack must not verify).
	statusPsCmd = "cd 'containers/web' && docker compose -f 'compose.yml' ps -a --format json"
	// The compose-variable scan of the per-var status (ADR-0003 amendment):
	// exactly the command core.UsedVars issues for web's compose.yml; web's
	// compose file interpolates ${IMG_TAG}.
	usedVarsCmd = `grep -oE '\$\{[A-Za-z_][A-Za-z0-9_]*\}' 'containers/web/compose.yml'` // status: compose ${VAR} scan for web
)

// usedVarsResult is what the compose-variable scan returns for web's
// compose.yml (which interpolates ${IMG_TAG}); it is a value, not a const,
// because result() is a function call.
var usedVarsResult = result(0, "${IMG_TAG}\n", "")

// happyRunner wires the full successful upgrade of web 1.2.3 → 1.3.0:
// old running set (nginx:1.2.3 + postgres:16), new running set
// (nginx:1.3.0 + postgres:16). The drift flag picks whether the FIRST
// (status-probe) ps -a shows the old tag (no drift) or a stale one (drift).
func happyRunner(drift bool) *fakeRunner {
	oldRunning := []string{"nginx:1.2.3", "postgres:16"}
	if drift {
		oldRunning[0] = "nginx:1.0.0"
	}
	return happyRunnerWith(result(0, psJSONRunning(oldRunning...), ""), result(0, "nginx:1.2.3\npostgres:16\n", ""))
}

// happyRunnerWith is happyRunner with arbitrary results for the FIRST
// (status-probe) `compose ps -a` call and the FIRST (pre-rewrite)
// `compose config --images` call; later calls use the static canned
// results (post-rewrite images, verification ps).
func happyRunnerWith(statusRes, preImagesRes ssh.Result) *fakeRunner {
	return newFakeRunner().
		expect(probeCmd, result(0, "compose.yml\n", "")).
		expect(lsCmd, result(0, "web\n", "")).
		expect(catCmd, result(0, "IMG_TAG=1.2.3\n", "")).
		expectOnce(statusPsCmd, statusRes).  // status probe (all containers)
		expect(usedVarsCmd, usedVarsResult). // status: compose-variable scan
		expectOnce(imagesCmd, preImagesRes). // pre-rewrite set
		expect(snapCmd, result(0, "", "")).
		expect(grepCmd, result(0, "", "")).
		expect(sedCmd, result(0, "", "")).
		expect(pullCmd, result(0, "", "")).
		expect(upCmd, result(0, "", "")).
		expect(imagesCmd, result(0, "nginx:1.3.0\npostgres:16\n", "")).     // post-rewrite set
		expect(psCmd, result(0, psJSON("nginx:1.3.0", "postgres:16"), "")). // verification
		// Restore/cleanup are canned so failure-path tests that need them do
		// not hit the unexpected-command error; success tests assert the
		// full command order, which catches any spurious restore/rm anyway.
		expect(restoreCmd, result(0, "", "")).
		expect(rmCmd, result(0, "", ""))
}

// fullHappyOrder is the exact command sequence of the no-drift happy path.
var fullHappyOrder = []string{
	probeCmd,    // core.ComposeFile
	catCmd,      // core.ReadConfiguredVars (the requested variable)
	lsCmd,       // core.StackStatuses discovery
	probeCmd,    // discovery compose-file probe
	statusPsCmd, // status: all containers (drift advisory)
	usedVarsCmd, // status: compose ${VAR} scan
	catCmd,      // status: read .env (referenced ∪ IMG_TAG)
	imagesCmd,   // pre-rewrite expected images
	snapCmd,     // rollback sidecar snapshot
	grepCmd,     // IMG_TAG presence check
	sedCmd,      // IMG_TAG rewrite
	pullCmd,     // pull-as-verify
	upCmd,       // deploy
	imagesCmd,   // post-rewrite expected images
	psCmd,       // verification
}

func TestUpgradeHappyPath(t *testing.T) {
	f := happyRunner(false)
	res := Upgrade(context.Background(), f, testCfg(), "web", "1.3.0")

	if res.State != StateOK {
		t.Fatalf("State = %v, want ok (Detail: %s)", res.State, res.Detail)
	}
	if res.From != "1.2.3" || res.To != "1.3.0" {
		t.Errorf("From/To = %q/%q, want 1.2.3/1.3.0", res.From, res.To)
	}
	if !reflect.DeepEqual(res.Affected, []string{"nginx:1.3.0"}) {
		t.Errorf("Affected = %v, want [nginx:1.3.0]", res.Affected)
	}
	if !reflect.DeepEqual(res.Untouched, []string{"postgres:16"}) {
		t.Errorf("Untouched = %v, want [postgres:16]", res.Untouched)
	}
	for _, want := range []string{
		"upgraded web: 1.2.3 → 1.3.0",
		"affected images: nginx:1.3.0",
		"untouched images: postgres:16",
		"rollback sidecar kept at containers/web/.ctmgr-rollback.env",
	} {
		if !strings.Contains(res.Detail, want) {
			t.Errorf("Detail %q missing %q", res.Detail, want)
		}
	}
	if strings.Contains(res.Detail, "DRIFT") {
		t.Errorf("Detail %q has a drift advisory, want none", res.Detail)
	}
	// Sidecar survives success: no rm, no restore, ever.
	if !reflect.DeepEqual(f.ran, fullHappyOrder) {
		t.Errorf("command sequence mismatch:\n got %v\nwant %v", f.ran, fullHappyOrder)
	}
}

func TestUpgradeDriftAdvisory(t *testing.T) {
	// Drift at upgrade time is advisory (ADR-0003): noted in Detail, never
	// blocking.
	f := happyRunner(true)
	res := Upgrade(context.Background(), f, testCfg(), "web", "1.3.0")
	if res.State != StateOK {
		t.Fatalf("State = %v, want ok (Detail: %s)", res.State, res.Detail)
	}
	if !strings.Contains(res.Detail, "advisory: stack status is DRIFT") {
		t.Errorf("Detail %q missing the drift advisory", res.Detail)
	}
}

func TestUpgradeBadNewTagRunsZeroCommands(t *testing.T) {
	for _, tag := range []string{"", "1.2 3", "sha256:abc", "reg.example.com/app:1.2", "a;b"} {
		f := newFakeRunner()
		res := Upgrade(context.Background(), f, testCfg(), "web", tag)
		if res.State != StateError {
			t.Errorf("tag %q: State = %v, want error", tag, res.State)
		}
		if len(f.ran) != 0 {
			t.Errorf("tag %q: ran %v, want zero commands", tag, f.ran)
		}
		if !strings.Contains(res.Detail, "nothing was changed") {
			t.Errorf("tag %q: Detail %q does not say nothing changed", tag, res.Detail)
		}
	}
}

func TestUpgradeBadStackNameRunsZeroCommands(t *testing.T) {
	for _, stack := range []string{"web; rm -rf /", ".", ".."} {
		f := newFakeRunner()
		res := Upgrade(context.Background(), f, testCfg(), stack, "1.3.0")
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

func TestUpgradeEmptyStacksDirRunsZeroCommands(t *testing.T) {
	f := newFakeRunner()
	res := Upgrade(context.Background(), f, config.Config{}, "web", "1.3.0")
	if res.State != StateError || len(f.ran) != 0 {
		t.Errorf("got State=%v ran=%v, want error with zero commands", res.State, f.ran)
	}
}

func TestUpgradeNoIMGTagConfigured(t *testing.T) {
	f := newFakeRunner().
		expect(probeCmd, result(0, "compose.yml\n", "")).
		expect(catCmd, result(0, "OTHER=x\n", ""))

	res := Upgrade(context.Background(), f, testCfg(), "web", "1.3.0")
	if res.State != StateError {
		t.Fatalf("State = %v, want error", res.State)
	}
	if !strings.Contains(res.Detail, "stack has no IMG_TAG; nothing to upgrade") {
		t.Errorf("Detail %q missing the no-IMG_TAG message", res.Detail)
	}
	// Stops right after reading .env: no status probe, no edit.
	want := []string{probeCmd, catCmd}
	if !reflect.DeepEqual(f.ran, want) {
		t.Errorf("ran = %v, want %v", f.ran, want)
	}
}

func TestUpgradeCurrentTagCharsetGate(t *testing.T) {
	// A digest-pinned .env cannot be upgraded (IMG_TAG has no colon): the
	// gate fires before anything is changed, naming the value and the fix.
	f := newFakeRunner().
		expect(probeCmd, result(0, "compose.yml\n", "")).
		expect(catCmd, result(0, "IMG_TAG=sha256:deadbeef\n", ""))

	res := Upgrade(context.Background(), f, testCfg(), "web", "1.3.0")
	if res.State != StateError {
		t.Fatalf("State = %v, want error", res.State)
	}
	for _, want := range []string{"sha256:deadbeef", "not a valid tag", "fix the .env manually"} {
		if !strings.Contains(res.Detail, want) {
			t.Errorf("Detail %q missing %q", res.Detail, want)
		}
	}
	want := []string{probeCmd, catCmd}
	if !reflect.DeepEqual(f.ran, want) {
		t.Errorf("ran = %v, want %v", f.ran, want)
	}
}

func TestUpgradeNoComposeFile(t *testing.T) {
	f := newFakeRunner().expect(probeCmd, result(0, "", ""))
	res := Upgrade(context.Background(), f, testCfg(), "web", "1.3.0")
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

func TestUpgradePullFailureRestoresAndCleansUp(t *testing.T) {
	f := happyRunner(false).expect(pullCmd, result(1, "", "manifest for nginx:1.3.0 not found"))

	res := Upgrade(context.Background(), f, testCfg(), "web", "1.3.0")
	if res.State != StateError {
		t.Fatalf("State = %v, want error", res.State)
	}
	for _, want := range []string{
		"tag 1.3.0 is not pullable — .env restored to 1.2.3, sidecar removed; stack untouched (old containers still running)",
		"manifest for nginx:1.3.0 not found",
	} {
		if !strings.Contains(res.Detail, want) {
			t.Errorf("Detail %q missing %q", res.Detail, want)
		}
	}
	// NO `up -d` in the log: a failed pull must never deploy.
	for _, cmd := range f.ran {
		if strings.Contains(cmd, "up -d") {
			t.Errorf("command %q ran after a failed pull", cmd)
		}
	}
	// Restore + cleanup are the last two commands.
	wantTail := []string{sedCmd, pullCmd, restoreCmd, rmCmd}
	gotTail := f.ran[len(f.ran)-4:]
	if !reflect.DeepEqual(gotTail, wantTail) {
		t.Errorf("command tail = %v, want %v", gotTail, wantTail)
	}
}

func TestUpgradePullFailureRestoreFailsLoudly(t *testing.T) {
	f := happyRunner(false).
		expect(pullCmd, result(1, "", "manifest unknown")).
		expect(restoreCmd, result(1, "", "cp: cannot stat"))
	res := Upgrade(context.Background(), f, testCfg(), "web", "1.3.0")
	if res.State != StateError {
		t.Fatalf("State = %v, want error", res.State)
	}
	if !strings.Contains(res.Detail, "restoring .env from the sidecar FAILED") {
		t.Errorf("Detail %q missing the failed-restore warning", res.Detail)
	}
}

func TestUpgradeSetConfiguredTagFailureRestores(t *testing.T) {
	// The rewrite fails AFTER the sidecar snapshot: best-effort restore, and
	// the sidecar is KEPT for a retry.
	f := happyRunner(false).expect(sedCmd, result(1, "", "sed: cannot rename"))

	res := Upgrade(context.Background(), f, testCfg(), "web", "1.3.0")
	if res.State != StateError {
		t.Fatalf("State = %v, want error", res.State)
	}
	if !strings.Contains(res.Detail, "restored to 1.2.3 from the rollback sidecar") {
		t.Errorf("Detail %q missing the restore line", res.Detail)
	}
	if !strings.Contains(res.Detail, "which is kept for the retry") {
		t.Errorf("Detail %q missing the sidecar-kept note", res.Detail)
	}
	// No pull/deploy/cleanup after a failed edit: the restore is the last
	// command (12 total: probe, cat, ls, probe, ps, used-vars, cat, images,
	// snap, grep, sed, restore).
	wantTail := []string{sedCmd, restoreCmd}
	gotTail := f.ran[len(f.ran)-2:]
	if !reflect.DeepEqual(gotTail, wantTail) {
		t.Errorf("command tail = %v, want %v", gotTail, wantTail)
	}
	if len(f.ran) != 12 {
		t.Errorf("ran %d commands, want 12 (flow stops after the restore)", len(f.ran))
	}
}

func TestUpgradeSetConfiguredTagRestoreFailureWarns(t *testing.T) {
	f := happyRunner(false).
		expect(sedCmd, result(1, "", "sed: cannot rename")).
		expect(restoreCmd, result(1, "", "cp: cannot stat"))
	res := Upgrade(context.Background(), f, testCfg(), "web", "1.3.0")
	if !strings.Contains(res.Detail, "restoring .env from the sidecar failed too") {
		t.Errorf("Detail %q missing the double-failure warning", res.Detail)
	}
}

func TestUpgradeSidecarSnapshotFailureAbortsBeforeEdit(t *testing.T) {
	f := happyRunner(false).expect(snapCmd, result(1, "", "cp: permission denied"))

	res := Upgrade(context.Background(), f, testCfg(), "web", "1.3.0")
	if res.State != StateError {
		t.Fatalf("State = %v, want error", res.State)
	}
	if !strings.Contains(res.Detail, "could not snapshot") ||
		!strings.Contains(res.Detail, ".env was NOT modified") {
		t.Errorf("Detail %q missing the no-edit guarantee", res.Detail)
	}
	// The snapshot is the LAST command: no grep, no sed, no restore.
	wantTail := []string{imagesCmd, snapCmd}
	gotTail := f.ran[len(f.ran)-2:]
	if !reflect.DeepEqual(gotTail, wantTail) {
		t.Errorf("command tail = %v, want %v", gotTail, wantTail)
	}
	if len(f.ran) != 9 {
		t.Errorf("ran %d commands, want 9", len(f.ran))
	}
}

func TestUpgradeDeployFailureKeepsSidecarAndEnv(t *testing.T) {
	f := happyRunner(false).expect(upCmd, result(1, "", "container exited"))

	res := Upgrade(context.Background(), f, testCfg(), "web", "1.3.0")
	if res.State != StateError {
		t.Fatalf("State = %v, want error", res.State)
	}
	if !strings.Contains(res.Detail, "deploy failed after successful pull; images are local; .env left at 1.3.0; run 'ctmgr rollback web' or fix and re-run") {
		t.Errorf("Detail %q missing the deploy-failure guidance", res.Detail)
	}
	if !strings.Contains(res.Detail, "rollback sidecar kept") {
		t.Errorf("Detail %q missing the sidecar-kept note", res.Detail)
	}
	// No restore, no rm, and nothing after the failed deploy: the sidecar
	// and the .env at the new tag are the recovery state.
	for _, cmd := range f.ran {
		if cmd == restoreCmd || cmd == rmCmd {
			t.Errorf("command %q must not run on deploy failure (sidecar kept)", cmd)
		}
	}
	wantTail := []string{pullCmd, upCmd}
	gotTail := f.ran[len(f.ran)-2:]
	if !reflect.DeepEqual(gotTail, wantTail) {
		t.Errorf("command tail = %v, want %v", gotTail, wantTail)
	}
}

func TestUpgradeVerificationFailureSupersetCheck(t *testing.T) {
	// postgres:16 is in the compose file but not running after the upgrade:
	// mixed versions, loud error, sidecar kept.
	f := happyRunner(false).expect(psCmd, result(0, psJSON("nginx:1.3.0"), ""))

	res := Upgrade(context.Background(), f, testCfg(), "web", "1.3.0")
	if res.State != StateError {
		t.Fatalf("State = %v, want error", res.State)
	}
	for _, want := range []string{
		"verification failed — stack may be running mixed versions",
		"recovery: 'ctmgr rollback web' (the pre-upgrade .env is preserved) or 'ctmgr backup web' first",
		"image(s) in the compose file but not running: postgres:16",
		"rollback sidecar kept at containers/web/.ctmgr-rollback.env",
	} {
		if !strings.Contains(res.Detail, want) {
			t.Errorf("Detail %q missing %q", res.Detail, want)
		}
	}
	// No cleanup after a verification failure: the sidecar survives.
	for _, cmd := range f.ran {
		if cmd == rmCmd || cmd == restoreCmd {
			t.Errorf("command %q must not run on verification failure (sidecar kept)", cmd)
		}
	}
	wantTail := []string{imagesCmd, psCmd}
	gotTail := f.ran[len(f.ran)-2:]
	if !reflect.DeepEqual(gotTail, wantTail) {
		t.Errorf("command tail = %v, want %v", gotTail, wantTail)
	}
}

func TestUpgradeRunningImagesProbeFailureIsVerificationFailure(t *testing.T) {
	f := happyRunner(false).expect(psCmd, result(1, "", "docker: daemon down"))
	res := Upgrade(context.Background(), f, testCfg(), "web", "1.3.0")
	if res.State != StateError {
		t.Fatalf("State = %v, want error", res.State)
	}
	if !strings.Contains(res.Detail, "verification failed") {
		t.Errorf("Detail %q missing the verification-failed message", res.Detail)
	}
}

func TestUpgradeFallbackHeuristic(t *testing.T) {
	// config --images is unavailable post-rewrite (old compose): the
	// fallback suffix heuristic verifies the new tag against the running
	// set, affected/untouched reporting is downgraded, and the upgrade is
	// still OK.
	f := happyRunner(false).
		expect(imagesCmd, result(1, "", "unknown flag: --images"))

	res := Upgrade(context.Background(), f, testCfg(), "web", "1.3.0")
	if res.State != StateOK {
		t.Fatalf("State = %v, want ok (Detail: %s)", res.State, res.Detail)
	}
	if !strings.Contains(res.Detail, "verification used the running-image tag heuristic") {
		t.Errorf("Detail %q missing the fallback note", res.Detail)
	}
	if res.Affected != nil || res.Untouched != nil {
		t.Errorf("Affected/Untouched = %v/%v, want nil when the image set is unknown", res.Affected, res.Untouched)
	}
}

func TestUpgradeFallbackHeuristicFails(t *testing.T) {
	// Fallback heuristic AND no running image with the new tag: verification
	// failure.
	f := happyRunner(false).
		expect(imagesCmd, result(1, "", "unknown flag: --images")).
		expect(psCmd, result(0, psJSON("nginx:1.2.3", "postgres:16"), ""))

	res := Upgrade(context.Background(), f, testCfg(), "web", "1.3.0")
	if res.State != StateError {
		t.Fatalf("State = %v, want error", res.State)
	}
	if !strings.Contains(res.Detail, "no running image ends in :1.3.0") {
		t.Errorf("Detail %q missing the fallback failure cause", res.Detail)
	}
}

func TestUpgradePreRewriteImageSetFailureDowngradesReport(t *testing.T) {
	// `config --images` fails BEFORE the rewrite (old compose): the upgrade
	// proceeds, affected/untouched reporting is unavailable.
	f := happyRunnerWith(result(0, "nginx:1.2.3\npostgres:16\n", ""), result(1, "", "unknown flag: --images"))

	res := Upgrade(context.Background(), f, testCfg(), "web", "1.3.0")
	if res.State != StateOK {
		t.Fatalf("State = %v, want ok (Detail: %s)", res.State, res.Detail)
	}
	if !strings.Contains(res.Detail, "could not resolve image set; affected/untouched reporting unavailable") {
		t.Errorf("Detail %q missing the downgrade note", res.Detail)
	}
	if res.Affected != nil || res.Untouched != nil {
		t.Errorf("Affected/Untouched = %v/%v, want nil when the old set is unknown", res.Affected, res.Untouched)
	}
}

func TestUpgradeDiscardsUnparseableImageLines(t *testing.T) {
	// Strict-untrusted parse: a weird `config --images` line is discarded
	// with a note, never used.
	f := happyRunnerWith(
		result(0, "nginx:1.2.3\npostgres:16\n", ""),
		result(0, "nginx:1.2.3\npostgres:16\n$(rm -rf /)\n", "")).
		expect(imagesCmd, result(0, "nginx:1.3.0\npostgres:16\n$(rm -rf /)\n", ""))

	res := Upgrade(context.Background(), f, testCfg(), "web", "1.3.0")
	if res.State != StateOK {
		t.Fatalf("State = %v, want ok (Detail: %s)", res.State, res.Detail)
	}
	if strings.Count(res.Detail, "discarded 1 line(s)") != 2 {
		t.Errorf("Detail %q missing both discard notes", res.Detail)
	}
	// The hostile line never entered the affected set.
	if reflect.DeepEqual(res.Affected, []string{"$(rm -rf /)"}) {
		t.Errorf("untrusted line leaked into Affected: %v", res.Affected)
	}
}

func TestUpgradeAppendPath(t *testing.T) {
	// Reader/writer divergence: the .env declares IMG_TAG with spaces
	// ("IMG_TAG = 1.2.3"), which the lenient reader parses but the strict
	// `grep '^IMG_TAG='` does not match — so SetConfiguredTag APPENDS the
	// canonical line instead of sed-replacing. The upgrade proceeds (the
	// reader is last-wins, so the appended IMG_TAG=1.3.0 wins).
	f := newFakeRunner().
		expect(probeCmd, result(0, "compose.yml\n", "")).
		expect(lsCmd, result(0, "web\n", "")).
		expect(catCmd, result(0, "IMG_TAG = 1.2.3\n", "")).
		expectOnce(statusPsCmd, result(0, psJSONRunning("nginx:1.2.3", "postgres:16"), "")). // running stack: State must say so
		expect(usedVarsCmd, usedVarsResult).
		expectOnce(imagesCmd, result(0, "nginx:1.2.3\npostgres:16\n", "")).
		expect(snapCmd, result(0, "", "")).
		expect(grepCmd, result(1, "", "")). // no ^IMG_TAG= line → append
		expect(printfCmd, result(0, "", "")).
		expect(pullCmd, result(0, "", "")).
		expect(upCmd, result(0, "", "")).
		expect(imagesCmd, result(0, "nginx:1.3.0\npostgres:16\n", "")).
		expect(psCmd, result(0, psJSON("nginx:1.3.0", "postgres:16"), ""))

	res := Upgrade(context.Background(), f, testCfg(), "web", "1.3.0")
	if res.State != StateOK {
		t.Fatalf("State = %v, want ok (Detail: %s)", res.State, res.Detail)
	}
	// The printf (append), not the sed, rewrote the tag: same sequence as
	// the happy path with sedCmd swapped for printfCmd.
	wantOrder := append(append([]string{}, fullHappyOrder[:10]...), printfCmd)
	wantOrder = append(wantOrder, fullHappyOrder[11:]...)
	if !reflect.DeepEqual(f.ran, wantOrder) {
		t.Errorf("append path command sequence mismatch:\n got %v\nwant %v", f.ran, wantOrder)
	}
}

func TestUpgradeStatusProbeFailureIsAdvisoryOnly(t *testing.T) {
	// The drift-advisory probe failing must not block the upgrade.
	f := happyRunnerWith(result(1, "", "docker: daemon down"), result(0, "nginx:1.2.3\npostgres:16\n", ""))

	res := Upgrade(context.Background(), f, testCfg(), "web", "1.3.0")
	if res.State != StateOK {
		t.Fatalf("State = %v, want ok (Detail: %s)", res.State, res.Detail)
	}
	if !strings.Contains(res.Detail, "advisory: status probe failed") {
		t.Errorf("Detail %q missing the advisory note for the failed status probe", res.Detail)
	}
}
