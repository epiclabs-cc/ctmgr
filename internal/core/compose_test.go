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
