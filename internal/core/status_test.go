package core

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/epiclabs-cc/ctmgr/internal/ssh"
)

// statusFixture wires a fake runner for a two-stack scenario (web + api)
// with overridable per-stack probe answers. Both stacks are single-var
// (compose references ${IMG_TAG} only) so the legacy rows stay the default.
type statusFixture struct {
	f *fakeRunner
}

func newStatusFixture() *statusFixture {
	fx := &statusFixture{f: newFakeRunner()}
	fx.f.expect("ls -1 'containers'", result(0, "web\napi\n", ""))
	for _, name := range []string{"web", "api"} {
		fx.f.expect(probeComposeCmd(name), result(0, "compose.yml\n", ""))
		fx.f.expect(catEnvCmd(name), result(0, "IMG_TAG=1.0\n", ""))
		fx.f.expect(usedVarsCommand("containers/"+name, "compose.yml"), result(0, "${IMG_TAG}\n", ""))
		fx.f.expect(psStackCmd(name), result(0, `[{"Service":"app","Image":"app:1.0","State":"running"}]`, ""))
	}
	return fx
}

func probeComposeCmd(name string) string {
	return "if [ -f " + ssh.QuotePOSIX("containers/"+name+"/compose.yml") +
		" ]; then echo compose.yml; elif [ -f " + ssh.QuotePOSIX("containers/"+name+"/docker-compose.yml") +
		" ]; then echo docker-compose.yml; fi"
}

func catEnvCmd(name string) string {
	return "cat " + ssh.QuotePOSIX("containers/"+name+"/.env")
}

func psStackCmd(name string) string {
	// The status probe lists ALL containers (ps -a, ADR-0003 amendment): a
	// deliberately stopped stack must be visible as its own state.
	return "cd " + ssh.QuotePOSIX("containers/"+name) +
		" && docker compose -f 'compose.yml' ps -a --format json"
}

func runStackStatuses(t *testing.T, fx *statusFixture, filter string) []StackStatus {
	t.Helper()
	statuses, err := StackStatuses(context.Background(), fx.f, testCfg(), filter)
	if err != nil {
		t.Fatalf("StackStatuses = %v, want nil", err)
	}
	return statuses
}

func findStatus(t *testing.T, statuses []StackStatus, name string) StackStatus {
	t.Helper()
	for _, s := range statuses {
		if s.Stack == name {
			return s
		}
	}
	t.Fatalf("no status for %q in %+v", name, statuses)
	return StackStatus{}
}

func TestStackStatusesHappyPath(t *testing.T) {
	// web runs the configured tag → OK; api runs an older tag → DRIFT.
	fx := newStatusFixture()
	fx.f.expect(catEnvCmd("api"), result(0, "IMG_TAG=2.0\n", ""))
	fx.f.expect(psStackCmd("api"), result(0, `[{"Service":"app","Image":"app:1.9","State":"running"}]`, ""))

	statuses := runStackStatuses(t, fx, "")
	if len(statuses) != 2 {
		t.Fatalf("statuses = %+v, want 2 rows", statuses)
	}

	web := findStatus(t, statuses, "web")
	if web.State != StateOK || web.ConfiguredTag != "1.0" || !web.Configured {
		t.Errorf("web = %+v, want OK with tag 1.0", web)
	}
	if web.ComposeFile != "compose.yml" {
		t.Errorf("web ComposeFile = %q, want compose.yml", web.ComposeFile)
	}
	if len(web.Running) != 1 || web.Running[0].Image != "app:1.0" {
		t.Errorf("web Running = %+v, want [app:1.0]", web.Running)
	}

	api := findStatus(t, statuses, "api")
	if api.State != StateDrift {
		t.Errorf("api State = %v, want DRIFT", api.State)
	}
	if !strings.Contains(api.Detail, ":2.0") {
		t.Errorf("api Detail = %q, want the configured tag mentioned", api.Detail)
	}
	if got := StatusExitCode(statuses, nil); got != 0 {
		t.Errorf("StatusExitCode = %d, want 0 (drift is informational)", got)
	}
}

func TestStackStatusesRegistryPortAndMultipleServices(t *testing.T) {
	// A registry-port image whose tag matches still counts as OK, and the
	// row carries every running service.
	fx := newStatusFixture()
	fx.f.expect(psStackCmd("web"),
		result(0, `[{"Service":"app","Image":"registry:5000/app:1.0","State":"running"},{"Service":"side","Image":"sidecar:9","State":"running"}]`, ""))

	statuses := runStackStatuses(t, fx, "")
	web := findStatus(t, statuses, "web")
	if web.State != StateOK {
		t.Errorf("web State = %v, want OK (registry-port image ends in :1.0)", web.State)
	}
	if len(web.Running) != 2 {
		t.Errorf("web Running = %+v, want 2 services", web.Running)
	}
}

func TestStackStatusesDigestPinnedIsDrift(t *testing.T) {
	// A digest-pinned running image can never match a plain configured tag;
	// the drift rule documents this consequence.
	fx := newStatusFixture()
	fx.f.expect(psStackCmd("web"), result(0, `[{"Service":"app","Image":"app@sha256:abc","State":"running"}]`, ""))

	statuses := runStackStatuses(t, fx, "")
	web := findStatus(t, statuses, "web")
	if web.State != StateDrift {
		t.Errorf("web State = %v, want DRIFT (digest never matches a tag)", web.State)
	}
	tags := web.RunningTags()
	if len(tags) != 1 || tags[0] != "sha256:abc" {
		t.Errorf("RunningTags = %v, want [sha256:abc] (digest shown as-is)", tags)
	}
}

func TestStackStatusesNothingRunningIsStopped(t *testing.T) {
	// Empty ps -a output: the project has never been deployed. That is its
	// own state (STOPPED, ADR-0003 amendment), never drift.
	fx := newStatusFixture()
	fx.f.expect(psStackCmd("web"), result(0, "", ""))

	statuses := runStackStatuses(t, fx, "")
	web := findStatus(t, statuses, "web")
	if web.State != StateStopped {
		t.Errorf("web State = %v, want STOPPED", web.State)
	}
	want := "no containers found for this project (run 'docker compose up -d' to deploy it)"
	if web.Detail != want {
		t.Errorf("web Detail = %q, want %q", web.Detail, want)
	}
	if got := StatusExitCode(statuses, nil); got != 0 {
		t.Errorf("StatusExitCode = %d, want 0 (stopped stacks are informational)", got)
	}
}

func TestStackStatusesExitedContainersAreStoppedWithLastImage(t *testing.T) {
	// Containers exist but none is running → STOPPED, with the last-run
	// image (first container compose reports) shown in the RUNNING column.
	fx := newStatusFixture()
	fx.f.expect(psStackCmd("web"), result(0,
		`[{"Service":"app","Image":"app:0.9","State":"exited"}]`, ""))

	statuses := runStackStatuses(t, fx, "")
	web := findStatus(t, statuses, "web")
	if web.State != StateStopped {
		t.Errorf("web State = %v, want STOPPED", web.State)
	}
	if len(web.Running) != 1 || web.Running[0].Image != "app:0.9" || web.Running[0].Service != "app" {
		t.Errorf("web Running = %+v, want the last-run image app:0.9", web.Running)
	}
	if _, tag := imageRepoTag("app:0.9"); !strings.Contains(web.Detail, tag) {
		t.Errorf("web Detail = %q, want the last image tag %q via imageRepoTag", web.Detail, tag)
	}
	if !strings.Contains(web.Detail, "stack stopped") {
		t.Errorf("web Detail = %q, want the stack-stopped explanation", web.Detail)
	}
}

func TestStackStatusesMixedRunningAndExitedIsDriftOverRunningOnly(t *testing.T) {
	// One running, one exited: the drift heuristic looks at the RUNNING set
	// only; the exited container must not rescue a running mismatch.
	fx := newStatusFixture()
	fx.f.expect(psStackCmd("web"), result(0,
		`[{"Service":"app","Image":"app:0.9","State":"running"},{"Service":"side","Image":"app:1.0","State":"exited"}]`, ""))

	statuses := runStackStatuses(t, fx, "")
	web := findStatus(t, statuses, "web")
	if web.State != StateDrift {
		t.Errorf("web State = %v, want DRIFT (the running image mismatches; the exited match is ignored)", web.State)
	}
	if len(web.Running) != 1 || web.Running[0].Image != "app:0.9" {
		t.Errorf("web Running = %+v, want only the running container", web.Running)
	}

	// Same scenario, but the running image matches → OK.
	fx = newStatusFixture()
	fx.f.expect(psStackCmd("web"), result(0,
		`[{"Service":"app","Image":"app:1.0","State":"running"},{"Service":"side","Image":"app:0.9","State":"exited"}]`, ""))
	statuses = runStackStatuses(t, fx, "")
	web = findStatus(t, statuses, "web")
	if web.State != StateOK {
		t.Errorf("web State = %v, want OK (running image matches)", web.State)
	}
}

func TestStackStatusesUnknownStateIsNotRunning(t *testing.T) {
	// A container that reports no State field is treated as NOT running
	// (documented choice): a stopped-looking stack must not claim a healthy
	// running set status cannot see.
	fx := newStatusFixture()
	fx.f.expect(psStackCmd("web"), result(0,
		`[{"Service":"app","Image":"app:1.0"},{"Service":"side","Image":"sidecar:9","State":"exited"}]`, ""))

	statuses := runStackStatuses(t, fx, "")
	web := findStatus(t, statuses, "web")
	if web.State != StateStopped {
		t.Errorf("web State = %v, want STOPPED (unknown State is not running)", web.State)
	}
	if !strings.Contains(web.Detail, "; 1 container(s) report no state (treated as not running)") {
		t.Errorf("web Detail = %q, want the unknown-state note", web.Detail)
	}
	if len(web.Running) != 1 || web.Running[0].Image != "app:1.0" {
		t.Errorf("web Running = %+v, want the first container as the last-run image", web.Running)
	}
}

func TestStackStatusesPSACommandContract(t *testing.T) {
	// The status probe MUST list ALL containers (ps -a): a deliberately
	// stopped stack must be visible as STOPPED, not hidden as drift.
	want := "cd 'containers/web' && docker compose -f 'compose.yml' ps -a --format json"
	if got := psStackCmd("web"); got != want {
		t.Errorf("psStackCmd = %q, want %q (ps -a contract)", got, want)
	}
	// And StackStatuses actually issues that exact command.
	fx := newStatusFixture()
	runStackStatuses(t, fx, "web")
	for _, ran := range fx.f.ran {
		if strings.Contains(ran, "docker compose") && strings.Contains(ran, "ps") && !strings.Contains(ran, "ps -a") {
			t.Errorf("status issued a non-ps -a compose ps: %q", ran)
		}
	}
}

func TestStackStatusesUnconfiguredStillShowsRunning(t *testing.T) {
	// No IMG_TAG: the row is UNCONFIGURED but the compose ps probe still
	// runs and its images are shown.
	fx := newStatusFixture()
	fx.f.expect(catEnvCmd("web"), result(1, "", "cat: containers/web/.env: No such file or directory"))

	statuses := runStackStatuses(t, fx, "")
	web := findStatus(t, statuses, "web")
	if web.State != StateUnconfigured {
		t.Errorf("web State = %v, want UNCONFIGURED", web.State)
	}
	if len(web.Running) != 1 || web.Running[0].Image != "app:1.0" {
		t.Errorf("web Running = %+v, want the running images anyway", web.Running)
	}
	if !strings.Contains(web.Detail, "IMG_TAG") {
		t.Errorf("web Detail = %q, want the IMG_TAG explanation", web.Detail)
	}
	if got := StatusExitCode(statuses, nil); got != 1 {
		t.Errorf("StatusExitCode = %d, want 1 (an unconfigured stack violates the documented convention)", got)
	}
}

func TestStackStatusesEmptyEnvIsUnconfigured(t *testing.T) {
	// .env present but no IMG_TAG → same unconfigured outcome.
	fx := newStatusFixture()
	fx.f.expect(catEnvCmd("web"), result(0, "OTHER=1\n", ""))

	statuses := runStackStatuses(t, fx, "")
	if s := findStatus(t, statuses, "web"); s.State != StateUnconfigured {
		t.Errorf("web State = %v, want UNCONFIGURED", s.State)
	}
}

func TestStackStatusesProbeErrorIsolatesTheRow(t *testing.T) {
	// A failing probe on web must not stop api from being probed.
	fx := newStatusFixture()
	fx.f.expectErr(psStackCmd("web"), errors.New("connection reset"))

	statuses := runStackStatuses(t, fx, "")
	web := findStatus(t, statuses, "web")
	if web.State != StateError || !strings.Contains(web.Detail, "connection reset") {
		t.Errorf("web = %+v, want StateError with the transport error", web)
	}
	api := findStatus(t, statuses, "api")
	if api.State != StateOK {
		t.Errorf("api State = %v, want OK (probing continued)", api.State)
	}
	if got := StatusExitCode(statuses, nil); got != 1 {
		t.Errorf("StatusExitCode = %d, want 1", got)
	}
}

func TestStackStatusesTruncatedProbeIsErrorRow(t *testing.T) {
	fx := newStatusFixture()
	fx.f.expect(psStackCmd("web"), ssh.Result{ExitCode: 0, Stdout: `{"Service":"app"`, Truncated: true})

	statuses := runStackStatuses(t, fx, "")
	web := findStatus(t, statuses, "web")
	if web.State != StateError || !strings.Contains(web.Detail, "truncated") {
		t.Errorf("web = %+v, want StateError mentioning truncation", web)
	}
	if len(web.Running) != 0 {
		t.Errorf("web Running = %+v, want empty (never partial data)", web.Running)
	}
}

func TestStackStatusesEnvErrorIsErrorRow(t *testing.T) {
	fx := newStatusFixture()
	fx.f.expect(catEnvCmd("web"), result(1, "", "cat: containers/web/.env: Permission denied"))

	statuses := runStackStatuses(t, fx, "")
	web := findStatus(t, statuses, "web")
	if web.State != StateError || !strings.Contains(web.Detail, "Permission denied") {
		t.Errorf("web = %+v, want StateError with the cat failure", web)
	}
}

func TestStackStatusesFilter(t *testing.T) {
	fx := newStatusFixture()
	fx.f.expect(catEnvCmd("api"), result(0, "IMG_TAG=2.0\n", ""))

	statuses := runStackStatuses(t, fx, "api")
	if len(statuses) != 1 || statuses[0].Stack != "api" {
		t.Fatalf("statuses = %+v, want only api", statuses)
	}
	// Only api's probes (plus the ls and its compose probe) should have run;
	// web's probes must be absent.
	ran := strings.Join(fx.f.ran, "\n")
	if strings.Contains(ran, catEnvCmd("web")) || strings.Contains(ran, psStackCmd("web")) {
		t.Errorf("web was probed despite the filter:\n%s", ran)
	}
}

func TestStackStatusesFilterNoMatch(t *testing.T) {
	fx := newStatusFixture()
	_, err := StackStatuses(context.Background(), fx.f, testCfg(), "nope")
	if err == nil || !strings.Contains(err.Error(), "nope") {
		t.Errorf("err = %v, want a stack-not-found error naming the filter", err)
	}
}

func TestStackStatusesStacksDirMissing(t *testing.T) {
	fx := newStatusFixture()
	fx.f.results["ls -1 'containers'"] = result(2, "", "ls: cannot access 'containers': No such file or directory")

	_, err := StackStatuses(context.Background(), fx.f, testCfg(), "")
	if !errors.Is(err, ErrStacksDirMissing) {
		t.Errorf("err = %v, want ErrStacksDirMissing", err)
	}
	if got := StatusExitCode(nil, err); got != 1 {
		t.Errorf("StatusExitCode = %d, want 1 on error", got)
	}
}

func TestStackStatusesEmptyStacksDirIsValid(t *testing.T) {
	fx := newStatusFixture()
	fx.f.results["ls -1 'containers'"] = result(0, "", "")

	statuses, err := StackStatuses(context.Background(), fx.f, testCfg(), "")
	if err != nil {
		t.Fatalf("StackStatuses = %v, want nil for an empty stacks dir", err)
	}
	if len(statuses) != 0 {
		t.Errorf("statuses = %+v, want empty", statuses)
	}
	if got := StatusExitCode(statuses, nil); got != 0 {
		t.Errorf("StatusExitCode = %d, want 0 (no stacks, no violations)", got)
	}
}

func TestStatusExitCodeMatrix(t *testing.T) {
	tests := []struct {
		name     string
		statuses []StackStatus
		err      error
		want     int
	}{
		{"error", nil, errors.New("boom"), 1},
		{"empty ok", nil, nil, 0},
		{"all ok", []StackStatus{{State: StateOK}}, nil, 0},
		{"drift only", []StackStatus{{State: StateOK}, {State: StateDrift}}, nil, 0},
		{"stopped", []StackStatus{{State: StateOK}, {State: StateStopped}}, nil, 0},
		{"all stopped", []StackStatus{{State: StateStopped}}, nil, 0},
		{"unconfigured", []StackStatus{{State: StateOK}, {State: StateUnconfigured}}, nil, 1},
		{"error row", []StackStatus{{State: StateOK}, {State: StateError}}, nil, 1},
		{"all bad", []StackStatus{{State: StateUnconfigured}, {State: StateError}}, nil, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := StatusExitCode(tt.statuses, tt.err); got != tt.want {
				t.Errorf("StatusExitCode = %d, want %d", got, tt.want)
			}
		})
	}
}

// multiVarEnv is .env content for the multi-var fixture stacks.
const multiVarEnv = "IMG_TAG_DB=16.4\nIMG_TAG=1.2.3\nIMG_TAG_REDIS=7\n"

// multiVarVars is the compose-variable scan output for it (three
// references, one duplicated — the exact lines grep -oE prints).
const multiVarVars = "${IMG_TAG}\n${IMG_TAG_DB}\n${IMG_TAG_REDIS}\n${IMG_TAG}\n"

// expectMultiVarStack re-cans the web fixture as a three-variable stack.
func expectMultiVarStack(fx *statusFixture, env, vars, psOut string) {
	fx.f.results[catEnvCmd("web")] = result(0, env, "")
	fx.f.results[usedVarsCommand("containers/web", "compose.yml")] = result(0, vars, "")
	fx.f.results[psStackCmd("web")] = result(0, psOut, "")
}

func TestStackStatusesPerVarSatisfactionMatrix(t *testing.T) {
	// Mixed: IMG_TAG and IMG_TAG_DB satisfied, IMG_TAG_REDIS stale → DRIFT with the
	// summary naming the unsatisfied variable; per-var lines beyond IMG_TAG.
	fx := newStatusFixture()
	expectMultiVarStack(fx, multiVarEnv, multiVarVars,
		`[{"Service":"app","Image":"app:1.2.3","State":"running"},{"Service":"db","Image":"db:16.4","State":"running"}]`)

	web := findStatus(t, runStackStatuses(t, fx, ""), "web")
	if web.State != StateDrift {
		t.Fatalf("web State = %v, want DRIFT (IMG_TAG_REDIS=7 unsatisfied)", web.State)
	}
	if web.Detail != "no running image ends in :7 (IMG_TAG_REDIS)" {
		t.Errorf("web Detail = %q, want the unsatisfied-variable summary", web.Detail)
	}
	wantSatisfied := map[string]bool{"IMG_TAG": true, "IMG_TAG_DB": true, "IMG_TAG_REDIS": false}
	for name, want := range wantSatisfied {
		if got, ok := web.VarSatisfied[name]; !ok || got != want {
			t.Errorf("web VarSatisfied[%s] = %v, %v; want %v", name, got, ok, want)
		}
	}
	wantLines := []string{
		"IMG_TAG_DB=16.4: satisfied",
		"IMG_TAG_REDIS=7: no running image ends in :7",
	}
	if len(web.VarDetails) != len(wantLines) {
		t.Fatalf("web VarDetails = %v, want %v", web.VarDetails, wantLines)
	}
	for i, line := range wantLines {
		if web.VarDetails[i] != line {
			t.Errorf("web VarDetails[%d] = %q, want %q", i, web.VarDetails[i], line)
		}
	}
	// IMG_TAG is tracked, so the CONFIGURED semantic is the IMG_TAG value.
	if web.ConfiguredTag != "1.2.3" || !web.Configured {
		t.Errorf("web ConfiguredTag/Configured = %q/%v, want 1.2.3/true", web.ConfiguredTag, web.Configured)
	}
	if got := StatusExitCode([]StackStatus{web}, nil); got != 0 {
		t.Errorf("StatusExitCode = %d, want 0 (drift is informational)", got)
	}

	// All satisfied → OK with an empty Detail and the per-var lines kept.
	fx = newStatusFixture()
	expectMultiVarStack(fx, multiVarEnv, multiVarVars,
		`[{"Service":"app","Image":"app:1.2.3","State":"running"},{"Service":"db","Image":"db:16.4","State":"running"},{"Service":"redis","Image":"redis:7","State":"running"}]`)
	web = findStatus(t, runStackStatuses(t, fx, ""), "web")
	if web.State != StateOK {
		t.Fatalf("web State = %v, want OK (every tracked var satisfied)", web.State)
	}
	if web.Detail != "" {
		t.Errorf("web Detail = %q, want empty on OK", web.Detail)
	}
	for name, want := range map[string]bool{"IMG_TAG": true, "IMG_TAG_DB": true, "IMG_TAG_REDIS": true} {
		if got := web.VarSatisfied[name]; got != want {
			t.Errorf("web VarSatisfied[%s] = %v, want %v", name, got, want)
		}
	}
	if len(web.VarDetails) != 2 || web.VarDetails[0] != "IMG_TAG_DB=16.4: satisfied" || web.VarDetails[1] != "IMG_TAG_REDIS=7: satisfied" {
		t.Errorf("web VarDetails = %v, want the two satisfied lines beyond IMG_TAG", web.VarDetails)
	}
}

func TestStackStatusesReferencedButUndefinedIsANote(t *testing.T) {
	// compose references ${IMG_TAG_DB} but .env does not define it: the stack is
	// still tracked via IMG_TAG (the pure single-var row), and the missing
	// variable is an informational Note, not unconfigured.
	fx := newStatusFixture()
	expectMultiVarStack(fx, "IMG_TAG=1.0\n", "${IMG_TAG}\n${IMG_TAG_DB}\n",
		`[{"Service":"app","Image":"app:1.0","State":"running"}]`)

	web := findStatus(t, runStackStatuses(t, fx, ""), "web")
	if web.State != StateOK || !web.Configured {
		t.Fatalf("web = %+v, want OK (tracked via IMG_TAG)", web)
	}
	if web.Note != "compose references ${IMG_TAG_DB} but .env does not define it" {
		t.Errorf("web Note = %q, want the referenced-but-undefined note", web.Note)
	}
	if len(web.TrackedVars) != 1 || web.TrackedVars[0] != "IMG_TAG" {
		t.Errorf("web TrackedVars = %v, want [IMG_TAG]", web.TrackedVars)
	}
	if len(web.VarDetails) != 0 {
		t.Errorf("web VarDetails = %v, want none (pure-IMG_TAG compat)", web.VarDetails)
	}

	// Several referenced-but-undefined variables: the plural wording.
	fx = newStatusFixture()
	expectMultiVarStack(fx, "IMG_TAG=1.0\n", "${IMG_TAG}\n${IMG_TAG_DB}\n${IMG_TAG_REDIS}\n",
		`[{"Service":"app","Image":"app:1.0","State":"running"}]`)
	web = findStatus(t, runStackStatuses(t, fx, ""), "web")
	want := "compose references ${IMG_TAG_DB}, ${IMG_TAG_REDIS} but .env does not define them"
	if web.Note != want {
		t.Errorf("web Note = %q, want %q", web.Note, want)
	}
}

func TestStackStatusesUsedVarsFailureFallsBackToIMGTagOnly(t *testing.T) {
	// A failed compose-variable scan (transport or grep error) is the ONE
	// soft failure: the row is computed IMG_TAG-only (the v0.1.x semantic)
	// and the Note says so. An old compose file that references no variables
	// keeps working.
	for name, setup := range map[string]func(fx *statusFixture){
		"transport error": func(fx *statusFixture) {
			fx.f.expectErr(usedVarsCommand("containers/web", "compose.yml"), errors.New("connection reset"))
		},
		"grep error": func(fx *statusFixture) {
			fx.f.expect(usedVarsCommand("containers/web", "compose.yml"), result(2, "", "grep: can't open"))
		},
		"truncated": func(fx *statusFixture) {
			fx.f.expect(usedVarsCommand("containers/web", "compose.yml"),
				ssh.Result{ExitCode: 0, Stdout: "${IMG", Truncated: true})
		},
	} {
		t.Run(name, func(t *testing.T) {
			fx := newStatusFixture()
			setup(fx)
			web := findStatus(t, runStackStatuses(t, fx, ""), "web")
			if web.State != StateOK {
				t.Fatalf("web State = %v, want OK via the IMG_TAG-only fallback", web.State)
			}
			if !web.Configured || web.ConfiguredTag != "1.0" {
				t.Errorf("web Configured/ConfiguredTag = %v/%q, want true/1.0", web.Configured, web.ConfiguredTag)
			}
			if web.Note == "" || !strings.Contains(web.Note, "compose variable probe failed") {
				t.Errorf("web Note = %q, want the fallback note", web.Note)
			}
			if len(web.VarDetails) != 0 {
				t.Errorf("web VarDetails = %v, want none on the fallback", web.VarDetails)
			}
		})
	}
}

func TestStackStatusesNoTrackedVarsIsUnconfigured(t *testing.T) {
	// Case 1: IMG_TAG is set in .env but the compose file references no
	// ${VAR} at all — nothing to compare against (the multi-var era's
	// UNCONFIGURED, exit 1).
	fx := newStatusFixture()
	expectMultiVarStack(fx, "IMG_TAG=1.0\n", "", `[{"Service":"app","Image":"app:1.0","State":"running"}]`)
	web := findStatus(t, runStackStatuses(t, fx, ""), "web")
	if web.State != StateUnconfigured {
		t.Fatalf("web State = %v, want UNCONFIGURED (zero tracked vars)", web.State)
	}
	want := "no tracked variables: containers/web/compose.yml references no ${VAR} that .env defines (IMG_TAG is set but unused by the compose file) — nothing to compare the running images against"
	if web.Detail != want {
		t.Errorf("web Detail = %q, want %q", web.Detail, want)
	}
	if web.Configured || len(web.TrackedVars) != 0 {
		t.Errorf("web Configured/TrackedVars = %v/%v, want false/empty", web.Configured, web.TrackedVars)
	}
	if got := StatusExitCode([]StackStatus{web}, nil); got != 1 {
		t.Errorf("StatusExitCode = %d, want 1 (unconfigured)", got)
	}

	// Case 2: the classic form — compose references ${IMG_TAG} but .env has
	// no IMG_TAG assignment. Legacy detail + the referenced-but-undefined
	// note.
	fx = newStatusFixture()
	expectMultiVarStack(fx, "PORT=8080\n", "${IMG_TAG}\n", `[{"Service":"app","Image":"app:1.0","State":"running"}]`)
	web = findStatus(t, runStackStatuses(t, fx, ""), "web")
	if web.State != StateUnconfigured {
		t.Fatalf("web State = %v, want UNCONFIGURED (IMG_TAG referenced, undefined)", web.State)
	}
	if web.Detail != "no IMG_TAG in containers/web/.env — nothing to compare the running images against" {
		t.Errorf("web Detail = %q, want the legacy no-IMG_TAG wording", web.Detail)
	}
	if web.Note != "compose references ${IMG_TAG} but .env does not define it" {
		t.Errorf("web Note = %q, want the referenced-but-undefined note", web.Note)
	}
}

func TestStackStatusesDBOnlyStackIsConfiguredViaDBTag(t *testing.T) {
	// The multi-var semantic (ADR-0003 amendment): a stack driven by IMG_TAG_DB
	// alone — no IMG_TAG anywhere — is CONFIGURED, and its drift is computed
	// against IMG_TAG_DB.
	fx := newStatusFixture()
	expectMultiVarStack(fx, "IMG_TAG_DB=16.4\n", "${IMG_TAG_DB}\n",
		`[{"Service":"db","Image":"registry:5000/db:16.4","State":"running"}]`)

	web := findStatus(t, runStackStatuses(t, fx, ""), "web")
	if web.State != StateOK {
		t.Fatalf("web State = %v, want OK (IMG_TAG_DB satisfied)", web.State)
	}
	if !web.Configured {
		t.Errorf("web Configured = false, want true (one tracked var, no IMG_TAG)")
	}
	if web.ConfiguredTag != "" {
		t.Errorf("web ConfiguredTag = %q, want empty (no IMG_TAG)", web.ConfiguredTag)
	}
	if len(web.TrackedVars) != 1 || web.TrackedVars[0] != "IMG_TAG_DB" || web.VarValues["IMG_TAG_DB"] != "16.4" {
		t.Errorf("web TrackedVars/VarValues = %v/%v, want [IMG_TAG_DB]/16.4", web.TrackedVars, web.VarValues)
	}
	if len(web.VarDetails) != 1 || web.VarDetails[0] != "IMG_TAG_DB=16.4: satisfied" {
		t.Errorf("web VarDetails = %v, want [IMG_TAG_DB=16.4: satisfied] (all tracked vars when IMG_TAG absent)", web.VarDetails)
	}

	// The IMG_TAG_DB value stale → DRIFT with the per-var detail naming it.
	fx = newStatusFixture()
	expectMultiVarStack(fx, "IMG_TAG_DB=16.5\n", "${IMG_TAG_DB}\n",
		`[{"Service":"db","Image":"registry:5000/db:16.4","State":"running"}]`)
	web = findStatus(t, runStackStatuses(t, fx, ""), "web")
	if web.State != StateDrift {
		t.Fatalf("web State = %v, want DRIFT", web.State)
	}
	if web.Detail != "no running image ends in :16.5 (IMG_TAG_DB)" {
		t.Errorf("web Detail = %q, want the IMG_TAG_DB summary", web.Detail)
	}
	if len(web.VarDetails) != 1 || web.VarDetails[0] != "IMG_TAG_DB=16.5: no running image ends in :16.5" {
		t.Errorf("web VarDetails = %v, want the unsatisfied IMG_TAG_DB line", web.VarDetails)
	}
}

func TestStackStatusesEmptyValuedTrackedVarIsNotedNotDrift(t *testing.T) {
	// A tracked var with an empty .env value cannot participate: noted in
	// the per-var line, and never a drift cause by itself (the multi-var
	// path).
	fx := newStatusFixture()
	expectMultiVarStack(fx, "IMG_TAG=1.0\nIMG_TAG_DB=\n", "${IMG_TAG}\n${IMG_TAG_DB}\n",
		`[{"Service":"app","Image":"app:1.0","State":"running"}]`)

	web := findStatus(t, runStackStatuses(t, fx, ""), "web")
	if web.State != StateOK {
		t.Fatalf("web State = %v, want OK (the empty value is noted, not failed)", web.State)
	}
	if got, ok := web.VarSatisfied["IMG_TAG_DB"]; ok && got {
		t.Errorf("web VarSatisfied[IMG_TAG_DB] = %v, want false (empty value)", got)
	}
	if len(web.VarDetails) != 1 || web.VarDetails[0] != "IMG_TAG_DB=: no value in .env (cannot check drift)" {
		t.Errorf("web VarDetails = %v, want the cannot-check line", web.VarDetails)
	}
}

func TestStackStatusesTandoorShapeIsUnconfiguredWithConventionNote(t *testing.T) {
	// The tandoor regression (the real stack that motivated the convention):
	// compose references ONLY image-NAME variables (IMG_NAME_*) that .env
	// defines. Before the convention these were "tracked" with names like
	// DB_TAG and manufactured permanent false drift (an image NAME never
	// matches a tag suffix); under the convention the stack is UNCONFIGURED
	// — noted, actionable, never drift, and the host fails its convention
	// check (exit 1) so the naming fix is visible.
	fx := newStatusFixture()
	expectMultiVarStack(fx, "IMG_NAME_WEB=tandoor/recipes\nIMG_NAME_DB=postgres:16\n",
		"${IMG_NAME_WEB}\n${IMG_NAME_DB}\n",
		`[{"Service":"web","Image":"tandoor/recipes","State":"running"},{"Service":"db","Image":"postgres:16","State":"running"}]`)

	web := findStatus(t, runStackStatuses(t, fx, ""), "web")
	if web.State != StateUnconfigured {
		t.Fatalf("web State = %v, want UNCONFIGURED (no IMG_TAG* var exists)", web.State)
	}
	if web.Configured || len(web.TrackedVars) != 0 || len(web.VarDetails) != 0 {
		t.Errorf("web = configured=%v tracked=%v details=%v, want unconfigured with no per-var claims",
			web.Configured, web.TrackedVars, web.VarDetails)
	}
	// Both referenced+defined non-convention vars are noted, in sorted order.
	want := "IMG_NAME_DB: not tracked (naming convention: IMG_TAG*)\nIMG_NAME_WEB: not tracked (naming convention: IMG_TAG*)"
	if web.Note != want {
		t.Errorf("web Note = %q, want the two convention notes", web.Note)
	}
	if web.Detail == "" || !strings.Contains(web.Detail, "none is named IMG_TAG or IMG_TAG_<SUFFIX>") {
		t.Errorf("web Detail = %q, want the actionable convention wording", web.Detail)
	}
	// The running images are still shown (the row is informative, not blank).
	if len(web.Running) != 2 {
		t.Errorf("web Running = %v, want both images", web.Running)
	}
	if got := StatusExitCode([]StackStatus{web}, nil); got != 1 {
		t.Errorf("StatusExitCode = %d, want 1 (an unconfigured stack violates the documented convention)", got)
	}
}

func TestStackStatusesTrackedVarWithUntrackedNeighborsNotedNotDrift(t *testing.T) {
	// Mixed shape: IMG_TAG tracked (and satisfied) while IMG_NAME_DB is
	// referenced+defined but outside the convention — the stack stays OK and
	// the image NAME is only a Note, never a drift cause (its value could
	// never match a tag suffix).
	fx := newStatusFixture()
	expectMultiVarStack(fx, "IMG_TAG=1.0\nIMG_NAME_DB=postgres:16\n",
		"${IMG_TAG}\n${IMG_NAME_DB}\n",
		`[{"Service":"app","Image":"app:1.0","State":"running"}]`)

	web := findStatus(t, runStackStatuses(t, fx, ""), "web")
	if web.State != StateOK {
		t.Fatalf("web State = %v, want OK (IMG_NAME_DB is noted, never drift)", web.State)
	}
	if web.Note != "IMG_NAME_DB: not tracked (naming convention: IMG_TAG*)" {
		t.Errorf("web Note = %q, want the IMG_NAME_DB convention note", web.Note)
	}
	if len(web.TrackedVars) != 1 || web.TrackedVars[0] != "IMG_TAG" {
		t.Errorf("web TrackedVars = %v, want [IMG_TAG] only", web.TrackedVars)
	}
	if len(web.VarDetails) != 0 {
		t.Errorf("web VarDetails = %v, want none (pure-IMG_TAG compat row)", web.VarDetails)
	}
}

func TestStackStatusesPureIMGTagEmptyValueKeepsLegacyDrift(t *testing.T) {
	// Single-var compat: an empty IMG_TAG value drifts exactly as v0.1.x did
	// (no running image ends in ":") — the legacy path is byte-identical,
	// including this degenerate case.
	fx := newStatusFixture()
	expectMultiVarStack(fx, "IMG_TAG=\n", "${IMG_TAG}\n", `[{"Service":"app","Image":"app:1.0","State":"running"}]`)

	web := findStatus(t, runStackStatuses(t, fx, ""), "web")
	if web.State != StateDrift {
		t.Fatalf("web State = %v, want DRIFT (legacy empty-tag behavior)", web.State)
	}
	if web.Detail != "no running image ends in :" {
		t.Errorf("web Detail = %q, want the legacy wording", web.Detail)
	}
	if len(web.VarDetails) != 0 {
		t.Errorf("web VarDetails = %v, want none (pure-IMG_TAG compat)", web.VarDetails)
	}
}

func TestStackStatusesMultiVarStoppedRowHasNoPerVarClaim(t *testing.T) {
	// STOPPED takes precedence for a multi-var stack too: no per-var drift
	// is claimed, the last-image detail is the v0.1.x amendment's wording.
	fx := newStatusFixture()
	expectMultiVarStack(fx, multiVarEnv, multiVarVars,
		`[{"Service":"app","Image":"app:0.9","State":"exited"}]`)

	web := findStatus(t, runStackStatuses(t, fx, ""), "web")
	if web.State != StateStopped {
		t.Fatalf("web State = %v, want STOPPED (takes precedence)", web.State)
	}
	if web.Detail != "no running containers (stack stopped); last image: 0.9" {
		t.Errorf("web Detail = %q, want the last-image wording", web.Detail)
	}
	if len(web.VarDetails) != 0 {
		t.Errorf("web VarDetails = %v, want none (no per-var claim on a stopped stack)", web.VarDetails)
	}
}
