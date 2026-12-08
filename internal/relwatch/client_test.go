package relwatch

// client_test.go covers the RelWatch HTTP client against the GROUNDED
// contract (RelWatch internal/api/routes.go): GET /api/v1/images, optional
// bearer token, the imageSummary shape with optional latest_* fields.
// httptest servers stand in for RelWatch; every test pins something the
// serve daemon's degrade-to-absent posture depends on.

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// relServer builds an httptest RelWatch stand-in that records the requests
// it received (path + Authorization header) and answers with code+body.
func relServer(t *testing.T, code int, body string) (*httptest.Server, *[]recordedRequest) {
	t.Helper()
	var seen []recordedRequest
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		seen = append(seen, recordedRequest{Path: r.URL.Path, Auth: r.Header.Get("Authorization"), Body: string(b)})
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(s.Close)
	return s, &seen
}

type recordedRequest struct {
	Path string
	Auth string
	Body string
}

// groundedImages is a valid GROUNDED image list: full shape for one image,
// omitempty-latest fields omitted for another, and an unknown field the
// tolerant parse must ignore.
const groundedImages = `[
  {
    "id": "8f3",
    "name": "web",
    "registry": "ghcr.io",
    "repo": "team/web",
    "created_at": "2026-11-30T10:00:00Z",
    "latest_tag": "2.1.0",
    "latest_digest": "sha256:aaa",
    "latest_observed_at": "2026-12-07T23:00:00Z"
  },
  {
    "id": "9c1",
    "name": "postgres",
    "registry": "docker.io",
    "repo": "library/postgres",
    "created_at": "2026-10-01T00:00:00Z",
    "future_field": {"nested": true}
  },
  {
    "id": "aa0",
    "name": "app",
    "registry": "quay.io",
    "repo": "acme/app",
    "created_at": "2026-09-01T00:00:00Z",
    "latest_tag": "3.1.0",
    "latest_digest": "sha256:bbb",
    "latest_observed_at": "2026-12-07T23:30:00Z"
  }
]`

// --- New: URL validation --------------------------------------------------

func TestNewValidatesURL(t *testing.T) {
	for _, bad := range []string{
		"", " ", "relwatch.example.com", "ftp://relwatch.example.com",
		"http://", "://nope",
	} {
		if _, err := New(bad, "tok"); err == nil {
			t.Errorf("New(%q) = nil error, want rejection", bad)
		} else if !strings.Contains(err.Error(), "http") && !strings.Contains(err.Error(), "URL") {
			t.Errorf("New(%q) error %q is not actionable about the URL", bad, err)
		}
	}
	// The grounded valid forms: http and https, trailing slash tolerated
	// (the images path must not double it).
	for _, good := range []string{"http://relwatch.example.com", "https://relwatch.internal:8443", "http://relwatch.example.com/"} {
		if _, err := New(good, ""); err != nil {
			t.Errorf("New(%q) = %v, want acceptance", good, err)
		}
	}
}

// --- Images: the grounded shape, tolerant parse, token handling -----------

func TestImagesGroundedShape(t *testing.T) {
	s, seen := relServer(t, http.StatusOK, groundedImages)
	c, err := New(s.URL, "secret-token")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	imgs, err := c.Images(context.Background())
	if err != nil {
		t.Fatalf("Images: %v", err)
	}
	if len(imgs) != 3 {
		t.Fatalf("Images = %d entries, want 3", len(imgs))
	}
	web := imgs[0]
	if web.ID != "8f3" || web.Name != "web" || web.Registry != "ghcr.io" || web.Repo != "team/web" ||
		web.CreatedAt != "2026-11-30T10:00:00Z" || web.LatestTag != "2.1.0" ||
		web.LatestDigest != "sha256:aaa" || web.LatestObservedAt != "2026-12-07T23:00:00Z" {
		t.Errorf("first image parsed wrong: %+v", web)
	}
	// Optional fields absent → empty strings, no error (the tolerant read).
	pg := imgs[1]
	if pg.LatestTag != "" || pg.LatestDigest != "" || pg.LatestObservedAt != "" {
		t.Errorf("image without latest_* should parse with empty optionals: %+v", pg)
	}

	// Request contract: the grounded path, GET, and the token — sent ONLY
	// to this client's base URL (here: the only URL it talks to).
	if len(*seen) != 1 {
		t.Fatalf("RelWatch received %d requests, want 1", len(*seen))
	}
	rec := (*seen)[0]
	if rec.Path != "/api/v1/images" {
		t.Errorf("request path = %q, want /api/v1/images", rec.Path)
	}
	if rec.Auth != "Bearer secret-token" {
		t.Errorf("Authorization = %q, want the bearer token", rec.Auth)
	}
}

func TestImagesTokenAbsentWithoutToken(t *testing.T) {
	s, seen := relServer(t, http.StatusOK, "[]")
	c, err := New(s.URL, "")
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if _, err := c.Images(context.Background()); err != nil {
		t.Fatalf("Images: %v", err)
	}
	if (*seen)[0].Auth != "" {
		t.Errorf("Authorization header sent with no token configured: %q", (*seen)[0].Auth)
	}
}

// --- Images: actionable failures ------------------------------------------

func TestImagesNon200IncludesStatusAndBodySnippet(t *testing.T) {
	s, _ := relServer(t, http.StatusForbidden, `{"error":"token required"}`)
	c, _ := New(s.URL, "wrong")
	_, err := c.Images(context.Background())
	if err == nil {
		t.Fatal("Images over HTTP 403 = nil error, want failure")
	}
	for _, want := range []string{"403", "Forbidden", "token required", s.URL} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q misses %q (must be actionable: status + body snippet + URL)", err, want)
		}
	}
}

func TestImagesMalformedBodyIsActionable(t *testing.T) {
	for _, body := range []string{`{"not":"an array"}`, `garbage {`, `null`} {
		s, _ := relServer(t, http.StatusOK, body)
		c, _ := New(s.URL, "")
		_, err := c.Images(context.Background())
		if body == `null` {
			// A JSON null decodes as a nil slice: the tolerant read treats
			// it as "RelWatch tracks nothing" (Availability below proves
			// the empty result is usable).
			continue
		}
		if err == nil {
			t.Errorf("Images over body %q = nil error, want actionable failure", body)
			continue
		}
		if !strings.Contains(err.Error(), "unexpected response") || !strings.Contains(err.Error(), s.URL) {
			t.Errorf("error %q does not name the unexpected response and URL", err)
		}
	}
}

func TestImagesBodyOverCapRefused(t *testing.T) {
	s, _ := relServer(t, http.StatusOK, strings.Repeat("[", bodyLimit+1))
	c, _ := New(s.URL, "")
	_, err := c.Images(context.Background())
	if err == nil {
		t.Fatal("Images over an oversized body = nil error, want cap refusal")
	}
	if !strings.Contains(err.Error(), "cap") {
		t.Errorf("error %q does not mention the cap (CWE-770 posture)", err)
	}
}

func TestImagesCanceledContextIsActionable(t *testing.T) {
	// A hanging RelWatch bounded by the caller's context (the daemon bounds
	// to 3s per request; the test cancels immediately) must fail with an
	// error that names the URL — the operator's actionable hook.
	s, _ := relServer(t, http.StatusOK, "[]")
	c, _ := New(s.URL, "")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := c.Images(ctx)
	if err == nil {
		t.Fatal("Images with a canceled context = nil error, want failure")
	}
	if !strings.Contains(err.Error(), s.URL) {
		t.Errorf("error %q does not name the RelWatch URL", err)
	}
}

// --- ParseImageRef: the registry/repo/tag split ----------------------------

func TestParseImageRef(t *testing.T) {
	cases := []struct {
		ref            string
		reg, repo, tag string
	}{
		{"web:1.0", "docker.io", "web", "1.0"},
		{"nginx", "docker.io", "nginx", ""},
		{"team/web:2.3.1", "docker.io", "team/web", "2.3.1"},
		{"ghcr.io/team/web:1.0", "ghcr.io", "team/web", "1.0"},
		{"ghcr.io/team/web", "ghcr.io", "team/web", ""},
		{"registry.example.com:5000/team/web:1.2", "registry.example.com:5000", "team/web", "1.2"},
		{"registry.example.com:5000/team/web", "registry.example.com:5000", "team/web", ""},
		{"localhost/web:1.0", "localhost", "web", "1.0"},
		{"index.docker.io/library/nginx:1.27", "docker.io", "library/nginx", "1.27"},
		{"registry-1.docker.io/acme/app:3.0", "docker.io", "acme/app", "3.0"},
		{"docker.io/library/postgres:16.4", "docker.io", "library/postgres", "16.4"},
		{"web@sha256:abc", "docker.io", "web", ""},
		{"ghcr.io/team/web@sha256:abc", "ghcr.io", "team/web", ""},
		{"ghcr.io/team/web:1.0@sha256:abc", "ghcr.io", "team/web", "1.0"},
	}
	for _, tc := range cases {
		reg, repo, tag := ParseImageRef(tc.ref)
		if reg != tc.reg || repo != tc.repo || tag != tc.tag {
			t.Errorf("ParseImageRef(%q) = (%q, %q, %q), want (%q, %q, %q)",
				tc.ref, reg, repo, tag, tc.reg, tc.repo, tc.tag)
		}
	}
}

// --- Availability: matching + semver pointer semantics ---------------------

// avOf fetches availability for refs and fails the test on any transport
// error (matching behavior is asserted separately from client behavior).
func avOf(t *testing.T, c *Client, refs ...string) map[string]Availability {
	t.Helper()
	m, err := c.Availability(context.Background(), refs)
	if err != nil {
		t.Fatalf("Availability: %v", err)
	}
	return m
}

func TestAvailabilitySemverPointerSemantics(t *testing.T) {
	s, _ := relServer(t, http.StatusOK, groundedImages)
	c, _ := New(s.URL, "")

	m := avOf(t, c, "ghcr.io/team/web:2.0.1", "ghcr.io/team/web:2.1.0", "ghcr.io/team/web:3.0.0")

	// Older than latest → pointer to true.
	a := m["ghcr.io/team/web:2.0.1"]
	if a.UpdateAvailable == nil || !*a.UpdateAvailable {
		t.Errorf("2.0.1 vs latest 2.1.0: UpdateAvailable = %v, want pointer(true)", a.UpdateAvailable)
	}
	if a.LatestTag != "2.1.0" || a.LatestDigest != "sha256:aaa" || a.ObservedAt != "2026-12-07T23:00:00Z" {
		t.Errorf("availability fields wrong: %+v", a)
	}
	// Equal → pointer to false (a real false, not nil: "no update" is a
	// positive claim, distinct from "cannot compare").
	a = m["ghcr.io/team/web:2.1.0"]
	if a.UpdateAvailable == nil || *a.UpdateAvailable {
		t.Errorf("2.1.0 vs latest 2.1.0: UpdateAvailable = %v, want pointer(false)", a.UpdateAvailable)
	}
	// Newer than latest (a rollback scenario) → pointer to false too.
	a = m["ghcr.io/team/web:3.0.0"]
	if a.UpdateAvailable == nil || *a.UpdateAvailable {
		t.Errorf("3.0.0 vs latest 2.1.0: UpdateAvailable = %v, want pointer(false)", a.UpdateAvailable)
	}
}

func TestAvailabilityNonSemverTagNilPointerWithNote(t *testing.T) {
	s, _ := relServer(t, http.StatusOK, groundedImages)
	c, _ := New(s.URL, "")

	// Non-semver CONFIGURED tag ("latest"): nil pointer + note.
	m := avOf(t, c, "ghcr.io/team/web:latest")
	a := m["ghcr.io/team/web:latest"]
	if a.UpdateAvailable != nil {
		t.Errorf("non-semver ref tag: UpdateAvailable = %v, want nil", a.UpdateAvailable)
	}
	if a.LatestTag != "2.1.0" {
		t.Errorf("latest_tag lost on a non-semver ref: %+v", a)
	}
	if a.Note != "latest seen: 2.1.0 (not semver-comparable)" {
		t.Errorf("Note = %q, want the not-semver-comparable note", a.Note)
	}

	// Non-semver LATEST tag: same nil-pointer + note rule.
	nonSemverLatest := `[{"id":"x","name":"app","registry":"quay.io","repo":"acme/app","latest_tag":"3.1.0-rc.2","latest_digest":"sha256:bbb"}]`
	s2, _ := relServer(t, http.StatusOK, nonSemverLatest)
	c2, _ := New(s2.URL, "")
	m = avOf(t, c2, "quay.io/acme/app:3.0.0")
	a = m["quay.io/acme/app:3.0.0"]
	if a.UpdateAvailable != nil {
		t.Errorf("non-semver latest_tag: UpdateAvailable = %v, want nil", a.UpdateAvailable)
	}
	if a.Note != "latest seen: 3.1.0-rc.2 (not semver-comparable)" {
		t.Errorf("Note = %q, want the not-semver-comparable note", a.Note)
	}
}

func TestAvailabilityRegistryMatchingAndAliases(t *testing.T) {
	s, _ := relServer(t, http.StatusOK, groundedImages)
	c, _ := New(s.URL, "")

	// Exact registry match works…
	m := avOf(t, c, "quay.io/acme/app:3.0.0")
	if a := m["quay.io/acme/app:3.0.0"]; a.UpdateAvailable == nil || !*a.UpdateAvailable {
		t.Errorf("quay.io match failed: %+v", a)
	}
	// …registry mismatch does NOT (repo "team/web" on a different
	// registry must not borrow ghcr.io's data).
	m = avOf(t, c, "quay.io/team/web:1.0.0")
	if _, ok := m["quay.io/team/web:1.0.0"]; ok {
		t.Errorf("registry mismatch matched anyway: %+v", m)
	}

	// Docker Hub aliases normalize BOTH directions: RelWatch recording
	// index.docker.io / registry-1.docker.io matches a docker.io ref, and
	// an aliased ref matches RelWatch's docker.io entry.
	aliasList := `[
      {"id":"1","registry":"index.docker.io","repo":"acme/one","latest_tag":"2.0.0"},
      {"id":"2","registry":"registry-1.docker.io","repo":"acme/two","latest_tag":"2.0.0"},
      {"id":"3","registry":"docker.io","repo":"acme/three","latest_tag":"2.0.0"}
    ]`
	s2, _ := relServer(t, http.StatusOK, aliasList)
	c2, _ := New(s2.URL, "")
	m = avOf(t, c2,
		"index.docker.io/acme/one:1.0.0",        // ref alias ↔ RelWatch alias
		"acme/two:1.0.0",                        // implicit docker.io ↔ RelWatch registry-1 alias
		"registry-1.docker.io/acme/three:1.0.0", // ref alias ↔ RelWatch docker.io
	)
	for _, ref := range []string{"index.docker.io/acme/one:1.0.0", "acme/two:1.0.0", "registry-1.docker.io/acme/three:1.0.0"} {
		a := m[ref]
		if a.UpdateAvailable == nil || !*a.UpdateAvailable {
			t.Errorf("alias normalization failed for %s: %+v", ref, a)
		}
	}
}

func TestAvailabilityAmbiguousMatchIsNotedNotGuessed(t *testing.T) {
	list := `[
      {"id":"1","registry":"docker.io","repo":"acme/dup","latest_tag":"2.0.0"},
      {"id":"2","registry":"docker.io","repo":"acme/dup","latest_tag":"9.9.9"}
    ]`
	s, _ := relServer(t, http.StatusOK, list)
	c, _ := New(s.URL, "")
	m := avOf(t, c, "acme/dup:1.0")
	a := m["acme/dup:1.0"]
	if a.UpdateAvailable != nil || a.LatestTag != "" {
		t.Errorf("ambiguous match produced availability: %+v", a)
	}
	if !strings.Contains(a.Note, `2 RelWatch images match repo "acme/dup"`) {
		t.Errorf("ambiguous Note = %q, want a no-availability note naming the repo", a.Note)
	}
}

func TestAvailabilityUnmatchedRepoIsAbsent(t *testing.T) {
	s, _ := relServer(t, http.StatusOK, groundedImages)
	c, _ := New(s.URL, "")
	m := avOf(t, c, "docker.io/nosuch/repo:1.0")
	if len(m) != 0 {
		t.Errorf("unmatched ref should be absent from the map, got %+v", m)
	}
	// An empty reference names nothing and never panics.
	m = avOf(t, c, "", "  ")
	if len(m) != 0 {
		t.Errorf("blank refs should be skipped, got %+v", m)
	}
}

func TestAvailabilityDigestPinnedHasNoUpdateClaim(t *testing.T) {
	digestList := `[{"id":"1","registry":"docker.io","repo":"acme/pin","latest_tag":"2.0.0","latest_digest":"sha256:ccc"}]`
	s, _ := relServer(t, http.StatusOK, digestList)
	c, _ := New(s.URL, "")
	m := avOf(t, c, "acme/pin@sha256:ddd")
	a := m["acme/pin@sha256:ddd"]
	if a.UpdateAvailable != nil {
		t.Errorf("digest-pinned ref: UpdateAvailable = %v, want nil (a digest pins an exact image)", a.UpdateAvailable)
	}
	if a.LatestTag != "2.0.0" || a.LatestDigest != "sha256:ccc" {
		t.Errorf("digest-pinned ref lost the informational fields: %+v", a)
	}
}

func TestAvailabilityEmptyRelWatchListYieldsEmptyMap(t *testing.T) {
	s, _ := relServer(t, http.StatusOK, "[]")
	c, _ := New(s.URL, "")
	m := avOf(t, c, "web:1.0", "ghcr.io/team/web:2.0")
	if len(m) != 0 {
		t.Errorf("empty RelWatch list should yield an empty map, got %+v", m)
	}
}

// TestAvailabilityOneFetchPerCall pins the "fetch ONCE per Availability
// call" contract the serve daemon's per-request cost budget relies on.
func TestAvailabilityOneFetchPerCall(t *testing.T) {
	s, seen := relServer(t, http.StatusOK, groundedImages)
	c, _ := New(s.URL, "")
	if _, err := c.Availability(context.Background(), []string{"web:1.0", "app:3.0", "ghcr.io/team/web:2.0.0"}); err != nil {
		t.Fatalf("Availability: %v", err)
	}
	if len(*seen) != 1 {
		t.Errorf("RelWatch received %d requests for one Availability call, want 1", len(*seen))
	}
}

// TestImagesNullListTolerated: the `null` body case skipped in the
// malformed test — decoded as an empty, usable list.
func TestImagesNullListTolerated(t *testing.T) {
	s, _ := relServer(t, http.StatusOK, `null`)
	c, _ := New(s.URL, "")
	imgs, err := c.Images(context.Background())
	if err != nil {
		t.Fatalf("Images over a null body: %v", err)
	}
	if len(imgs) != 0 {
		t.Errorf("Images over null = %v, want empty", imgs)
	}
}

// TestAvailabilityErrorSurfacesFromImages: an unreachable RelWatch fails
// Availability with the same actionable error Images produced.
func TestAvailabilityErrorSurfacesFromImages(t *testing.T) {
	s, _ := relServer(t, http.StatusInternalServerError, "boom")
	c, _ := New(s.URL, "")
	_, err := c.Availability(context.Background(), []string{"web:1.0"})
	if err == nil {
		t.Fatal("Availability over a failing RelWatch = nil error, want failure")
	}
	if !strings.Contains(err.Error(), "500") {
		t.Errorf("error %q does not carry the status", err)
	}
}

// TestRelImageUnmarshalIsTolerant is a direct parse check of the grounded
// shape independent of the HTTP plumbing (a wire change upstream lands
// here first).
func TestRelImageUnmarshalIsTolerant(t *testing.T) {
	var imgs []RelImage
	if err := json.Unmarshal([]byte(groundedImages), &imgs); err != nil {
		t.Fatalf("grounded shape does not unmarshal: %v", err)
	}
	if imgs[1].Repo != "library/postgres" {
		t.Errorf("tolerant parse lost repo: %+v", imgs[1])
	}
}
