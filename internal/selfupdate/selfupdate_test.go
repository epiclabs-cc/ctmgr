package selfupdate

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// tarEntry is one member of a synthesized test archive.
type tarEntry struct {
	name string
	body []byte
	typ  byte   // tar.TypeReg when zero
	link string // link target for TypeSymlink/TypeLink
}

// buildArchive packs entries into a gzipped tar, exactly like GoReleaser's
// release archives (ctmgr + LICENSE + README.md in the happy cases).
func buildArchive(t *testing.T, entries []tarEntry) []byte {
	t.Helper()
	var raw bytes.Buffer
	tw := tar.NewWriter(&raw)
	for _, e := range entries {
		typ := e.typ
		if typ == 0 {
			typ = tar.TypeReg
		}
		hdr := &tar.Header{
			Name:     e.name,
			Typeflag: typ,
			Linkname: e.link,
			Mode:     0o755,
			Size:     int64(len(e.body)),
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(e.body); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	gw := gzip.NewWriter(&out)
	if _, err := gw.Write(raw.Bytes()); err != nil {
		t.Fatal(err)
	}
	if err := gw.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func shaOf(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// releaseServer stands in for GitHub: it serves the latest-release API
// endpoint and the assets' download URLs from one httptest server (asset
// URLs are derived from the incoming request's Host), and points the
// package's baseURL at itself for the duration of the test.
// checksums.txt is part of files; the helpers below build it.
func releaseServer(t *testing.T, tag string, files map[string][]byte) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/repos/epiclabs-cc/ctmgr/releases/latest":
			assets := []map[string]string{}
			for name := range files {
				assets = append(assets, map[string]string{
					"name":                 name,
					"browser_download_url": "http://" + r.Host + "/download/" + name,
				})
			}
			rel := map[string]any{
				"tag_name": tag,
				"html_url": releasesURL + "/tag/" + tag,
				"assets":   assets,
			}
			w.Header().Set("Content-Type", "application/json")
			if err := json.NewEncoder(w).Encode(rel); err != nil {
				t.Errorf("encode release JSON: %v", err)
			}
		case strings.HasPrefix(r.URL.Path, "/download/"):
			name := strings.TrimPrefix(r.URL.Path, "/download/")
			data, ok := files[name]
			if !ok {
				http.NotFound(w, r)
				return
			}
			if _, err := w.Write(data); err != nil {
				t.Errorf("write asset %s: %v", name, err)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(SetBaseURLForTests(srv.URL + "/repos/epiclabs-cc/ctmgr"))
	return srv
}

// rawServer serves an arbitrary handler as the package's baseURL — for the
// API-level failure tests.
func rawServer(t *testing.T, h http.HandlerFunc) {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	t.Cleanup(SetBaseURLForTests(srv.URL + "/repos/epiclabs-cc/ctmgr"))
}

func overrideExecutable(t *testing.T, path string) {
	t.Helper()
	prev := executable
	executable = func() (string, error) { return path, nil }
	t.Cleanup(func() { executable = prev })
}

func overridePlatform(t *testing.T, goos, goarch string) {
	t.Helper()
	prev := platform
	platform = func() (string, string) { return goos, goarch }
	t.Cleanup(func() { platform = prev })
}

// stageTarget writes a plausible current ctmgr binary at dir/ctmgr and
// points the executable seam at it. Returns the path and a content probe.
func stageTarget(t *testing.T, dir, content string) (string, func() string) {
	t.Helper()
	target := filepath.Join(dir, "ctmgr")
	if err := os.WriteFile(target, []byte(content), 0o755); err != nil {
		t.Fatal(err)
	}
	overrideExecutable(t, target)
	return target, func() string {
		b, err := os.ReadFile(target)
		if err != nil {
			t.Fatalf("read target: %v", err)
		}
		return string(b)
	}
}

// tmpArchiveDir redirects os.CreateTemp's TMPDIR to a fresh dir so tests
// can assert the download temp file was cleaned up.
func tmpArchiveDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	return dir
}

// happyFiles builds a release's archive (LICENSE + README.md + ctmgr, the
// GoReleaser layout) + matching checksums.txt.
func happyFiles(t *testing.T, newBinary string) map[string][]byte {
	t.Helper()
	archive := buildArchive(t, []tarEntry{
		{name: "LICENSE", body: []byte("Apache-2.0")},
		{name: "README.md", body: []byte("# ctmgr")},
		{name: "ctmgr", body: []byte(newBinary)},
	})
	return map[string][]byte{
		// GoReleaser names archives with {{.Version}} — the tag minus
		// `v` (tag v0.2.0 → ctmgr_0.2.0_linux_amd64.tar.gz; see
		// .goreleaser.yaml). Fixtures must use the REAL naming so a
		// tag-based selector cannot pass on them.
		"ctmgr_0.2.0_linux_amd64.tar.gz": archive,
		"checksums.txt":                  []byte(fmt.Sprintf("%s  ctmgr_0.2.0_linux_amd64.tar.gz\n", shaOf(archive))),
	}
}

// releaseWithChecksum builds a files map for an arbitrary archive so the
// tampering tests (escape entries, symlinks, truncation) checksum-valid.
func releaseWithChecksum(t *testing.T, archive []byte) map[string][]byte {
	t.Helper()
	return map[string][]byte{
		"ctmgr_0.2.0_linux_amd64.tar.gz": archive,
		"checksums.txt":                  []byte(fmt.Sprintf("%s  ctmgr_0.2.0_linux_amd64.tar.gz\n", shaOf(archive))),
	}
}

func TestCheckNewerReportsAvailableAndWritesNothing(t *testing.T) {
	dir := t.TempDir()
	_, contents := stageTarget(t, dir, "old-binary")
	releaseServer(t, "v0.2.0", happyFiles(t, "new-binary"))

	var out strings.Builder
	if err := Run(context.Background(), "0.1.0", Options{CheckOnly: true}, &out); err != nil {
		t.Fatalf("Run = %v, want nil", err)
	}

	got := out.String()
	for _, want := range []string{
		"ctmgr 0.1.0 → v0.2.0 available:",
		"https://github.com/epiclabs-cc/ctmgr/releases/tag/v0.2.0",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("output %q: missing %q", got, want)
		}
	}
	if strings.Contains(got, "installed") {
		t.Errorf("output %q: check mode must not claim an install", got)
	}
	if c := contents(); c != "old-binary" {
		t.Errorf("check mode replaced the binary: content %q", c)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 1 {
		t.Errorf("check mode wrote files in the exec dir: %v", entries)
	}
}

func TestCheckEqualAndOlderCurrentAreUpToDate(t *testing.T) {
	for _, current := range []string{"0.2.0", "v0.2.0", "1.2.3"} {
		releaseServer(t, "v0.2.0", happyFiles(t, "new-binary"))

		var out strings.Builder
		if err := Run(context.Background(), current, Options{CheckOnly: true}, &out); err != nil {
			t.Fatalf("Run(%q) = %v, want nil", current, err)
		}
		want := fmt.Sprintf("ctmgr %s is up to date (latest: v0.2.0)", current)
		if got := out.String(); !strings.Contains(got, want) {
			t.Errorf("output %q: missing %q", got, want)
		}
	}
}

func TestCheckDevBuildProceedsWithNote(t *testing.T) {
	releaseServer(t, "v0.2.0", happyFiles(t, "new-binary"))

	var out strings.Builder
	if err := Run(context.Background(), "0.0.0-dev.a1a6157", Options{CheckOnly: true}, &out); err != nil {
		t.Fatalf("Run = %v, want nil", err)
	}
	got := out.String()
	for _, want := range []string{
		"note: running a development build (0.0.0-dev.a1a6157); treating it as older than v0.2.0",
		"ctmgr 0.0.0-dev.a1a6157 → v0.2.0 available:",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("output %q: missing %q", got, want)
		}
	}
}

func TestInstallEndToEnd(t *testing.T) {
	tmpDir := tmpArchiveDir(t)
	execDir := t.TempDir()
	target, contents := stageTarget(t, execDir, "old-binary")
	releaseServer(t, "v0.2.0", happyFiles(t, "new-binary\nv0.2.0-payload"))

	var out strings.Builder
	if err := Run(context.Background(), "0.1.0", Options{}, &out); err != nil {
		t.Fatalf("Run = %v, want nil", err)
	}

	got := out.String()
	want := fmt.Sprintf("installed: replaced %s with v0.2.0 — run 'ctmgr version' to confirm", target)
	if !strings.Contains(got, want) {
		t.Errorf("output %q: missing %q", got, want)
	}
	if c := contents(); c != "new-binary\nv0.2.0-payload" {
		t.Errorf("target content = %q, want the archive's ctmgr payload", c)
	}
	fi, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o755 {
		t.Errorf("target mode = %v, want 0755", fi.Mode().Perm())
	}
	// No leftovers: the archive temp and the .new file are both gone.
	if entries, _ := os.ReadDir(execDir); len(entries) != 1 {
		t.Errorf("exec dir has leftovers: %v", entries)
	}
	if entries, _ := os.ReadDir(tmpDir); len(entries) != 0 {
		t.Errorf("temp dir has leftovers: %v", entries)
	}
}

// TestInstallSelectsVersionNamedAssetNotTagName pins the REAL GoReleaser
// contract that v0.1.0 got wrong in the field: GoReleaser names archives
// with {{.Version}} — the release tag MINUS its leading `v` (confirmed on
// the actual v0.1.0 release: ctmgr_0.1.0_linux_amd64.tar.gz). The fixture
// serves a release tagged v0.1.0 whose ONLY platform-matching asset is the
// v-less, real-GoReleaser name — so the old tag-based selector (looking
// for ctmgr_v0.1.0_linux_amd64.tar.gz) cannot find it, while the fixed
// version-named selector must find, download, verify, and replace.
func TestInstallSelectsVersionNamedAssetNotTagName(t *testing.T) {
	tmpDir := tmpArchiveDir(t)
	execDir := t.TempDir()
	target, contents := stageTarget(t, execDir, "old-binary")

	archive := buildArchive(t, []tarEntry{
		{name: "LICENSE", body: []byte("Apache-2.0")},
		{name: "README.md", body: []byte("# ctmgr")},
		{name: "ctmgr", body: []byte("new-binary-v0.1.0")},
	})
	releaseServer(t, "v0.1.0", map[string][]byte{
		// Exactly the name GoReleaser produced for tag v0.1.0: no `v`.
		"ctmgr_0.1.0_linux_amd64.tar.gz": archive,
		"checksums.txt":                  []byte(fmt.Sprintf("%s  ctmgr_0.1.0_linux_amd64.tar.gz\n", shaOf(archive))),
	})

	var out strings.Builder
	if err := Run(context.Background(), "0.0.9", Options{}, &out); err != nil {
		t.Fatalf("Run = %v, want nil (the v-less GoReleaser asset must be selected)", err)
	}
	if c := contents(); c != "new-binary-v0.1.0" {
		t.Errorf("target content = %q, want the archive's ctmgr payload", c)
	}
	if !strings.Contains(out.String(), "installed: replaced "+target+" with v0.1.0") {
		t.Errorf("output %q: missing the installed line", out.String())
	}
	if entries, _ := os.ReadDir(tmpDir); len(entries) != 0 {
		t.Errorf("temp dir has leftovers: %v", entries)
	}
}

func TestInstallUpToDateDoesNothing(t *testing.T) {
	execDir := t.TempDir()
	_, contents := stageTarget(t, execDir, "old-binary")
	releaseServer(t, "v0.2.0", happyFiles(t, "new-binary"))

	var out strings.Builder
	if err := Run(context.Background(), "0.2.0", Options{}, &out); err != nil {
		t.Fatalf("Run = %v, want nil", err)
	}
	if got := out.String(); !strings.Contains(got, "ctmgr 0.2.0 is up to date (latest: v0.2.0)") {
		t.Errorf("output %q: missing the up-to-date line", got)
	}
	if c := contents(); c != "old-binary" {
		t.Errorf("up-to-date install mode replaced the binary: %q", c)
	}
}

func TestInstallChecksumMismatchLeavesEverythingUntouched(t *testing.T) {
	tmpDir := tmpArchiveDir(t)
	execDir := t.TempDir()
	_, contents := stageTarget(t, execDir, "old-binary")
	files := happyFiles(t, "new-binary")
	files["checksums.txt"] = []byte("0000000000000000000000000000000000000000000000000000000000000000  ctmgr_0.2.0_linux_amd64.tar.gz\n")
	releaseServer(t, "v0.2.0", files)

	var out strings.Builder
	err := Run(context.Background(), "0.1.0", Options{}, &out)

	if err == nil {
		t.Fatal("Run = nil, want a checksum-mismatch error")
	}
	for _, want := range []string{"checksum mismatch", "nothing was replaced"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q: missing %q", err, want)
		}
	}
	if c := contents(); c != "old-binary" {
		t.Errorf("target content = %q, want it untouched", c)
	}
	if entries, _ := os.ReadDir(execDir); len(entries) != 1 {
		t.Errorf("exec dir has leftovers: %v", entries)
	}
	if entries, _ := os.ReadDir(tmpDir); len(entries) != 0 {
		t.Errorf("temp dir has leftovers: %v", entries)
	}
}

func TestMissingPlatformAssetIsActionable(t *testing.T) {
	execDir := t.TempDir()
	_, contents := stageTarget(t, execDir, "old-binary")
	files := happyFiles(t, "new-binary")
	delete(files, "ctmgr_0.2.0_linux_amd64.tar.gz")
	releaseServer(t, "v0.2.0", files)

	var out strings.Builder
	err := Run(context.Background(), "0.1.0", Options{}, &out)

	if err == nil {
		t.Fatal("Run = nil, want a missing-asset error")
	}
	for _, want := range []string{
		"ctmgr_0.2.0_linux_amd64.tar.gz",
		"linux/amd64",
		"https://github.com/epiclabs-cc/ctmgr/releases/tag/v0.2.0",
	} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q: missing %q", err, want)
		}
	}
	if c := contents(); c != "old-binary" {
		t.Errorf("target content = %q, want it untouched", c)
	}
}

func TestNonLinuxHostMentionsLinuxOnlyReleases(t *testing.T) {
	execDir := t.TempDir()
	stageTarget(t, execDir, "old-binary")
	overridePlatform(t, "darwin", "arm64")
	releaseServer(t, "v0.2.0", happyFiles(t, "new-binary"))

	var out strings.Builder
	err := Run(context.Background(), "0.1.0", Options{}, &out)

	if err == nil {
		t.Fatal("Run = nil, want a linux-only error")
	}
	if !strings.Contains(err.Error(), "linux releases only") || !strings.Contains(err.Error(), "darwin/arm64") {
		t.Errorf("error %q: missing the linux-only explanation", err)
	}
}

func TestAPI500IsActionable(t *testing.T) {
	rawServer(t, func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	})

	var out strings.Builder
	err := Run(context.Background(), "0.1.0", Options{CheckOnly: true}, &out)
	if err == nil {
		t.Fatal("Run = nil, want an error")
	}
	for _, want := range []string{"cannot check for updates", "HTTP 500", releasesURL} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q: missing %q", err, want)
		}
	}
}

func TestMalformedJSONIsActionable(t *testing.T) {
	rawServer(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("<html>not json</html>"))
	})

	err := Run(context.Background(), "0.1.0", Options{CheckOnly: true}, &strings.Builder{})
	if err == nil {
		t.Fatal("Run = nil, want an error")
	}
	if !strings.Contains(err.Error(), "unexpected GitHub API response") {
		t.Errorf("error %q: missing the malformed-response explanation", err)
	}
}

func TestReleaseWithoutTagNameIsRejected(t *testing.T) {
	rawServer(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"assets":[]}`))
	})

	err := Run(context.Background(), "0.1.0", Options{CheckOnly: true}, &strings.Builder{})
	if err == nil || !strings.Contains(err.Error(), "no tag_name") {
		t.Fatalf("Run = %v, want a no-tag_name error", err)
	}
}

func TestLatestTagNotSemverIsRejected(t *testing.T) {
	releaseServer(t, "not-a-version", map[string][]byte{})

	err := Run(context.Background(), "0.1.0", Options{CheckOnly: true}, &strings.Builder{})
	if err == nil || !strings.Contains(err.Error(), "not a MAJOR.MINOR.PATCH version") {
		t.Fatalf("Run = %v, want an unparseable-latest-tag error", err)
	}
}

func TestTruncatedArchiveAbortsAndKeepsOriginal(t *testing.T) {
	tmpDir := tmpArchiveDir(t)
	execDir := t.TempDir()
	_, contents := stageTarget(t, execDir, "old-binary")

	full := buildArchive(t, []tarEntry{{name: "ctmgr", body: []byte("new-binary")}})
	// The checksum is over the truncated bytes, so the truncation itself
	// gets past verification and must be caught by the tar/gzip reader.
	files := releaseWithChecksum(t, full[:len(full)*3/4])
	releaseServer(t, "v0.2.0", files)

	var out strings.Builder
	err := Run(context.Background(), "0.1.0", Options{}, &out)
	if err == nil {
		t.Fatal("Run = nil, want a truncated-archive error")
	}
	if c := contents(); c != "old-binary" {
		t.Errorf("target content = %q, want it untouched", c)
	}
	if entries, _ := os.ReadDir(execDir); len(entries) != 1 {
		t.Errorf("exec dir has leftovers: %v", entries)
	}
	if entries, _ := os.ReadDir(tmpDir); len(entries) != 0 {
		t.Errorf("temp dir has leftovers: %v", entries)
	}
}

func TestTarEscapeEntryRejected(t *testing.T) {
	execDir := t.TempDir()
	_, contents := stageTarget(t, execDir, "old-binary")
	archive := buildArchive(t, []tarEntry{
		{name: "../evil", body: []byte("evil")},
		{name: "ctmgr", body: []byte("new-binary")},
	})
	releaseServer(t, "v0.2.0", releaseWithChecksum(t, archive))

	var out strings.Builder
	err := Run(context.Background(), "0.1.0", Options{}, &out)
	if err == nil {
		t.Fatal("Run = nil, want a path-escape error")
	}
	if !strings.Contains(err.Error(), "escapes the extraction root") {
		t.Errorf("error %q: missing the escape explanation", err)
	}
	if c := contents(); c != "old-binary" {
		t.Errorf("target content = %q, want it untouched", c)
	}
	if entries, _ := os.ReadDir(execDir); len(entries) != 1 {
		t.Errorf("exec dir has leftovers: %v", entries)
	}
}

func TestTarSymlinkEntryRejected(t *testing.T) {
	execDir := t.TempDir()
	_, contents := stageTarget(t, execDir, "old-binary")
	archive := buildArchive(t, []tarEntry{
		{name: "ctmgr", typ: tar.TypeSymlink, link: "/etc/passwd"},
	})
	releaseServer(t, "v0.2.0", releaseWithChecksum(t, archive))

	var out strings.Builder
	err := Run(context.Background(), "0.1.0", Options{}, &out)
	if err == nil {
		t.Fatal("Run = nil, want a symlink-rejection error")
	}
	if !strings.Contains(err.Error(), "symlink") {
		t.Errorf("error %q: missing the symlink explanation", err)
	}
	if c := contents(); c != "old-binary" {
		t.Errorf("target content = %q, want it untouched", c)
	}
}

func TestArchiveWithoutCtmgrEntryRejected(t *testing.T) {
	execDir := t.TempDir()
	_, contents := stageTarget(t, execDir, "old-binary")
	archive := buildArchive(t, []tarEntry{{name: "LICENSE", body: []byte("Apache-2.0")}})
	releaseServer(t, "v0.2.0", releaseWithChecksum(t, archive))

	err := Run(context.Background(), "0.1.0", Options{}, &strings.Builder{})
	if err == nil || !strings.Contains(err.Error(), "does not contain a ctmgr binary") {
		t.Fatalf("Run = %v, want a no-ctmgr-member error", err)
	}
	if c := contents(); c != "old-binary" {
		t.Errorf("target content = %q, want it untouched", c)
	}
}

func TestGITHUBTokenOnlyOnAPINotAssetDownloads(t *testing.T) {
	t.Setenv("GITHUB_TOKEN", "t0ken")
	execDir := t.TempDir()
	stageTarget(t, execDir, "old-binary")

	authSeen := map[string]string{}
	// The checksums.txt asset is dropped, so the run aborts before any
	// install; the header assertions are the point of this test.
	files := happyFiles(t, "new-binary")
	delete(files, "checksums.txt")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/repos/epiclabs-cc/ctmgr/releases/latest":
			authSeen["api"] = r.Header.Get("Authorization")
			rel := map[string]any{"tag_name": "v0.2.0"}
			rel["assets"] = []map[string]string{{
				"name":                 "ctmgr_0.2.0_linux_amd64.tar.gz",
				"browser_download_url": "http://" + r.Host + "/download/ctmgr_0.2.0_linux_amd64.tar.gz",
			}}
			_ = json.NewEncoder(w).Encode(rel)
		case strings.HasPrefix(r.URL.Path, "/download/"):
			authSeen["download"] = r.Header.Get("Authorization")
			_, _ = w.Write(files["ctmgr_0.2.0_linux_amd64.tar.gz"])
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(SetBaseURLForTests(srv.URL + "/repos/epiclabs-cc/ctmgr"))

	err := Run(context.Background(), "0.1.0", Options{}, &strings.Builder{})
	if err == nil || !strings.Contains(err.Error(), "no checksums.txt") {
		t.Fatalf("Run = %v, want a no-checksums error", err)
	}
	if authSeen["api"] != "Bearer t0ken" {
		t.Errorf("API Authorization = %q, want the bearer token", authSeen["api"])
	}
	if authSeen["download"] != "" {
		t.Errorf("asset download Authorization = %q, want none (the token must not leak to the CDN)", authSeen["download"])
	}
}

func TestMissingChecksumsAssetRefusesInstall(t *testing.T) {
	execDir := t.TempDir()
	_, contents := stageTarget(t, execDir, "old-binary")
	files := happyFiles(t, "new-binary")
	delete(files, "checksums.txt")
	releaseServer(t, "v0.2.0", files)

	err := Run(context.Background(), "0.1.0", Options{}, &strings.Builder{})
	if err == nil || !strings.Contains(err.Error(), "no checksums.txt") {
		t.Fatalf("Run = %v, want a no-checksums error", err)
	}
	if c := contents(); c != "old-binary" {
		t.Errorf("target content = %q, want it untouched", c)
	}
}

func TestContainerWarningPrinted(t *testing.T) {
	sentinel := filepath.Join(t.TempDir(), "dockerenv")
	if err := os.WriteFile(sentinel, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	prev := containerSentinel
	containerSentinel = sentinel
	t.Cleanup(func() { containerSentinel = prev })

	execDir := t.TempDir()
	stageTarget(t, execDir, "old-binary")
	releaseServer(t, "v0.2.0", happyFiles(t, "new-binary"))

	var out strings.Builder
	if err := Run(context.Background(), "0.1.0", Options{CheckOnly: true}, &out); err != nil {
		t.Fatalf("Run = %v, want nil", err)
	}
	got := out.String()
	warn := "warning: running inside a container — self-update replaces only the container-local binary; update the image instead (docker pull ghcr.io/epiclabs-cc/ctmgr:v0.2.0)"
	warnIdx := strings.Index(got, warn)
	availIdx := strings.Index(got, "available:")
	if warnIdx < 0 || availIdx < 0 || warnIdx > availIdx {
		t.Errorf("output %q: want the container warning before the available line", got)
	}
}

func TestParseSemver(t *testing.T) {
	cases := []struct {
		in   string
		want [3]int
		ok   bool
	}{
		{"0.1.2", [3]int{0, 1, 2}, true},
		{"v1.2.3", [3]int{1, 2, 3}, true},
		{"10.0.0", [3]int{10, 0, 0}, true},
		{"0.0.0-dev.abc", [3]int{}, false},
		{"dev", [3]int{}, false},
		{"1.2", [3]int{}, false},
		{"1.2.3.4", [3]int{}, false},
		{"", [3]int{}, false},
		{"v", [3]int{}, false},
		{"1.2.x", [3]int{}, false},
	}
	for _, c := range cases {
		got, ok := parseSemver(c.in)
		if ok != c.ok || got != c.want {
			t.Errorf("parseSemver(%q) = %v, %v; want %v, %v", c.in, got, ok, c.want, c.ok)
		}
	}
}

func TestChecksumForFormat(t *testing.T) {
	content := "abc123  ctmgr_0.1.0_linux_amd64.tar.gz\ndef456  checksums.txt\n"
	if got, ok := checksumFor(content, "ctmgr_0.1.0_linux_amd64.tar.gz"); !ok || got != "abc123" {
		t.Errorf("checksumFor = %q, %v; want abc123, true", got, ok)
	}
	if _, ok := checksumFor(content, "missing.tar.gz"); ok {
		t.Error("checksumFor(missing) = ok, want false")
	}
}
