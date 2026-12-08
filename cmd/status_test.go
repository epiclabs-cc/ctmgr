package cmd

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/epiclabs-cc/ctmgr/internal/core"
	"github.com/epiclabs-cc/ctmgr/internal/ssh"
)

// statusFixture wires a fakeRunner for the status cmd: two stacks (web, api)
// with canned probes, overridable per command. The ps probe is the status
// command's contract: `ps -a --format json` (ADR-0003 amendment — a
// deliberately stopped stack must be visible as its own state), and running
// fixtures carry compose's "State":"running".
func statusFixture() *fakeRunner {
	f := &fakeRunner{results: map[string]ssh.Result{}}
	f.results["ls -1 'containers'"] = ssh.Result{Stdout: "web\napi\n", ExitCode: 0}
	for _, name := range []string{"web", "api"} {
		f.results["if [ -f "+ssh.QuotePOSIX("containers/"+name+"/compose.yml")+
			" ]; then echo compose.yml; elif [ -f "+ssh.QuotePOSIX("containers/"+name+"/docker-compose.yml")+
			" ]; then echo docker-compose.yml; fi"] = ssh.Result{Stdout: "compose.yml\n", ExitCode: 0}
		f.results["cat "+ssh.QuotePOSIX("containers/"+name+"/.env")] = ssh.Result{Stdout: "IMG_TAG=1.0\n", ExitCode: 0}
		f.results[psStackKey(name)] =
			ssh.Result{Stdout: `[{"Service":"app","Image":"app:1.0","State":"running"}]`, ExitCode: 0}
	}
	return f
}

// psStackKey is the exact status-probe command for one stack (the fixture
// key and the real command must match byte for byte).
func psStackKey(name string) string {
	return "cd " + ssh.QuotePOSIX("containers/"+name) +
		" && docker compose -f 'compose.yml' ps -a --format json"
}

func TestRunStatusTableHappyPath(t *testing.T) {
	f := statusFixture()
	// api runs an older tag → drift, which is informational (exit stays 0).
	f.results["cat "+ssh.QuotePOSIX("containers/api/.env")] = ssh.Result{Stdout: "IMG_TAG=2.0\n", ExitCode: 0}
	f.results[psStackKey("api")] =
		ssh.Result{Stdout: `[{"Service":"app","Image":"app:1.9","State":"running"}]`, ExitCode: 0}

	var out strings.Builder
	err := runStatusTable(context.Background(), fakeCfg(), f, "", &out)

	if err != nil {
		t.Fatalf("runStatusTable = %v, want nil (OK + drift)", err)
	}
	got := out.String()
	for _, want := range []string{
		"STACK", "CONFIGURED", "RUNNING", "STATE",
		"web", "1.0", "OK",
		"api", "2.0", "1.9", "DRIFT",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("output %q: missing %q", got, want)
		}
	}
}

func TestRunStatusTableUnconfiguredExitsOne(t *testing.T) {
	// web has no .env: its row shows UNCONFIGURED with the running images
	// still listed, and the command exits 1.
	f := statusFixture()
	f.results["cat "+ssh.QuotePOSIX("containers/web/.env")] = ssh.Result{
		ExitCode: 1, Stderr: "cat: containers/web/.env: No such file or directory"}

	var out strings.Builder
	err := runStatusTable(context.Background(), fakeCfg(), f, "", &out)

	var ee ExitError
	if !errors.As(err, &ee) {
		t.Fatalf("runStatusTable = %v (%T), want ExitError", err, err)
	}
	if ee.Code != 1 {
		t.Errorf("ExitError.Code = %d, want 1", ee.Code)
	}
	got := out.String()
	if !strings.Contains(got, "UNCONFIGURED") || !strings.Contains(got, "1.0") {
		t.Errorf("output %q: want the UNCONFIGURED row with its running tag", got)
	}
	if !strings.Contains(got, "IMG_TAG") {
		t.Errorf("output %q: want the detail line naming IMG_TAG", got)
	}
}

func TestRunStatusTableErrorRowDoesNotStopOthers(t *testing.T) {
	// api's compose ps probe failing (the fake errors on a missing command)
	// → ERROR row + exit 1; web is still probed and stays OK.
	f := statusFixture()
	delete(f.results, psStackKey("api"))

	var out strings.Builder
	err := runStatusTable(context.Background(), fakeCfg(), f, "", &out)

	var ee ExitError
	if !errors.As(err, &ee) || ee.Code != 1 {
		t.Fatalf("runStatusTable = %v, want ExitError{1}", err)
	}
	got := out.String()
	if !strings.Contains(got, "web") || !strings.Contains(got, "OK") {
		t.Errorf("output %q: web row should still be OK", got)
	}
	if !strings.Contains(got, "ERROR") || !strings.Contains(got, "api") {
		t.Errorf("output %q: api row should be ERROR", got)
	}
}

func TestRunStatusTableFilter(t *testing.T) {
	f := statusFixture()
	var out strings.Builder
	if err := runStatusTable(context.Background(), fakeCfg(), f, "api", &out); err != nil {
		t.Fatalf("runStatusTable = %v, want nil", err)
	}
	got := out.String()
	if !strings.Contains(got, "api") {
		t.Errorf("output %q: missing the api row", got)
	}
	if strings.Contains(got, "web") {
		t.Errorf("output %q: web must be filtered out", got)
	}
	// web's probes must never have run.
	ran := strings.Join(f.ran, "\n")
	if strings.Contains(ran, "cat "+ssh.QuotePOSIX("containers/web/.env")) {
		t.Errorf("web was probed despite --stack api:\n%s", ran)
	}
}

func TestRunStatusTableFilterNoMatch(t *testing.T) {
	f := statusFixture()
	var out strings.Builder
	err := runStatusTable(context.Background(), fakeCfg(), f, "nope", &out)

	if err == nil || strings.Contains(err.Error(), "ExitError") {
		t.Fatalf("runStatusTable = %v, want the stack-not-found error", err)
	}
	if !strings.Contains(err.Error(), "nope") {
		t.Errorf("err = %v, want the filter named", err)
	}
}

func TestRunStatusTableStacksDirMissingHint(t *testing.T) {
	// A missing stacks dir prints the actionable host-check hint and exits 1
	// — it must not surface as a bare Go error.
	f := statusFixture()
	f.results["ls -1 'containers'"] = ssh.Result{
		ExitCode: 2, Stderr: "ls: cannot access 'containers': No such file or directory"}

	var out strings.Builder
	err := runStatusTable(context.Background(), fakeCfg(), f, "", &out)

	var ee ExitError
	if !errors.As(err, &ee) {
		t.Fatalf("runStatusTable = %v (%T), want ExitError", err, err)
	}
	if ee.Code != 1 {
		t.Errorf("ExitError.Code = %d, want 1", ee.Code)
	}
	got := out.String()
	if !strings.Contains(got, "containers") || !strings.Contains(got, "ctmgr host check") {
		t.Errorf("output %q: want the stacks-dir hint naming the dir and 'ctmgr host check'", got)
	}
}

func TestRunStatusTableEmptyStacksDir(t *testing.T) {
	f := statusFixture()
	f.results["ls -1 'containers'"] = ssh.Result{ExitCode: 0}

	var out strings.Builder
	err := runStatusTable(context.Background(), fakeCfg(), f, "", &out)
	if err != nil {
		t.Fatalf("runStatusTable = %v, want nil for an empty stacks dir", err)
	}
	if !strings.Contains(out.String(), "STACK") {
		t.Errorf("output %q: want at least the header", out.String())
	}
}

func TestRunStatusTableDigestRow(t *testing.T) {
	// Digest-pinned images are shown as-is in the RUNNING column and always
	// read as drift against a plain configured tag.
	f := statusFixture()
	f.results[psStackKey("web")] =
		ssh.Result{Stdout: `[{"Service":"app","Image":"app@sha256:abc123","State":"running"}]`, ExitCode: 0}

	var out strings.Builder
	if err := runStatusTable(context.Background(), fakeCfg(), f, "web", &out); err != nil {
		t.Fatalf("runStatusTable = %v, want nil (drift is informational)", err)
	}
	got := out.String()
	if !strings.Contains(got, "sha256:abc123") || !strings.Contains(got, "DRIFT") {
		t.Errorf("output %q: want the digest form and DRIFT", got)
	}
	if !strings.Contains(got, core.StateDrift.String()) {
		t.Errorf("output %q: missing the drift state label", got)
	}
}

func TestRunStatusTableStoppedRow(t *testing.T) {
	// A deliberately stopped stack is STOPPED, never drift (ADR-0003
	// amendment): exit stays 0, the row names the last-run image, and the
	// detail explains the state.
	f := statusFixture()
	f.results[psStackKey("web")] = ssh.Result{
		Stdout: `[{"Service":"app","Image":"app:0.9","State":"exited"}]`, ExitCode: 0}

	var out strings.Builder
	if err := runStatusTable(context.Background(), fakeCfg(), f, "web", &out); err != nil {
		t.Fatalf("runStatusTable = %v, want nil (stopped is informational)", err)
	}
	got := out.String()
	if !strings.Contains(got, "STOPPED") || !strings.Contains(got, "0.9") {
		t.Errorf("output %q: want the STOPPED row with the last-run tag 0.9", got)
	}
	if strings.Contains(got, "DRIFT") {
		t.Errorf("output %q: a stopped stack must not read as DRIFT", got)
	}
	if !strings.Contains(got, "no running containers (stack stopped)") {
		t.Errorf("output %q: missing the stopped detail", got)
	}
}
