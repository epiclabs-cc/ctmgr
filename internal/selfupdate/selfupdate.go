// Package selfupdate implements `ctmgr self-update`: check for, and
// optionally install, newer published releases from GitHub
// epiclabs-cc/ctmgr (ADR-0011).
//
// # Release artifact contract
//
// Self-update depends on GoReleaser's release artifact layout — see
// .goreleaser.yaml, which documents the coupling in the other direction
// too. A GitHub release vX.Y.Z carries, and self-update consumes:
//
//   - archives named ctmgr_<version-without-v>_<os>_<arch>.tar.gz —
//     GoReleaser's default archives naming uses {{.Version}}, which is the
//     release tag MINUS its leading `v` (tag v0.1.0 → archive
//     ctmgr_0.1.0_linux_amd64.tar.gz; see .goreleaser.yaml); each archive
//     contains the `ctmgr` binary plus LICENSE and README.md; and
//   - a `checksums.txt` asset (GoReleaser's `checksum.name_template`)
//     with one "<sha256>  <filename>" line per artifact.
//
// If the repository ever moves or the artifact layout changes, update
// both .goreleaser.yaml and this package together.
//
// Security posture: the archive is verified against checksums.txt before
// anything is extracted or replaced (CWE-354), only the single expected
// `ctmgr` member is extracted — path-escaping entries (`..`, absolute
// paths) and symlinks are rejected outright (CWE-22), and every network
// response is size-capped (CWE-770). No third-party dependencies are
// introduced (ADR-0001): net/http, archive/tar, compress/gzip,
// crypto/sha256 only.
package selfupdate

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// repoSlug and releasesURL: the repository self-update talks to. Change
// both (and .goreleaser.yaml / the workflows) if the repository moves.
const (
	repoSlug    = "epiclabs-cc/ctmgr"
	releasesURL = "https://github.com/epiclabs-cc/ctmgr/releases"
	ghcrImage   = "ghcr.io/epiclabs-cc/ctmgr"
)

// Test seams. Production code never touches these; tests override them
// (and must not run in parallel while doing so).
var (
	// baseURL is the GitHub API root for the repository; the latest-release
	// endpoint is baseURL + "/releases/latest". Asset download URLs come
	// from the API response itself (browser_download_url), so tests point
	// baseURL at one httptest server that serves both the API JSON and the
	// assets.
	baseURL = "https://api.github.com/repos/" + repoSlug
	// executable is the "path of the currently running ctmgr binary" seam.
	executable = os.Executable
	// platform is the runtime.GOOS/GOARCH seam.
	platform = func() (string, string) { return runtime.GOOS, runtime.GOARCH }
	// containerSentinel marks a containerized environment. The Docker
	// convention is /.dockerenv; overridable only for tests.
	containerSentinel = "/.dockerenv"
)

// SetBaseURLForTests points the GitHub API client at url (an httptest
// server). It is a test seam — selfupdate's own tests and the cmd tests —
// and must be restored with the returned function.
func SetBaseURLForTests(url string) (restore func()) {
	prev := baseURL
	baseURL = url
	return func() { baseURL = prev }
}

// httpTimeout caps every self-update network request; a hung mirror must
// not hang the CLI for minutes.
const httpTimeout = 30 * time.Second

// Response size caps (CWE-770): a compromised or broken source cannot
// balloon memory or disk. The asset cap is generous (a release archive is
// a few MB; 200 MB leaves enormous headroom) but finite.
const (
	apiLimit   = 1 << 20   // 1 MiB: API JSON and checksums.txt
	assetLimit = 200 << 20 // 200 MiB: release archives
)

var httpClient = &http.Client{Timeout: httpTimeout}

// Options configures Run. The zero value is the default install-in-place
// behavior; CheckOnly turns the command into a dry-run that never writes.
type Options struct {
	CheckOnly bool
}

// ghRelease is the slice of GitHub's release JSON self-update consumes.
type ghRelease struct {
	TagName string    `json:"tag_name"`
	HTMLURL string    `json:"html_url"` // human-readable release page
	Assets  []ghAsset `json:"assets"`
}

// ghAsset is one release artifact.
type ghAsset struct {
	Name               string `json:"name"`
	BrowserDownloadURL string `json:"browser_download_url"`
}

// url returns the release's human-readable page, falling back to a
// constructed releases URL when the API omits it.
func (r ghRelease) url() string {
	if r.HTMLURL != "" {
		return r.HTMLURL
	}
	return releasesURL
}

// asset finds a release asset by exact file name.
func (r ghRelease) asset(name string) (ghAsset, bool) {
	for _, a := range r.Assets {
		if a.Name == name {
			return a, true
		}
	}
	return ghAsset{}, false
}

// Run checks GitHub for a release newer than currentVersion and, unless
// opts.CheckOnly, installs it over the running binary. Progress and
// results are written to stdout; every failure is actionable.
func Run(ctx context.Context, currentVersion string, opts Options, stdout io.Writer) error {
	rel, err := latestRelease(ctx)
	if err != nil {
		return err
	}

	latest, ok := parseSemver(rel.TagName)
	if !ok {
		return cannotCheck(fmt.Errorf("latest release tag %q is not a MAJOR.MINOR.PATCH version", rel.TagName))
	}

	// An unparseable current version (e.g. the 0.0.0-dev.<sha> stamp of a
	// CI or source build) is a development build: say so and treat it as
	// older than any real release.
	cur, curOK := parseSemver(currentVersion)
	if !curOK {
		_, _ = fmt.Fprintf(stdout, "note: running a development build (%s); treating it as older than %s\n",
			currentVersion, rel.TagName)
	}

	if curOK && cmpSemver(cur, latest) >= 0 {
		_, _ = fmt.Fprintf(stdout, "ctmgr %s is up to date (latest: %s)\n", currentVersion, rel.TagName)
		return nil
	}

	if inContainer() {
		// Container caveat (ADR-0011): the image tag is the upgrade path.
		// Self-update only mutates the container-local binary, so warn —
		// then proceed (an owner decision: the warning may be exactly what
		// a container user wants in a pinch, but the image is the real
		// upgrade path).
		_, _ = fmt.Fprintf(stdout, "warning: running inside a container — self-update replaces only the container-local binary; update the image instead (docker pull %s:%s)\n",
			ghcrImage, rel.TagName)
	}

	if opts.CheckOnly {
		_, _ = fmt.Fprintf(stdout, "ctmgr %s → %s available: %s\n", currentVersion, rel.TagName, rel.url())
		return nil
	}

	return install(ctx, currentVersion, rel, stdout)
}

// latestRelease fetches and parses the repository's latest GitHub release.
// Every failure wraps into an actionable "cannot check for updates" error
// that names the releases page.
func latestRelease(ctx context.Context) (ghRelease, error) {
	rel, err := fetchRelease(ctx)
	if err != nil {
		return ghRelease{}, cannotCheck(err)
	}
	return rel, nil
}

func fetchRelease(ctx context.Context) (ghRelease, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/releases/latest", nil)
	if err != nil {
		return ghRelease{}, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	// GITHUB_TOKEN raises the API rate limit (60/h anonymous). It is sent
	// ONLY to the API host, never on asset downloads — those redirect to
	// GitHub's CDN and would leak the token there.
	if tok := os.Getenv("GITHUB_TOKEN"); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return ghRelease{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return ghRelease{}, fmt.Errorf("GitHub API returned HTTP %s", resp.Status)
	}
	body, err := readCapped(resp.Body, apiLimit)
	if err != nil {
		return ghRelease{}, err
	}
	var rel ghRelease
	if err := json.Unmarshal(body, &rel); err != nil {
		return ghRelease{}, fmt.Errorf("unexpected GitHub API response: %w", err)
	}
	if rel.TagName == "" {
		return ghRelease{}, errors.New("GitHub API response has no tag_name")
	}
	return rel, nil
}

// cannotCheck wraps every update-check failure into one actionable message.
func cannotCheck(err error) error {
	return fmt.Errorf("cannot check for updates: %v; check %s", err, releasesURL)
}

// install downloads, verifies, and atomically replaces the running binary.
// currentVersion is only needed for the progress lines.
func install(ctx context.Context, currentVersion string, rel ghRelease, stdout io.Writer) error {
	goos, goarch := platform()
	// GoReleaser names release archives with {{.Version}} — the tag
	// WITHOUT its leading `v` (tag v0.1.0 → ctmgr_0.1.0_linux_amd64.tar.gz;
	// see .goreleaser.yaml) — so the selector must strip the `v` too.
	// TrimPrefix is a no-op for v-less tags, which keeps the selector safe
	// if the naming convention ever drops the v-prefix upstream.
	ver := strings.TrimPrefix(rel.TagName, "v")
	archiveName := fmt.Sprintf("ctmgr_%s_%s_%s.tar.gz", ver, goos, goarch)
	asset, ok := rel.asset(archiveName)
	if !ok {
		if goos != "linux" {
			return fmt.Errorf("self-update ships linux releases only and this host is %s/%s; download manually from %s",
				goos, goarch, rel.url())
		}
		return fmt.Errorf("release %s has no asset %s (platform %s/%s); download manually from %s",
			rel.TagName, archiveName, goos, goarch, rel.url())
	}
	if err := validateAssetURL(asset.BrowserDownloadURL); err != nil {
		return err
	}

	_, _ = fmt.Fprintf(stdout, "downloading %s from %s\n", archiveName, asset.BrowserDownloadURL)

	archivePath, err := downloadArchive(ctx, asset.BrowserDownloadURL)
	if err != nil {
		return err
	}
	// The archive is only needed until the binary is extracted; whatever
	// happens next, the temp file does not outlive this function.
	defer func() { _ = os.Remove(archivePath) }()

	if err := verifyChecksum(ctx, rel, archiveName, archivePath); err != nil {
		return err
	}

	// Replace the running binary. os.Executable resolves the real binary
	// path (on Linux via /proc/self/exe), so a launch through a symlink
	// lands the update next to the actual file — documented choice: no
	// extra EvalSymlinks pass.
	execPath, err := executable()
	if err != nil {
		return fmt.Errorf("cannot determine the current ctmgr executable: %w", err)
	}
	newPath := filepath.Join(filepath.Dir(execPath), fmt.Sprintf("ctmgr.new-%d", os.Getpid()))
	if err := extractBinary(archivePath, newPath); err != nil {
		_ = os.Remove(newPath)
		return err
	}
	// Explicit chmod (not just the OpenFile mode) so the result is 0755
	// regardless of umask. Choice: always 0755, not "preserve the current
	// mode" — a release binary is world-executable, and inheriting a
	// nonstandard mode from the old file buys nothing.
	if err := os.Chmod(newPath, 0o755); err != nil {
		_ = os.Remove(newPath)
		return fmt.Errorf("setting mode on %s: %w", newPath, err)
	}
	if err := os.Rename(newPath, execPath); err != nil {
		_ = os.Remove(newPath)
		return fmt.Errorf("replacing %s: %w (nothing was changed; retry, or download manually from %s)",
			execPath, err, rel.url())
	}

	_, _ = fmt.Fprintf(stdout, "installed: replaced %s with %s — run 'ctmgr version' to confirm\n", execPath, rel.TagName)
	return nil
}

// validateAssetURL refuses non-HTTP(S) download URLs before anything is
// fetched; the URL comes from the API response, so it is checked, not
// trusted blindly.
func validateAssetURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") {
		return fmt.Errorf("release asset URL %q is not a valid http(s) URL; check %s", raw, releasesURL)
	}
	return nil
}

// downloadArchive streams the release archive into a temp file (created
// with os.CreateTemp, so a 0600 mode regardless of umask — the file is
// never executed, only read back). It returns the temp path; the caller
// removes it.
func downloadArchive(ctx context.Context, rawURL string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return "", err
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("download release archive: %w; check %s", err, releasesURL)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("download release archive: HTTP %s; check %s", resp.Status, releasesURL)
	}

	tmp, err := os.CreateTemp("", "ctmgr-selfupdate-*.tar.gz")
	if err != nil {
		return "", fmt.Errorf("create temp file: %w", err)
	}
	n, err := io.Copy(tmp, io.LimitReader(resp.Body, assetLimit+1))
	if err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmp.Name())
		return "", fmt.Errorf("download release archive: %w; check %s", err, releasesURL)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmp.Name())
		return "", err
	}
	if n > assetLimit {
		_ = os.Remove(tmp.Name())
		return "", fmt.Errorf("release archive exceeds the %d MB download cap — refusing it; check %s",
			assetLimit>>20, releasesURL)
	}
	return tmp.Name(), nil
}

// verifyChecksum checks the downloaded archive's sha256 against the
// release's checksums.txt. On any mismatch the archive is deleted and an
// error is returned; NOTHING is ever extracted or replaced on a mismatch
// (CWE-354 posture).
func verifyChecksum(ctx context.Context, rel ghRelease, archiveName, archivePath string) error {
	asset, ok := rel.asset("checksums.txt")
	if !ok {
		return fmt.Errorf("release %s has no checksums.txt asset — refusing to install an unverified archive; download manually from %s",
			rel.TagName, rel.url())
	}
	if err := validateAssetURL(asset.BrowserDownloadURL); err != nil {
		return err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, asset.BrowserDownloadURL, nil)
	if err != nil {
		return err
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("download checksums.txt: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("download checksums.txt: HTTP %s", resp.Status)
	}
	body, err := readCapped(resp.Body, apiLimit)
	if err != nil {
		return err
	}

	want, ok := checksumFor(string(body), archiveName)
	if !ok {
		return fmt.Errorf("checksums.txt of release %s has no entry for %s — refusing to install an unverified archive",
			rel.TagName, archiveName)
	}
	got, err := sha256File(archivePath)
	if err != nil {
		return err
	}
	if !strings.EqualFold(got, want) {
		return fmt.Errorf("checksum mismatch for %s: expected %s, got %s — the download is corrupt or tampered with; nothing was replaced; retry, or download manually from %s",
			archiveName, want, got, rel.url())
	}
	return nil
}

// checksumFor parses GoReleaser's checksums.txt format: one
// "<sha256>  <filename>" line per artifact (two-space separator per the
// BSD-sums convention; whitespace-lenient on purpose).
func checksumFor(content, filename string) (string, bool) {
	for _, line := range strings.Split(content, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[1] == filename {
			return fields[0], true
		}
	}
	return "", false
}

func sha256File(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// extractBinary reads the verified archive and writes only its single
// expected `ctmgr` member to dest. Rules:
//
//   - entries named exactly `ctmgr` (after cleaning) are extracted — the
//     first one; a duplicate is an error;
//   - LICENSE / README.md and similar benign siblings are skipped;
//   - path-escaping entries (`..` components, absolute paths) and
//     symlink/hardlink entries are rejected with an error (CWE-22);
//   - an archive without a `ctmgr` member is an error.
//
// On any error the caller removes the partial dest file.
func extractBinary(archivePath, dest string) error {
	f, err := os.Open(archivePath)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return fmt.Errorf("open release archive: %w", err)
	}
	defer func() { _ = gz.Close() }()

	tr := tar.NewReader(gz)
	found := false
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			if found {
				_ = os.Remove(dest) // a later corrupt entry must not leave a half-written binary
				return fmt.Errorf("read release archive: %w", err)
			}
			return fmt.Errorf("read release archive: %w", err)
		}
		name := path.Clean(hdr.Name)
		if name == "." || strings.HasPrefix(name, "../") || name == ".." || path.IsAbs(hdr.Name) {
			return fmt.Errorf("release archive entry %q escapes the extraction root — refusing the archive", hdr.Name)
		}
		if hdr.Typeflag == tar.TypeSymlink || hdr.Typeflag == tar.TypeLink {
			return fmt.Errorf("release archive entry %q is a %s — refusing the archive",
				hdr.Name, map[byte]string{tar.TypeSymlink: "symlink", tar.TypeLink: "hardlink"}[hdr.Typeflag])
		}
		if name != "ctmgr" {
			continue // LICENSE, README.md, ...
		}
		if found {
			return fmt.Errorf("release archive contains a duplicate ctmgr entry — refusing the archive")
		}
		out, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o755)
		if err != nil {
			return err
		}
		if _, err := io.Copy(out, tr); err != nil {
			_ = out.Close()
			_ = os.Remove(dest)
			return fmt.Errorf("extract ctmgr from release archive: %w", err)
		}
		if err := out.Close(); err != nil {
			_ = os.Remove(dest)
			return err
		}
		found = true
	}
	if !found {
		return errors.New("release archive does not contain a ctmgr binary — refusing it")
	}
	return nil
}

// inContainer reports whether this process runs inside a (Docker-style)
// container, via the /.dockerenv sentinel.
func inContainer() bool {
	_, err := os.Stat(containerSentinel)
	return err == nil
}

// readCapped reads at most limit bytes and errors when the source is
// larger (CWE-770): truncation is detected, never silently accepted.
func readCapped(r io.Reader, limit int64) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > limit {
		return nil, fmt.Errorf("response exceeds the %d MB cap", limit>>20)
	}
	return body, nil
}

// parseSemver parses a strict MAJOR.MINOR.PATCH version (a single leading
// `v` allowed). Anything else — pre-release suffixes like
// `0.0.0-dev.abc` included — is reported as unparseable.
func parseSemver(v string) ([3]int, bool) {
	v = strings.TrimPrefix(v, "v")
	parts := strings.Split(v, ".")
	if len(parts) != 3 {
		return [3]int{}, false
	}
	var out [3]int
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return [3]int{}, false
		}
		out[i] = n
	}
	return out, true
}

// cmpSemver returns -1, 0, or 1 as a sorts before, equal to, or after b.
func cmpSemver(a, b [3]int) int {
	for i := range a {
		switch {
		case a[i] < b[i]:
			return -1
		case a[i] > b[i]:
			return 1
		}
	}
	return 0
}
