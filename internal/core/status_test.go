package core

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/epiclabs-cc/ctmgr/internal/ssh"
)

// statusFixture wires a fake runner for a two-stack scenario (web + api)
// with overridable per-stack probe answers.
type statusFixture struct {
	f *fakeRunner
}

func newStatusFixture() *statusFixture {
	fx := &statusFixture{f: newFakeRunner()}
	fx.f.expect("ls -1 'containers'", result(0, "web\napi\n", ""))
	for _, name := range []string{"web", "api"} {
		fx.f.expect(probeComposeCmd(name), result(0, "compose.yml\n", ""))
		fx.f.expect(catEnvCmd(name), result(0, "IMG_TAG=1.0\n", ""))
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
