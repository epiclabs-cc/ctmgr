package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"testing"

	"github.com/epiclabs-cc/ctmgr/internal/core"
	"github.com/epiclabs-cc/ctmgr/internal/ssh"
)

// upFake is a canned ssh.Runner for the upgrade/rollback cmd tests: results
// are matched by exact command string, optional one-shot results are
// consumed in order by successive matching calls (some commands legitimately
// run twice per flow with different outcomes), unexpected commands fail.
// It mirrors internal/upgrade's fakeRunner, which cannot be reused across
// packages (ADR-0008).
type upFake struct {
	results map[string]ssh.Result
	once    map[string][]ssh.Result
	errs    map[string]error
	ran     []string
}

func newUpFake() *upFake {
	return &upFake{
		results: map[string]ssh.Result{},
		once:    map[string][]ssh.Result{},
		errs:    map[string]error{},
	}
}

func (f *upFake) expect(cmd string, res ssh.Result) *upFake {
	f.results[cmd] = res
	return f
}

func (f *upFake) expectOnce(cmd string, res ssh.Result) *upFake {
	f.once[cmd] = append(f.once[cmd], res)
	return f
}

func (f *upFake) Run(_ context.Context, cmd string) (ssh.Result, error) {
	f.ran = append(f.ran, cmd)
	if err, ok := f.errs[cmd]; ok {
		return ssh.Result{}, err
	}
	if seq, ok := f.once[cmd]; ok {
		res := seq[0]
		if len(seq) > 1 {
			f.once[cmd] = seq[1:]
		} else {
			delete(f.once, cmd)
		}
		return res, nil
	}
	if res, ok := f.results[cmd]; ok {
		return res, nil
	}
	return ssh.Result{}, fmt.Errorf("upFake: unexpected command: %s", cmd)
}

func (f *upFake) Stream(_ context.Context, cmd string, _ io.Writer) (ssh.Result, error) {
	f.ran = append(f.ran, cmd)
	return ssh.Result{}, fmt.Errorf("upFake: unexpected Stream call: %s", cmd)
}

// The exact remote command contracts of the flows under test, built with the
// same helpers the library uses so the strings cannot drift.
var (
	webDir     = "containers/web"
	webEnv     = "containers/web/.env"
	webSidecar = "containers/web/.ctmgr-rollback.env"
	cmdProbe   = fmt.Sprintf("if [ -f %s ]; then echo compose.yml; elif [ -f %s ]; then echo docker-compose.yml; fi",
		ssh.QuotePOSIX(webDir+"/compose.yml"), ssh.QuotePOSIX(webDir+"/docker-compose.yml"))
	cmdSidecar = "[ -f " + ssh.QuotePOSIX(webSidecar) + " ]"
	cmdCat     = "cat " + ssh.QuotePOSIX(webEnv)
	cmdLS      = "ls -1 " + ssh.QuotePOSIX("containers")
	cmdPS      = core.ComposeCommand(webDir, "compose.yml", "ps --format json")
	// cmdStatusPS is the drift-advisory status probe (ps -a, ADR-0003
	// amendment: a stopped stack must be visible as its own state). The
	// upgrade/rollback verification ps stays running-only (ps).
	cmdStatusPS = core.ComposeCommand(webDir, "compose.yml", "ps -a --format json")
	cmdImages   = core.ComposeCommand(webDir, "compose.yml", "config --images")
	cmdSnap     = fmt.Sprintf("(umask 077; cp %s %s) && chmod 600 %s", ssh.QuotePOSIX(webEnv), ssh.QuotePOSIX(webSidecar), ssh.QuotePOSIX(webSidecar))
	cmdRestore  = "cp " + ssh.QuotePOSIX(webSidecar) + " " + ssh.QuotePOSIX(webEnv)
	cmdRM       = "rm -f " + ssh.QuotePOSIX(webSidecar)
	cmdGrep     = "grep -qE " + ssh.QuotePOSIX("^[[:space:]]*(export[[:space:]]+)?IMG_TAG[[:space:]]*=") + " " + ssh.QuotePOSIX(webEnv)
	cmdPull     = core.ComposeCommand(webDir, "compose.yml", "pull")
	cmdUp       = core.ComposeCommand(webDir, "compose.yml", "up -d")
	cmdSed130   = "sed -i -E " + ssh.QuotePOSIX("s|^[[:space:]]*(export[[:space:]]+)?IMG_TAG[[:space:]]*=.*|IMG_TAG=1.3.0|") + " " + ssh.QuotePOSIX(webEnv)
	oldImgs     = "nginx:1.2.3\npostgres:16\n"
	newImgs     = "nginx:1.3.0\npostgres:16\n"
	oldRunning  = `[{"Service":"web","Name":"web-1","Image":"nginx:1.2.3","State":"running"},{"Service":"db","Name":"db-1","Image":"postgres:16","State":"running"}]`
	newRunning  = `[{"Service":"web","Name":"web-1","Image":"nginx:1.3.0","State":"running"},{"Service":"db","Name":"db-1","Image":"postgres:16","State":"running"}]`
)

// upHappyFake wires the full successful upgrade of web 1.2.3 → 1.3.0 (the
// drift-advisory status probe sees the old set, the verification sees the
// new one).
func upHappyFake() *upFake {
	return newUpFake().
		expect(cmdProbe, ssh.Result{Stdout: "compose.yml\n"}).
		expect(cmdLS, ssh.Result{Stdout: "web\n"}).
		expect(cmdCat, ssh.Result{Stdout: "IMG_TAG=1.2.3\n"}).
		expectOnce(cmdStatusPS, ssh.Result{Stdout: oldRunning}). // status probe (drift advisory)
		expectOnce(cmdImages, ssh.Result{Stdout: oldImgs}).      // pre-rewrite set
		expect(cmdSnap, ssh.Result{}).
		expect(cmdGrep, ssh.Result{}).
		expect(cmdSed130, ssh.Result{}).
		expect(cmdPull, ssh.Result{}).
		expect(cmdUp, ssh.Result{}).
		expect(cmdImages, ssh.Result{Stdout: newImgs}). // post-rewrite set
		expect(cmdPS, ssh.Result{Stdout: newRunning})   // verification
}

// rbHappyFake wires the full successful rollback of web 1.3.0 → 1.2.3: the
// .env is at 1.3.0 (From), the sidecar at 1.2.3 (To), and the OLD set
// deploys and verifies.
func rbHappyFake() *upFake {
	return newUpFake().
		expect(cmdProbe, ssh.Result{Stdout: "compose.yml\n"}).
		expect(cmdSidecar, ssh.Result{}).
		expectOnce(cmdCat, ssh.Result{Stdout: "IMG_TAG=1.3.0\n"}). // From
		expect(cmdRestore, ssh.Result{}).
		expect(cmdCat, ssh.Result{Stdout: "IMG_TAG=1.2.3\n"}). // To (restored)
		expect(cmdPull, ssh.Result{}).
		expect(cmdUp, ssh.Result{}).
		expect(cmdImages, ssh.Result{Stdout: oldImgs}).
		expect(cmdPS, ssh.Result{Stdout: oldRunning}).
		expect(cmdRM, ssh.Result{}) // sidecar consumed
}

func TestRunUpgradeTargetsHappyPath(t *testing.T) {
	f := upHappyFake()
	var out strings.Builder
	err := runUpgradeTargets(context.Background(), fakeCfg(), f, "default", nil, "web", "1.3.0", &out)

	if err != nil {
		t.Fatalf("runUpgradeTargets = %v, want nil", err)
	}
	got := out.String()
	for _, want := range []string{
		"✓ web 1.2.3 → 1.3.0",
		"affected images: nginx:1.3.0",
		"untouched images: postgres:16",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("output %q: missing %q", got, want)
		}
	}
	if strings.Contains(got, "✗") {
		t.Errorf("output %q: unexpected failure line", got)
	}
}

func TestRunUpgradeTargetsPullFailureExitsOne(t *testing.T) {
	f := upHappyFake().expect(cmdPull, ssh.Result{ExitCode: 1, Stderr: "manifest for nginx:1.3.0 not found"})

	var out strings.Builder
	err := runUpgradeTargets(context.Background(), fakeCfg(), f, "default", nil, "web", "1.3.0", &out)

	var ee ExitError
	if !errors.As(err, &ee) || ee.Code != 1 {
		t.Fatalf("runUpgradeTargets = %v (%T), want ExitError{1}", err, err)
	}
	got := out.String()
	if !strings.HasPrefix(got, "✗ web ") {
		t.Fatalf("output %q: want a `✗ web <detail>` line", got)
	}
	for _, want := range []string{
		"tag 1.3.0 is not pullable",
		"manifest for nginx:1.3.0 not found",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("output %q: missing %q", got, want)
		}
	}
}

func TestRunRollbackTargetsHappyPath(t *testing.T) {
	f := rbHappyFake()
	var out strings.Builder
	err := runRollbackTargets(context.Background(), fakeCfg(), f, "web", &out)

	if err != nil {
		t.Fatalf("runRollbackTargets = %v, want nil", err)
	}
	got := out.String()
	for _, want := range []string{
		"✓ web 1.3.0 → 1.2.3",
		"rollback sidecar consumed",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("output %q: missing %q", got, want)
		}
	}
	// The sidecar rm is the last remote command: the rollback consumed it.
	if f.ran[len(f.ran)-1] != cmdRM {
		t.Errorf("last command = %q, want the sidecar rm", f.ran[len(f.ran)-1])
	}
}

func TestRunRollbackTargetsMissingSidecarExitsOne(t *testing.T) {
	f := newUpFake().
		expect(cmdProbe, ssh.Result{Stdout: "compose.yml\n"}).
		expect(cmdSidecar, ssh.Result{ExitCode: 1})

	var out strings.Builder
	err := runRollbackTargets(context.Background(), fakeCfg(), f, "web", &out)

	var ee ExitError
	if !errors.As(err, &ee) || ee.Code != 1 {
		t.Fatalf("runRollbackTargets = %v (%T), want ExitError{1}", err, err)
	}
	got := out.String()
	if !strings.HasPrefix(got, "✗ web ") {
		t.Fatalf("output %q: want a `✗ web <detail>` line", got)
	}
	want := "no rollback point for web (containers/web/.ctmgr-rollback.env does not exist); only the most recent upgrade is restorable"
	if !strings.Contains(got, want) {
		t.Errorf("output %q: missing the actionable no-rollback-point line", got)
	}
	// Nothing ran beyond the two probes.
	if len(f.ran) != 2 {
		t.Errorf("ran %d commands, want 2 (no further work on a missing sidecar)", len(f.ran))
	}
}

// The multi-var (VAR=TAG) remote command contracts of the upgrade flow,
// built with the same helpers the library uses.
var (
	cmdDBGrep   = "grep -qE " + ssh.QuotePOSIX("^[[:space:]]*(export[[:space:]]+)?IMG_TAG_DB[[:space:]]*=") + " " + ssh.QuotePOSIX(webEnv)
	cmdDBSed165 = "sed -i -E " + ssh.QuotePOSIX("s|^[[:space:]]*(export[[:space:]]+)?IMG_TAG_DB[[:space:]]*=.*|IMG_TAG_DB=16.5|") + " " + ssh.QuotePOSIX(webEnv)
)

// upVarsHappyFake wires the successful two-var upgrade of web
// (IMG_TAG 1.2.3 → 1.3.0, IMG_TAG_DB 16.4 → 16.5): both interpolations show
// up in the post-rewrite `config --images` set.
func upVarsHappyFake() *upFake {
	return newUpFake().
		expect(cmdProbe, ssh.Result{Stdout: "compose.yml\n"}).
		expect(cmdLS, ssh.Result{Stdout: "web\n"}).
		expect(cmdCat, ssh.Result{Stdout: "IMG_TAG=1.2.3\nIMG_TAG_DB=16.4\n"}).
		expectOnce(cmdStatusPS, ssh.Result{Stdout: oldRunning}).                          // status probe
		expectOnce(cmdImages, ssh.Result{Stdout: "nginx:1.2.3\npostgres:16\nredis:7\n"}). // pre-rewrite
		expect(cmdSnap, ssh.Result{}).
		expect(cmdGrep, ssh.Result{}).
		expect(cmdSed130, ssh.Result{}).
		expect(cmdDBGrep, ssh.Result{}).
		expect(cmdDBSed165, ssh.Result{}).
		expect(cmdPull, ssh.Result{}).
		expect(cmdUp, ssh.Result{}).
		expect(cmdImages, ssh.Result{Stdout: "nginx:1.3.0\npostgres:16.5\nredis:7\n"}).                                                                                                                                                                                   // post-rewrite
		expect(cmdPS, ssh.Result{Stdout: `[{"Service":"web","Name":"web-1","Image":"nginx:1.3.0","State":"running"},{"Service":"db","Name":"db-1","Image":"postgres:16.5","State":"running"},{"Service":"cache","Name":"cache-1","Image":"redis:7","State":"running"}]`}) // verification
}

func TestRunUpgradeTargetsVarsHappyPath(t *testing.T) {
	f := upVarsHappyFake()
	var out strings.Builder
	err := runUpgradeTargetsVars(context.Background(), fakeCfg(), f, "default", nil, "web",
		map[string]string{"IMG_TAG": "1.3.0", "IMG_TAG_DB": "16.5"}, &out)

	if err != nil {
		t.Fatalf("runUpgradeTargetsVars = %v, want nil", err)
	}
	got := out.String()
	for _, want := range []string{
		"✓ web IMG_TAG=1.2.3, IMG_TAG_DB=16.4 → IMG_TAG=1.3.0, IMG_TAG_DB=16.5",
		"affected images: nginx:1.3.0, postgres:16.5",
		"untouched images: redis:7",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("output %q: missing %q", got, want)
		}
	}
	if strings.Contains(got, "✗") {
		t.Errorf("output %q: unexpected failure line", got)
	}
}

func TestRunUpgradeTargetsVarsBadVarExitsOneWithZeroCommands(t *testing.T) {
	// A bad variable name or tag is refused by the library preflight BEFORE
	// any remote command; the cmd maps it to exit 1.
	for _, vars := range []map[string]string{
		{"IMG_TAG": "1.3.0", "DB-TAG": "16.5"},
		{"IMG_TAG": "1.3.0", "IMG_TAG_DB": "sha256:abc"},
	} {
		f := newUpFake()
		var out strings.Builder
		err := runUpgradeTargetsVars(context.Background(), fakeCfg(), f, "default", nil, "web", vars, &out)
		var ee ExitError
		if !errors.As(err, &ee) || ee.Code != 1 {
			t.Fatalf("vars %v: runUpgradeTargetsVars = %v (%T), want ExitError{1}", vars, err, err)
		}
		if len(f.ran) != 0 {
			t.Errorf("vars %v: ran %v, want zero commands", vars, f.ran)
		}
		if !strings.Contains(out.String(), "refusing to upgrade:") {
			t.Errorf("vars %v: output %q missing the refusal", vars, out.String())
		}
	}
}

func TestParseUpgradeTags(t *testing.T) {
	tests := []struct {
		name string
		args []string
		bare string
		vars map[string]string
	}{
		{"bare tag", []string{"1.3.0"}, "1.3.0", nil},
		{"single pair", []string{"IMG_TAG=1.3.0"}, "", map[string]string{"IMG_TAG": "1.3.0"}},
		{"two pairs", []string{"IMG_TAG=1.3.0", "IMG_TAG_DB=16.5"}, "",
			map[string]string{"IMG_TAG": "1.3.0", "IMG_TAG_DB": "16.5"}},
		{"empty tag passes through (library validates)", []string{"IMG_TAG_DB="}, "",
			map[string]string{"IMG_TAG_DB": ""}},
	}
	for _, tt := range tests {
		bare, vars, err := parseUpgradeTags(tt.args)
		if err != nil {
			t.Errorf("%s: parseUpgradeTags(%v) = %v, want nil", tt.name, tt.args, err)
			continue
		}
		if bare != tt.bare {
			t.Errorf("%s: bare = %q, want %q", tt.name, bare, tt.bare)
		}
		if !reflect.DeepEqual(vars, tt.vars) {
			t.Errorf("%s: vars = %v, want %v", tt.name, vars, tt.vars)
		}
	}
}

func TestParseUpgradeTagsErrors(t *testing.T) {
	for _, tt := range []struct {
		name string
		args []string
		want string
	}{
		{"mixed bare-then-pair", []string{"1.3.0", "IMG_TAG_DB=16.5"},
			"either a single tag, or VAR=TAG pairs — not both"},
		{"mixed pair-then-bare", []string{"IMG_TAG_DB=16.5", "1.3.0"},
			"either a single tag, or VAR=TAG pairs — not both"},
		{"duplicate variable", []string{"IMG_TAG_DB=16.5", "IMG_TAG_DB=16.6"},
			`duplicate variable "IMG_TAG_DB" in the upgrade arguments`},
	} {
		_, _, err := parseUpgradeTags(tt.args)
		if err == nil {
			t.Errorf("%s: parseUpgradeTags(%v) = nil, want an error", tt.name, tt.args)
		} else if !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: error %v, want it to contain %q", tt.name, err, tt.want)
		}
	}
}

func TestUpgradeAndRollbackCmdArgCounts(t *testing.T) {
	// The upgrade command takes one or more post-stack args (a bare tag, or
	// one or more VAR=TAG pairs); zero is an argument-count error.
	if err := upgradeCmd.Args(upgradeCmd, []string{"web", "1.3.0"}); err != nil {
		t.Errorf("upgrade Args(web, 1.3.0) = %v, want nil", err)
	}
	if err := upgradeCmd.Args(upgradeCmd, []string{"web", "IMG_TAG=1.3.0", "IMG_TAG_DB=16.5"}); err != nil {
		t.Errorf("upgrade Args(web, IMG_TAG=..., IMG_TAG_DB=...) = %v, want nil", err)
	}
	if err := upgradeCmd.Args(upgradeCmd, []string{}); err == nil {
		t.Errorf("upgrade Args() = nil, want an error")
	} else if !strings.Contains(err.Error(), "at least 1 arg") {
		t.Errorf("upgrade Args() = %v, want an actionable count message", err)
	}

	for _, args := range [][]string{{}, {"web", "extra"}} {
		err := rollbackCmd.Args(rollbackCmd, args)
		if err == nil {
			t.Errorf("rollback Args(%v) = nil, want an error", args)
		} else if !strings.Contains(err.Error(), "1 arg") {
			t.Errorf("rollback Args(%v) = %v, want an actionable count message", args, err)
		}
	}
	if err := rollbackCmd.Args(rollbackCmd, []string{"web"}); err != nil {
		t.Errorf("rollback Args(web) = %v, want nil", err)
	}
}
