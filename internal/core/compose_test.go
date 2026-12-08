package core

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/epiclabs-cc/ctmgr/internal/ssh"
)

func psCmd(dir, file string) string {
	return "cd '" + dir + "' && docker compose -f '" + file + "' ps --format json"
}

func TestComposeCommandRunsInStackDir(t *testing.T) {
	// The real-host regression: docker compose resolves -f against the
	// process working directory, NOT --project-directory, so the command must
	// cd into the stack dir first — and must not carry --project-directory
	// at all (it pointed at the remote HOME and failed there).
	got := ComposeCommand("containers/web", "compose.yml", "ps --format json")
	wantPrefix := "cd 'containers/web' && docker compose -f 'compose.yml'"
	if !strings.HasPrefix(got, wantPrefix) {
		t.Errorf("ComposeCommand = %q, want it to start with %q", got, wantPrefix)
	}
	if !strings.HasSuffix(got, "ps --format json") {
		t.Errorf("ComposeCommand = %q, want the subcommand last", got)
	}
	if strings.Contains(got, "--project-directory") {
		t.Errorf("ComposeCommand = %q, want no --project-directory flag", got)
	}
}

func TestRunningImagesArrayShape(t *testing.T) {
	out := `[{"Service":"web","Name":"proj-web-1","Image":"nginx:1.2.3"},{"Service":"db","Name":"proj-db-1","Image":"postgres:16"}]`
	f := newFakeRunner().expect(psCmd("containers/web", "compose.yml"), result(0, out+"\n", ""))

	imgs, err := RunningImages(context.Background(), f, "containers/web", "compose.yml")
	if err != nil {
		t.Fatalf("RunningImages = %v, want nil", err)
	}
	want := []ServiceImage{{Service: "web", Image: "nginx:1.2.3"}, {Service: "db", Image: "postgres:16"}}
	if len(imgs) != 2 || imgs[0] != want[0] || imgs[1] != want[1] {
		t.Errorf("imgs = %+v, want %+v", imgs, want)
	}
}

func TestRunningImagesNDJSONShape(t *testing.T) {
	// Older compose v2 releases print one JSON object per line.
	out := "{\"Service\":\"web\",\"Image\":\"nginx:1.2.3\"}\n{\"Service\":\"db\",\"Image\":\"postgres:16\"}\n"
	f := newFakeRunner().expect(psCmd("containers/web", "compose.yml"), result(0, out, ""))

	imgs, err := RunningImages(context.Background(), f, "containers/web", "compose.yml")
	if err != nil {
		t.Fatalf("RunningImages = %v, want nil", err)
	}
	if len(imgs) != 2 || imgs[0].Service != "web" || imgs[1].Image != "postgres:16" {
		t.Errorf("imgs = %+v, want the two NDJSON objects", imgs)
	}
}

func TestRunningImagesRegistryPortImage(t *testing.T) {
	// A registry port in the repo must not be mistaken for the tag.
	f := newFakeRunner().expect(psCmd("containers/app", "compose.yml"),
		result(0, `[{"Service":"app","Image":"registry:5000/team/app:2.0"}]`, ""))

	imgs, err := RunningImages(context.Background(), f, "containers/app", "compose.yml")
	if err != nil {
		t.Fatalf("RunningImages = %v, want nil", err)
	}
	if len(imgs) != 1 {
		t.Fatalf("imgs = %+v, want 1", imgs)
	}
	repo, tag := imageRepoTag(imgs[0].Image)
	if repo != "registry:5000/team/app" || tag != "2.0" {
		t.Errorf("imageRepoTag = %q, %q; want registry:5000/team/app, 2.0", repo, tag)
	}
}

func TestRunningImagesDigestPinned(t *testing.T) {
	f := newFakeRunner().expect(psCmd("containers/web", "compose.yml"),
		result(0, `[{"Service":"web","Image":"nginx@sha256:abc123"}]`, ""))

	imgs, err := RunningImages(context.Background(), f, "containers/web", "compose.yml")
	if err != nil {
		t.Fatalf("RunningImages = %v, want nil", err)
	}
	repo, tag := imageRepoTag(imgs[0].Image)
	if repo != "nginx" || tag != "sha256:abc123" {
		t.Errorf("imageRepoTag = %q, %q; want nginx, sha256:abc123", repo, tag)
	}
}

func TestRunningImagesMissingImageField(t *testing.T) {
	// An object without Image is included with an empty Image; drift logic
	// decides what that means (here: nothing can match a configured tag).
	f := newFakeRunner().expect(psCmd("containers/web", "compose.yml"),
		result(0, `[{"Service":"web","Name":"proj-web-1","State":"running"}]`, ""))

	imgs, err := RunningImages(context.Background(), f, "containers/web", "compose.yml")
	if err != nil {
		t.Fatalf("RunningImages = %v, want nil", err)
	}
	if len(imgs) != 1 || imgs[0] != (ServiceImage{Service: "web", Image: ""}) {
		t.Errorf("imgs = %+v, want [{web }]", imgs)
	}
}

func TestRunningImagesServiceFallbackFromName(t *testing.T) {
	// Older shapes may only carry the container Name; the index suffix is
	// stripped, but an explicit Service is always preferred.
	out := `{"Name":"proj-web-1","Image":"nginx:1"}`
	f := newFakeRunner().expect(psCmd("containers/web", "compose.yml"), result(0, out, ""))

	imgs, err := RunningImages(context.Background(), f, "containers/web", "compose.yml")
	if err != nil {
		t.Fatalf("RunningImages = %v, want nil", err)
	}
	if len(imgs) != 1 || imgs[0].Service != "proj-web" {
		t.Errorf("imgs = %+v, want Service proj-web derived from Name", imgs)
	}
}

func TestRunningImagesEmptyOutput(t *testing.T) {
	for name, out := range map[string]string{"nothing": "", "empty array": "[]", "whitespace": "  \n"} {
		t.Run(name, func(t *testing.T) {
			f := newFakeRunner().expect(psCmd("containers/web", "compose.yml"), result(0, out, ""))
			imgs, err := RunningImages(context.Background(), f, "containers/web", "compose.yml")
			if err != nil {
				t.Fatalf("RunningImages = %v, want nil", err)
			}
			if imgs != nil {
				t.Errorf("imgs = %#v, want nil (nothing running)", imgs)
			}
		})
	}
}

func TestRunningImagesMalformedJSON(t *testing.T) {
	// Malformed output must error with a snippet of the offending line —
	// never a partial image list.
	f := newFakeRunner().expect(psCmd("containers/web", "compose.yml"),
		result(0, "{\"Service\":\"web\",\"Im", ""))

	_, err := RunningImages(context.Background(), f, "containers/web", "compose.yml")
	if err == nil {
		t.Fatal("RunningImages = nil error, want malformed-JSON error")
	}
	// The line is rendered with %q (quotes escaped), so assert on the
	// unescaped-content parts: "malformed JSON", the service name, and the
	// cut-off field name that shows where the output stopped.
	if !strings.Contains(err.Error(), "malformed JSON") || !strings.Contains(err.Error(), "web") || !strings.Contains(err.Error(), `\"Im`) {
		t.Errorf("err = %v, want the offending line snippet", err)
	}
}

func TestSnippetShortensLongLines(t *testing.T) {
	long := strings.Repeat("x", 200)
	if got := snippet(long); len(got) != 83 || !strings.HasSuffix(got, "...") {
		t.Errorf("snippet(200 x's) = %d chars, want 83 ending in ...", len(got))
	}
	if got := snippet("short"); got != "short" {
		t.Errorf("snippet(short) = %q, want it unchanged", got)
	}
}

func TestRunningImagesComposeFailure(t *testing.T) {
	// A broken compose file or missing plugin surfaces with the remote's
	// own stderr.
	f := newFakeRunner().expect(psCmd("containers/web", "compose.yml"),
		result(1, "", "no configuration file provided: not found"))

	_, err := RunningImages(context.Background(), f, "containers/web", "compose.yml")
	if err == nil || !strings.Contains(err.Error(), "not found") || !strings.Contains(err.Error(), "exit code 1") {
		t.Errorf("err = %v, want the compose failure with stderr", err)
	}
}

func TestRunningImagesTruncated(t *testing.T) {
	f := newFakeRunner().expect(psCmd("containers/web", "compose.yml"),
		ssh.Result{ExitCode: 0, Stdout: `[{"Service":"web"`, Truncated: true})

	_, err := RunningImages(context.Background(), f, "containers/web", "compose.yml")
	if err == nil || !strings.Contains(err.Error(), "truncated") {
		t.Errorf("err = %v, want a truncation error", err)
	}
}

func TestRunningImagesTransportError(t *testing.T) {
	f := newFakeRunner().expectErr(psCmd("containers/web", "compose.yml"), errors.New("connection reset"))

	_, err := RunningImages(context.Background(), f, "containers/web", "compose.yml")
	if err == nil || !strings.Contains(err.Error(), "connection reset") {
		t.Errorf("err = %v, want the transport error", err)
	}
}

func psACmd(dir, file string) string {
	return "cd '" + dir + "' && docker compose -f '" + file + "' ps -a --format json"
}

func TestProjectImagesArrayShape(t *testing.T) {
	// ps -a reports stopped containers too; each row carries its State.
	out := `[{"Service":"web","Name":"proj-web-1","Image":"nginx:1.2.3","State":"running"},{"Service":"db","Name":"proj-db-1","Image":"postgres:16","State":"exited"}]`
	f := newFakeRunner().expect(psACmd("containers/web", "compose.yml"), result(0, out+"\n", ""))

	cs, err := ProjectImages(context.Background(), f, "containers/web", "compose.yml")
	if err != nil {
		t.Fatalf("ProjectImages = %v, want nil", err)
	}
	want := []ContainerState{
		{Service: "web", Image: "nginx:1.2.3", State: "running"},
		{Service: "db", Image: "postgres:16", State: "exited"},
	}
	if len(cs) != 2 || cs[0] != want[0] || cs[1] != want[1] {
		t.Errorf("cs = %+v, want %+v", cs, want)
	}
}

func TestProjectImagesNDJSONShape(t *testing.T) {
	// Older compose v2 releases print one JSON object per line — the -a
	// probe must accept that shape too.
	out := "{\"Service\":\"web\",\"Image\":\"nginx:1.2.3\",\"State\":\"running\"}\n{\"Service\":\"db\",\"Image\":\"postgres:16\",\"State\":\"exited\"}\n"
	f := newFakeRunner().expect(psACmd("containers/web", "compose.yml"), result(0, out, ""))

	cs, err := ProjectImages(context.Background(), f, "containers/web", "compose.yml")
	if err != nil {
		t.Fatalf("ProjectImages = %v, want nil", err)
	}
	if len(cs) != 2 || cs[0].Service != "web" || cs[0].State != "running" || cs[1].State != "exited" {
		t.Errorf("cs = %+v, want the two NDJSON objects with States", cs)
	}
}

func TestProjectImagesMissingStateField(t *testing.T) {
	// An object without State reports State "" (unknown); the drift
	// computation treats unknown as NOT running.
	f := newFakeRunner().expect(psACmd("containers/web", "compose.yml"),
		result(0, `[{"Service":"web","Name":"proj-web-1","Image":"nginx:1.2.3"}]`, ""))

	cs, err := ProjectImages(context.Background(), f, "containers/web", "compose.yml")
	if err != nil {
		t.Fatalf("ProjectImages = %v, want nil", err)
	}
	if len(cs) != 1 || cs[0] != (ContainerState{Service: "web", Image: "nginx:1.2.3", State: ""}) {
		t.Errorf("cs = %+v, want [{web nginx:1.2.3 }]", cs)
	}
}

func TestProjectImagesServiceFallbackFromName(t *testing.T) {
	// The Service fallback from Name works for ps -a rows too.
	out := `{"Name":"proj-web-1","Image":"nginx:1","State":"exited"}`
	f := newFakeRunner().expect(psACmd("containers/web", "compose.yml"), result(0, out, ""))

	cs, err := ProjectImages(context.Background(), f, "containers/web", "compose.yml")
	if err != nil {
		t.Fatalf("ProjectImages = %v, want nil", err)
	}
	if len(cs) != 1 || cs[0].Service != "proj-web" {
		t.Errorf("cs = %+v, want Service proj-web derived from Name", cs)
	}
}

func TestProjectImagesEmptyOutput(t *testing.T) {
	for name, out := range map[string]string{"nothing": "", "empty array": "[]", "whitespace": "  \n"} {
		t.Run(name, func(t *testing.T) {
			f := newFakeRunner().expect(psACmd("containers/web", "compose.yml"), result(0, out, ""))
			cs, err := ProjectImages(context.Background(), f, "containers/web", "compose.yml")
			if err != nil {
				t.Fatalf("ProjectImages = %v, want nil (no containers is valid)", err)
			}
			if len(cs) != 0 {
				t.Errorf("cs = %+v, want empty (no containers)", cs)
			}
		})
	}
}

func TestProjectImagesExactCommand(t *testing.T) {
	// The -a probe's command string is part of the contract: cd into the
	// stack dir, then `docker compose -f <file> ps -a --format json`.
	f := newFakeRunner().expect(psACmd("containers/web", "compose.yml"), result(0, "[]", ""))
	if _, err := ProjectImages(context.Background(), f, "containers/web", "compose.yml"); err != nil {
		t.Fatalf("ProjectImages = %v, want nil", err)
	}
	want := "cd 'containers/web' && docker compose -f 'compose.yml' ps -a --format json"
	if len(f.ran) != 1 || f.ran[0] != want {
		t.Errorf("ran = %q, want exactly [%q]", f.ran, want)
	}
}

func TestProjectImagesMalformedJSON(t *testing.T) {
	// Malformed output must error with a snippet — never a partial list.
	f := newFakeRunner().expect(psACmd("containers/web", "compose.yml"),
		result(0, "{\"Service\":\"web\",\"Im", ""))

	_, err := ProjectImages(context.Background(), f, "containers/web", "compose.yml")
	if err == nil {
		t.Fatal("ProjectImages = nil error, want malformed-JSON error")
	}
	if !strings.Contains(err.Error(), "malformed JSON") || !strings.Contains(err.Error(), `\"Im`) {
		t.Errorf("err = %v, want the offending line snippet", err)
	}
}

func TestProjectImagesComposeFailure(t *testing.T) {
	// A broken compose file or missing plugin surfaces with the remote's
	// own stderr and the exit code.
	f := newFakeRunner().expect(psACmd("containers/web", "compose.yml"),
		result(3, "", "no configuration file provided: not found"))

	_, err := ProjectImages(context.Background(), f, "containers/web", "compose.yml")
	if err == nil || !strings.Contains(err.Error(), "not found") || !strings.Contains(err.Error(), "exit code 3") {
		t.Errorf("err = %v, want the compose failure with stderr", err)
	}
}

func TestProjectImagesTruncated(t *testing.T) {
	f := newFakeRunner().expect(psACmd("containers/web", "compose.yml"),
		ssh.Result{ExitCode: 0, Stdout: `[{"Service":"web"`, Truncated: true})

	_, err := ProjectImages(context.Background(), f, "containers/web", "compose.yml")
	if err == nil || !strings.Contains(err.Error(), "truncated") {
		t.Errorf("err = %v, want a truncation error", err)
	}
}

func TestProjectImagesTransportError(t *testing.T) {
	f := newFakeRunner().expectErr(psACmd("containers/web", "compose.yml"), errors.New("connection reset"))

	_, err := ProjectImages(context.Background(), f, "containers/web", "compose.yml")
	if err == nil || !strings.Contains(err.Error(), "connection reset") {
		t.Errorf("err = %v, want the transport error", err)
	}
}

func TestImageRepoTagUnit(t *testing.T) {
	tests := []struct {
		image, repo, tag string
	}{
		{"nginx:1.2.3", "nginx", "1.2.3"},
		{"registry:5000/name:tag", "registry:5000/name", "tag"}, // last colon rule
		{"registry:5000/name", "registry:5000/name", "latest"},  // port only, no tag
		{"nginx", "nginx", "latest"},
		{"nginx@sha256:abc", "nginx", "sha256:abc"},
		{"registry:5000/name@sha256:abc", "registry:5000/name", "sha256:abc"},
		{"a/b/c:1", "a/b/c", "1"},
		{":tag", "", "tag"},
	}
	for _, tt := range tests {
		t.Run(tt.image, func(t *testing.T) {
			repo, tag := imageRepoTag(tt.image)
			if repo != tt.repo || tag != tt.tag {
				t.Errorf("imageRepoTag(%q) = %q, %q; want %q, %q", tt.image, repo, tag, tt.repo, tt.tag)
			}
		})
	}
}

// usedVarsGrepKey is the exact remote command UsedVars must issue for
// (dir, file): a plain grep -oE over the quoted compose-file path, NO cd and
// NO docker compose invocation — the file is plain text.
func usedVarsGrepKey(dir, file string) string {
	return usedVarsCommand(dir, file)
}

func TestUsedVarsExactCommand(t *testing.T) {
	f := newFakeRunner().expect(
		"grep -oE "+ssh.QuotePOSIX(`\$\{[A-Za-z_][A-Za-z0-9_]*\}`)+" "+
			ssh.QuotePOSIX("containers/web/compose.yml"),
		result(0, "${IMG_TAG}\n", ""))

	vars, err := UsedVars(context.Background(), f, "containers/web", "compose.yml")
	if err != nil {
		t.Fatalf("UsedVars = %v, want nil", err)
	}
	if len(vars) != 1 || vars[0] != "IMG_TAG" {
		t.Errorf("vars = %v, want [IMG_TAG]", vars)
	}
	// The command must be byte-for-byte the contract (no cd, no compose).
	if f.ran[0] != usedVarsGrepKey("containers/web", "compose.yml") {
		t.Errorf("ran = %v, want exactly %q", f.ran, usedVarsGrepKey("containers/web", "compose.yml"))
	}
}

func TestUsedVarsExtractsDedupesSorts(t *testing.T) {
	// Untrusted grep output in arbitrary order with duplicates: the result
	// is sorted and deduplicated.
	f := newFakeRunner().expect(usedVarsCommand("containers/web", "compose.yml"),
		result(0, "${IMG_TAG_DB}\n${IMG_TAG}\n${IMG_TAG_DB}\n${A_1}\n", ""))

	vars, err := UsedVars(context.Background(), f, "containers/web", "compose.yml")
	if err != nil {
		t.Fatalf("UsedVars = %v, want nil", err)
	}
	want := []string{"A_1", "IMG_TAG", "IMG_TAG_DB"}
	if len(vars) != len(want) {
		t.Fatalf("vars = %v, want %v", vars, want)
	}
	for i, w := range want {
		if vars[i] != w {
			t.Errorf("vars[%d] = %q, want %q (sorted, deduped)", i, vars[i], w)
		}
	}
}

func TestUsedVarsHostileTokensDiscarded(t *testing.T) {
	// Doctored remote output (or a hostile compose file echoed through a
	// tampered grep) must never yield anything but a validated name: every
	// token is re-gated against ^[A-Za-z0-9_]+$ and discarded otherwise.
	outputs := map[string]string{
		"path injection": "${../x}",
		"dash":           "${A-B}",
		"brace junk":     "${A B} ${} ${IMG_TAG",
		"empty name":     "${}",
		"shell metas":    "${$(rm -rf /)} ${A;B}",
	}
	for name, out := range outputs {
		f := newFakeRunner().expect(usedVarsCommand("containers/web", "compose.yml"),
			result(0, out+"\n", ""))
		vars, err := UsedVars(context.Background(), f, "containers/web", "compose.yml")
		if err != nil {
			t.Errorf("%s: UsedVars = %v, want nil", name, err)
			continue
		}
		if len(vars) != 0 {
			t.Errorf("%s: vars = %v, want nothing (every hostile token discarded)", name, vars)
		}
	}
}

func TestUsedVarsEmptyOutputIsNil(t *testing.T) {
	// Exit 0 with no output, and exit 1 (grep's "no matches") both mean "the
	// compose file references no variables": nil, not an error.
	for _, tt := range []struct {
		name string
		res  func(*fakeRunner) *fakeRunner
	}{
		{"exit 0, empty stdout", func(f *fakeRunner) *fakeRunner {
			return f.expect(usedVarsCommand("containers/web", "compose.yml"), result(0, "", ""))
		}},
		{"exit 1, no matches", func(f *fakeRunner) *fakeRunner {
			return f.expect(usedVarsCommand("containers/web", "compose.yml"), result(1, "", ""))
		}},
	} {
		f := tt.res(newFakeRunner())
		vars, err := UsedVars(context.Background(), f, "containers/web", "compose.yml")
		if err != nil {
			t.Errorf("%s: err = %v, want nil", tt.name, err)
		}
		if vars != nil {
			t.Errorf("%s: vars = %v, want nil", tt.name, vars)
		}
	}
}

func TestUsedVarsExitTwoIsError(t *testing.T) {
	// Exit 2 is grep's own error (e.g. a missing compose file): a real error
	// carrying the remote stderr, so the caller can fall back.
	f := newFakeRunner().expect(usedVarsCommand("containers/web", "compose.yml"),
		result(2, "", "grep: containers/web/compose.yml: No such file or directory"))

	vars, err := UsedVars(context.Background(), f, "containers/web", "compose.yml")
	if err == nil {
		t.Fatalf("UsedVars = (%v, nil), want an error", vars)
	}
	if !strings.Contains(err.Error(), "exit code 2") ||
		!strings.Contains(err.Error(), "No such file or directory") {
		t.Errorf("err = %v, want the exit code and the remote stderr", err)
	}
	if vars != nil {
		t.Errorf("vars = %v, want nil on error", vars)
	}
}

func TestUsedVarsTruncated(t *testing.T) {
	f := newFakeRunner().expect(usedVarsCommand("containers/web", "compose.yml"),
		ssh.Result{ExitCode: 0, Stdout: "${IMG", Truncated: true})

	vars, err := UsedVars(context.Background(), f, "containers/web", "compose.yml")
	if err == nil {
		t.Fatalf("UsedVars = (%v, nil), want the truncation error", vars)
	}
	if !strings.Contains(err.Error(), "truncated") {
		t.Errorf("err = %v, want a truncation error", err)
	}
}

func TestUsedVarsTransportError(t *testing.T) {
	f := newFakeRunner().expectErr(usedVarsCommand("containers/web", "compose.yml"),
		errors.New("connection reset"))

	_, err := UsedVars(context.Background(), f, "containers/web", "compose.yml")
	if err == nil || !strings.Contains(err.Error(), "connection reset") {
		t.Errorf("err = %v, want the transport error wrapped", err)
	}
}
