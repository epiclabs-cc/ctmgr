package upgrade

import (
	"context"
	"reflect"
	"strings"
	"testing"
)

// The multi-var upgrade tests (the ADR-0005 amended follow-up). The stack
// "web" carries two upgradeable variables, IMG_TAG and IMG_TAG_DB; the
// compose file interpolates both, so the post-rewrite `config --images` set
// shows BOTH new tags — the assertion that the expected-set check resolves
// all interpolations and verifies multi-var changes with no new machinery.

// The IMG_TAG_DB remote command contracts of the multi-var flow (same shape
// as the IMG_TAG constants in upgrade_test.go).
const (
	dbGrepCmd = "grep -qE '^[[:space:]]*(export[[:space:]]+)?IMG_TAG_DB[[:space:]]*=' 'containers/web/.env'"
	dbSedCmd  = "sed -i -E 's|^[[:space:]]*(export[[:space:]]+)?IMG_TAG_DB[[:space:]]*=.*|IMG_TAG_DB=16.5|' 'containers/web/.env'"
)

// multiVars is the requested change: IMG_TAG 1.2.3 → 1.3.0 AND IMG_TAG_DB
// 16.4 → 16.5. Map iteration order is random; the flow must not care.
var multiVars = map[string]string{"IMG_TAG": "1.3.0", "IMG_TAG_DB": "16.5"}

// multiVarRunner wires the full successful two-var upgrade: the .env holds
// IMG_TAG=1.2.3 and IMG_TAG_DB=16.4; the pre-rewrite set is
// nginx:1.2.3/postgres:16/redis:7 and the post-rewrite set is
// nginx:1.3.0/postgres:16.5/redis:7 (both interpolations resolved, redis
// untouched).
func multiVarRunner() *fakeRunner {
	return newFakeRunner().
		expect(probeCmd, result(0, "compose.yml\n", "")).
		expect(lsCmd, result(0, "web\n", "")).
		expect(catCmd, result(0, "IMG_TAG=1.2.3\nIMG_TAG_DB=16.4\n", "")).
		expectOnce(statusPsCmd, result(0, psJSONRunning("nginx:1.2.3", "postgres:16.4", "redis:7"), "")).
		expect(usedVarsCmd, result(0, "${IMG_TAG}\n${IMG_TAG_DB}\n", "")).           // status: compose ${VAR} scan
		expectOnce(imagesCmd, result(0, "nginx:1.2.3\npostgres:16\nredis:7\n", "")). // pre-rewrite set
		expect(snapCmd, result(0, "", "")).
		expect(grepCmd, result(0, "", "")).
		expect(sedCmd, result(0, "", "")).
		expect(dbGrepCmd, result(0, "", "")).
		expect(dbSedCmd, result(0, "", "")).
		expect(pullCmd, result(0, "", "")).
		expect(upCmd, result(0, "", "")).
		expect(imagesCmd, result(0, "nginx:1.3.0\npostgres:16.5\nredis:7\n", "")).       // post-rewrite set
		expect(psCmd, result(0, psJSON("nginx:1.3.0", "postgres:16.5", "redis:7"), "")). // verification
		// Restore/cleanup are canned so failure-path tests do not hit the
		// unexpected-command error; success tests assert the full order.
		expect(restoreCmd, result(0, "", "")).
		expect(rmCmd, result(0, "", ""))
}

// multiVarHappyOrder is the exact command sequence of the two-var happy
// path: ONE cat parses every variable, ONE sidecar snapshot precedes the
// FIRST edit, and the edits run in sorted-variable order (IMG_TAG before
// IMG_TAG_DB — "IMG_TAG" is a prefix of "IMG_TAG_DB", so the shorter name
// sorts first).
var multiVarHappyOrder = []string{
	probeCmd,    // core.ComposeFile
	catCmd,      // core.ReadConfiguredVars (ONE cat for every variable)
	lsCmd,       // core.StackStatuses discovery
	probeCmd,    // discovery compose-file probe
	statusPsCmd, // status: all containers (drift advisory)
	usedVarsCmd, // status: compose ${VAR} scan
	catCmd,      // status: read .env (referenced ∪ IMG_TAG)
	imagesCmd,   // pre-rewrite expected images
	snapCmd,     // rollback sidecar snapshot (ONE, before the FIRST edit)
	grepCmd,     // IMG_TAG presence check (sorted-var edit order)
	sedCmd,      // IMG_TAG rewrite
	dbGrepCmd,   // IMG_TAG_DB presence check
	dbSedCmd,    // IMG_TAG_DB rewrite
	pullCmd,     // pull-as-verify
	upCmd,       // deploy
	imagesCmd,   // post-rewrite expected images (ALL interpolations resolved)
	psCmd,       // verification
}

func TestUpgradeVarsHappyPath(t *testing.T) {
	f := multiVarRunner()
	res := UpgradeVars(context.Background(), f, testCfg(), "web", multiVars)

	if res.State != StateOK {
		t.Fatalf("State = %v, want ok (Detail: %s)", res.State, res.Detail)
	}
	// From/To are per-var renderings in sorted-variable order (the same
	// order the edits ran in).
	if res.From != "IMG_TAG=1.2.3, IMG_TAG_DB=16.4" || res.To != "IMG_TAG=1.3.0, IMG_TAG_DB=16.5" {
		t.Errorf("From/To = %q/%q, want the per-var renderings", res.From, res.To)
	}
	// config --images resolved BOTH interpolations: both changed images are
	// affected, the untouched one is reported too.
	if !reflect.DeepEqual(res.Affected, []string{"nginx:1.3.0", "postgres:16.5"}) {
		t.Errorf("Affected = %v, want [nginx:1.3.0 postgres:16.5]", res.Affected)
	}
	if !reflect.DeepEqual(res.Untouched, []string{"redis:7"}) {
		t.Errorf("Untouched = %v, want [redis:7]", res.Untouched)
	}
	for _, want := range []string{
		"upgraded web: IMG_TAG=1.2.3, IMG_TAG_DB=16.4 → IMG_TAG=1.3.0, IMG_TAG_DB=16.5",
		"affected images: nginx:1.3.0, postgres:16.5",
		"untouched images: redis:7",
		"rollback sidecar kept at containers/web/.ctmgr-rollback.env",
	} {
		if !strings.Contains(res.Detail, want) {
			t.Errorf("Detail %q missing %q", res.Detail, want)
		}
	}
	if !reflect.DeepEqual(f.ran, multiVarHappyOrder) {
		t.Errorf("command sequence mismatch:\n got %v\nwant %v", f.ran, multiVarHappyOrder)
	}
}

func TestUpgradeVarsSingleVarMatchesCompatForm(t *testing.T) {
	// One pair via UpgradeVars is the bare-tag compat flow: same commands,
	// same bare-tag From/To rendering.
	f := multiVarRunner()
	res := UpgradeVars(context.Background(), f, testCfg(), "web", map[string]string{"IMG_TAG": "1.3.0"})
	if res.State != StateOK {
		t.Fatalf("State = %v, want ok (Detail: %s)", res.State, res.Detail)
	}
	if res.From != "1.2.3" || res.To != "1.3.0" {
		t.Errorf("From/To = %q/%q, want the bare-tag compat form", res.From, res.To)
	}
	// The sorted single-var edit order is IMG_TAG, so the sequence is the
	// IMG_TAG-only happy path.
	if !reflect.DeepEqual(f.ran, fullHappyOrder) {
		t.Errorf("command sequence mismatch:\n got %v\nwant %v", f.ran, fullHappyOrder)
	}
}

func TestUpgradeVarsThenRollbackRestoresEveryVar(t *testing.T) {
	// The sidecar is a FULL .env copy: the rollback's single cp restores
	// BOTH variables at once (no per-var rewrites), then the restored file
	// deploys and verifies, and the sidecar is consumed.
	oldEnv := "IMG_TAG=1.2.3\nIMG_TAG_DB=16.4\n"
	upgradedEnv := "IMG_TAG=1.3.0\nIMG_TAG_DB=16.5\n"
	f := newFakeRunner().
		expect(probeCmd, result(0, "compose.yml\n", "")).
		expect(sidecarProbeCmd, result(0, "", "")).
		expectOnce(catCmd, result(0, oldEnv, "")).      // upgrade preflight
		expectOnce(catCmd, result(0, oldEnv, "")).      // status-probe read (drift advisory)
		expectOnce(catCmd, result(0, upgradedEnv, "")). // rollback From
		expectOnce(catCmd, result(0, oldEnv, "")).      // rollback To (restored: BOTH vars old)
		expect(lsCmd, result(0, "web\n", "")).
		expectOnce(statusPsCmd, result(0, psJSONRunning("nginx:1.2.3", "postgres:16.4", "redis:7"), "")).
		expect(usedVarsCmd, result(0, "${IMG_TAG}\n${IMG_TAG_DB}\n", "")).
		expectOnce(imagesCmd, result(0, "nginx:1.2.3\npostgres:16\nredis:7\n", "")).   // upgrade pre-rewrite
		expectOnce(imagesCmd, result(0, "nginx:1.3.0\npostgres:16.5\nredis:7\n", "")). // upgrade post-rewrite
		expect(imagesCmd, result(0, "nginx:1.2.3\npostgres:16\nredis:7\n", "")).       // rollback post-deploy
		expect(snapCmd, result(0, "", "")).
		expect(grepCmd, result(0, "", "")).
		expect(sedCmd, result(0, "", "")).
		expect(dbGrepCmd, result(0, "", "")).
		expect(dbSedCmd, result(0, "", "")).
		expect(pullCmd, result(0, "", "")).
		expect(upCmd, result(0, "", "")).
		expectOnce(psCmd, result(0, psJSON("nginx:1.3.0", "postgres:16.5", "redis:7"), "")). // upgrade verification
		expect(psCmd, result(0, psJSON("nginx:1.2.3", "postgres:16", "redis:7"), "")).       // rollback verification
		expect(restoreCmd, result(0, "", "")).
		expect(rmCmd, result(0, "", ""))

	upRes := UpgradeVars(context.Background(), f, testCfg(), "web", multiVars)
	if upRes.State != StateOK {
		t.Fatalf("upgrade State = %v, want ok (Detail: %s)", upRes.State, upRes.Detail)
	}

	n := len(f.ran)
	rbRes := Rollback(context.Background(), f, testCfg(), "web")
	if rbRes.State != StateOK {
		t.Fatalf("rollback State = %v, want ok (Detail: %s)", rbRes.State, rbRes.Detail)
	}
	if rbRes.From != "1.3.0" || rbRes.To != "1.2.3" {
		t.Errorf("rollback From/To = %q/%q, want 1.3.0/1.2.3", rbRes.From, rbRes.To)
	}
	if !strings.Contains(rbRes.Detail, "rolled back web: 1.3.0 → 1.2.3") {
		t.Errorf("rollback Detail %q missing the summary", rbRes.Detail)
	}
	// The rollback sequence: probes, the ONE restore cp (which carries both
	// variables — no grep/sed rewrites), deploy/verify, sidecar consumed.
	gotRollback := f.ran[n:]
	if !reflect.DeepEqual(gotRollback, rollbackHappyOrder) {
		t.Errorf("rollback sequence mismatch:\n got %v\nwant %v", gotRollback, rollbackHappyOrder)
	}
	for _, cmd := range gotRollback {
		if strings.Contains(cmd, "grep -qE") || strings.Contains(cmd, "sed -i") {
			t.Errorf("rollback command %q rewrites .env per-variable; the sidecar cp must do it all at once", cmd)
		}
	}
	if gotRollback[len(gotRollback)-1] != rmCmd {
		t.Errorf("last rollback command = %q, want the sidecar rm (consumed)", gotRollback[len(gotRollback)-1])
	}
}

func TestUpgradeVarsMidEditFailureRestoresFromSidecar(t *testing.T) {
	// The SECOND edit fails (IMG_TAG_DB, after IMG_TAG was rewritten): .env
	// is restored from the sidecar — BOTH variables back — and the flow
	// aborts before pull/up.
	f := multiVarRunner().expect(dbSedCmd, result(1, "", "sed: cannot rename"))
	res := UpgradeVars(context.Background(), f, testCfg(), "web", multiVars)
	if res.State != StateError {
		t.Fatalf("State = %v, want error", res.State)
	}
	for _, want := range []string{
		"rewrite IMG_TAG_DB in containers/web/.env failed with exit code 1",
		".env restored to IMG_TAG=1.2.3, IMG_TAG_DB=16.4 from the rollback sidecar (which is kept for the retry)",
	} {
		if !strings.Contains(res.Detail, want) {
			t.Errorf("Detail %q missing %q", res.Detail, want)
		}
	}
	for _, cmd := range f.ran {
		if strings.Contains(cmd, "pull") || strings.Contains(cmd, "up -d") {
			t.Errorf("command %q ran after a mid-edit failure", cmd)
		}
		if cmd == rmCmd {
			t.Errorf("the sidecar rm ran after a mid-edit failure (sidecar kept for the retry)")
		}
	}
	wantTail := []string{dbGrepCmd, dbSedCmd, restoreCmd}
	if gotTail := f.ran[len(f.ran)-3:]; !reflect.DeepEqual(gotTail, wantTail) {
		t.Errorf("command tail = %v, want %v", gotTail, wantTail)
	}

	// The FIRST edit failing is the same story: nothing further is edited,
	// .env restored, loud error.
	f2 := multiVarRunner().expect(sedCmd, result(1, "", "sed: cannot rename"))
	res2 := UpgradeVars(context.Background(), f2, testCfg(), "web", multiVars)
	if res2.State != StateError {
		t.Fatalf("first-edit failure: State = %v, want error", res2.State)
	}
	for _, want := range []string{
		"rewrite IMG_TAG in containers/web/.env failed with exit code 1",
		".env restored to IMG_TAG=1.2.3, IMG_TAG_DB=16.4 from the rollback sidecar (which is kept for the retry)",
	} {
		if !strings.Contains(res2.Detail, want) {
			t.Errorf("first-edit failure Detail %q missing %q", res2.Detail, want)
		}
	}
	wantTail2 := []string{grepCmd, sedCmd, restoreCmd}
	if gotTail := f2.ran[len(f2.ran)-3:]; !reflect.DeepEqual(gotTail, wantTail2) {
		t.Errorf("first-edit failure tail = %v, want %v", gotTail, wantTail2)
	}
}

func TestUpgradeVarsMidEditRestoreFailureWarns(t *testing.T) {
	f := multiVarRunner().
		expect(dbSedCmd, result(1, "", "sed: cannot rename")).
		expect(restoreCmd, result(1, "", "cp: cannot stat"))
	res := UpgradeVars(context.Background(), f, testCfg(), "web", multiVars)
	if !strings.Contains(res.Detail, "restoring .env from the sidecar failed too") {
		t.Errorf("Detail %q missing the double-failure warning", res.Detail)
	}
}

func TestUpgradeVarsNonConventionVarRefusedWithZeroCommands(t *testing.T) {
	// The IMG_TAG* naming convention gate (ADR-0003 amended 2026-12-08): a
	// VAR=TAG request for a variable outside the convention — an image NAME
	// like IMG_NAME_DB, a port, a setting — is refused BEFORE any remote
	// command with the exact refusal message. Tracking an image-NAME var
	// would manufacture permanent false drift (an IMG_NAME value never
	// matches a tag suffix), so upgrades are restricted to IMG_TAG* vars.
	f := newFakeRunner()
	res := UpgradeVars(context.Background(), f, testCfg(), "web",
		map[string]string{"IMG_NAME_DB": "postgres"})
	if res.State != StateError {
		t.Fatalf("State = %v, want error", res.State)
	}
	if want := `refusing to upgrade: variable "IMG_NAME_DB" is not a ctmgr-managed tag variable (naming convention: IMG_TAG or IMG_TAG_<SOMETHING>); nothing was changed`; res.Detail != want {
		t.Errorf("Detail = %q, want the exact non-convention refusal %q", res.Detail, want)
	}
	if len(f.ran) != 0 {
		t.Errorf("ran %v, want zero commands (preflight refusal)", f.ran)
	}
}

func TestUpgradeVarsPreflightCharsetErrorsRunZeroCommands(t *testing.T) {
	for name, vars := range map[string]map[string]string{
		"bad var name (dash)":      {"IMG_TAG": "1.3.0", "DB-TAG": "16.5"},
		"bad var name (dot)":       {"IMG_TAG": "1.3.0", "DB.TAG": "16.5"},
		"bad tag (space)":          {"IMG_TAG": "1.3 0", "IMG_TAG_DB": "16.5"},
		"bad tag (digest)":         {"IMG_TAG": "1.3.0", "IMG_TAG_DB": "sha256:abc"},
		"bad tag (empty)":          {"IMG_TAG": "1.3.0", "IMG_TAG_DB": ""},
		"bad var name (semicolon)": {"I;M": "1.3 0", "IMG_TAG_DB": "16.5"},
	} {
		f := newFakeRunner()
		res := UpgradeVars(context.Background(), f, testCfg(), "web", vars)
		if res.State != StateError {
			t.Errorf("%s: State = %v, want error", name, res.State)
		}
		if len(f.ran) != 0 {
			t.Errorf("%s: ran %v, want zero commands", name, f.ran)
		}
		if !strings.Contains(res.Detail, "refusing to upgrade:") ||
			!strings.Contains(res.Detail, "nothing was changed") {
			t.Errorf("%s: Detail %q missing the refusal framing", name, res.Detail)
		}
		if strings.Contains(name, "bad var") &&
			!strings.Contains(res.Detail, "invalid variable name") {
			t.Errorf("%s: Detail %q does not name the invalid variable", name, res.Detail)
		}
		if strings.Contains(name, "bad tag") &&
			!strings.Contains(res.Detail, "invalid tag") {
			t.Errorf("%s: Detail %q does not name the invalid tag", name, res.Detail)
		}
	}
}

func TestUpgradeVarsMissingVariableRunsZeroEdits(t *testing.T) {
	// The .env declares IMG_TAG but not IMG_TAG_DB: loud "nothing to
	// upgrade", and the flow stops right after the read (no snapshot, no
	// edits).
	f := newFakeRunner().
		expect(probeCmd, result(0, "compose.yml\n", "")).
		expect(catCmd, result(0, "IMG_TAG=1.2.3\n", ""))

	res := UpgradeVars(context.Background(), f, testCfg(), "web", multiVars)
	if res.State != StateError {
		t.Fatalf("State = %v, want error", res.State)
	}
	if want := "stack has no IMG_TAG_DB; nothing to upgrade (no IMG_TAG_DB assignment found in containers/web/.env)"; !strings.Contains(res.Detail, want) {
		t.Errorf("Detail %q missing the missing-variable message", res.Detail)
	}
	if want := []string{probeCmd, catCmd}; !reflect.DeepEqual(f.ran, want) {
		t.Errorf("ran = %v, want %v", f.ran, want)
	}
}

func TestUpgradeVarsCurrentTagCharsetGate(t *testing.T) {
	// A digest-pinned IMG_TAG_DB in the .env cannot be upgraded: the
	// current-value gate fires before anything is changed, naming the
	// variable.
	f := newFakeRunner().
		expect(probeCmd, result(0, "compose.yml\n", "")).
		expect(catCmd, result(0, "IMG_TAG=1.2.3\nIMG_TAG_DB=sha256:deadbeef\n", ""))

	res := UpgradeVars(context.Background(), f, testCfg(), "web", multiVars)
	if res.State != StateError {
		t.Fatalf("State = %v, want error", res.State)
	}
	for _, want := range []string{
		`the current IMG_TAG_DB "sha256:deadbeef" is not a valid tag`,
		"fix the .env manually first",
	} {
		if !strings.Contains(res.Detail, want) {
			t.Errorf("Detail %q missing %q", res.Detail, want)
		}
	}
	if res.From != "IMG_TAG=1.2.3, IMG_TAG_DB=sha256:deadbeef" {
		t.Errorf("From = %q, want the current per-var rendering", res.From)
	}
	if want := []string{probeCmd, catCmd}; !reflect.DeepEqual(f.ran, want) {
		t.Errorf("ran = %v, want %v", f.ran, want)
	}
}

func TestUpgradeVarsSnapshotFailureAbortsBeforeEdit(t *testing.T) {
	f := multiVarRunner().expect(snapCmd, result(1, "", "cp: permission denied"))
	res := UpgradeVars(context.Background(), f, testCfg(), "web", multiVars)
	if res.State != StateError {
		t.Fatalf("State = %v, want error", res.State)
	}
	if !strings.Contains(res.Detail, "could not snapshot") ||
		!strings.Contains(res.Detail, ".env was NOT modified") {
		t.Errorf("Detail %q missing the no-edit guarantee", res.Detail)
	}
	// The snapshot is the LAST command: no grep, no sed, no restore —
	// whatever the variable count.
	wantTail := []string{imagesCmd, snapCmd}
	if gotTail := f.ran[len(f.ran)-2:]; !reflect.DeepEqual(gotTail, wantTail) {
		t.Errorf("command tail = %v, want %v", gotTail, wantTail)
	}
}

func TestUpgradeVarsPullFailureRestoresAndCleansUp(t *testing.T) {
	f := multiVarRunner().expect(pullCmd, result(1, "", "manifest for postgres:16.5 not found"))
	res := UpgradeVars(context.Background(), f, testCfg(), "web", multiVars)
	if res.State != StateError {
		t.Fatalf("State = %v, want error", res.State)
	}
	for _, want := range []string{
		"pull failed — .env restored to IMG_TAG=1.2.3, IMG_TAG_DB=16.4, sidecar removed; stack untouched (old containers still running)",
		"manifest for postgres:16.5 not found",
	} {
		if !strings.Contains(res.Detail, want) {
			t.Errorf("Detail %q missing %q", res.Detail, want)
		}
	}
	for _, cmd := range f.ran {
		if strings.Contains(cmd, "up -d") {
			t.Errorf("command %q ran after a failed pull", cmd)
		}
	}
	wantTail := []string{dbSedCmd, pullCmd, restoreCmd, rmCmd}
	if gotTail := f.ran[len(f.ran)-4:]; !reflect.DeepEqual(gotTail, wantTail) {
		t.Errorf("command tail = %v, want %v", gotTail, wantTail)
	}
}

func TestUpgradeVarsFallbackHeuristic(t *testing.T) {
	// config --images is unavailable post-rewrite (old compose): the suffix
	// heuristic verifies BOTH requested tags against the running set.
	f := multiVarRunner().expect(imagesCmd, result(1, "", "unknown flag: --images"))

	res := UpgradeVars(context.Background(), f, testCfg(), "web", multiVars)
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

func TestUpgradeVarsFallbackHeuristicFails(t *testing.T) {
	// The fallback heuristic AND no running image for either requested tag:
	// verification failure naming both missing tags (in sorted-var order:
	// IMG_TAG's 1.3.0 first, IMG_TAG_DB's 16.5 second).
	f := multiVarRunner().
		expect(imagesCmd, result(1, "", "unknown flag: --images")).
		expect(psCmd, result(0, psJSON("redis:7"), ""))

	res := UpgradeVars(context.Background(), f, testCfg(), "web", multiVars)
	if res.State != StateError {
		t.Fatalf("State = %v, want error", res.State)
	}
	if !strings.Contains(res.Detail, "no running image ends in :1.3.0,16.5") {
		t.Errorf("Detail %q missing the fallback failure cause", res.Detail)
	}
	for _, cmd := range f.ran {
		if cmd == rmCmd {
			t.Errorf("the sidecar rm ran on a verification failure")
		}
	}
}

func TestUpgradeVarsEmptyMapRefuses(t *testing.T) {
	// Defensive: a caller passing no variables gets a loud refusal, not a
	// silent no-op upgrade.
	f := newFakeRunner()
	res := UpgradeVars(context.Background(), f, testCfg(), "web", map[string]string{})
	if res.State != StateError || len(f.ran) != 0 {
		t.Errorf("got State=%v ran=%v, want error with zero commands", res.State, f.ran)
	}
	if !strings.Contains(res.Detail, "no variables requested") {
		t.Errorf("Detail %q missing the no-variables message", res.Detail)
	}
}
