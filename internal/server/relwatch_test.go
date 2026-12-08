package server

// relwatch_test.go — Phase 2 pass 5 (ADR-0013): the RelWatch
// read-integration in the status API and the dashboard host page.
//
// Two fakes meet here: the cannedRunner (the ADR-0008 SSH fake from
// dashboard_test.go) provides the stack statuses, and an httptest server
// stands in for RelWatch serving the GROUNDED image list (the same shape
// internal/relwatch's own tests pin). The config's serve.relwatch.url
// points at the httptest server directly — no extra seam needed, the
// client is built from config at New.
//
// The pinned posture: one RelWatch fetch per request; degrade to absent on
// ANY failure (never an error response, never a 500); update_available
// only for the IMG_TAG primary var when the configured tag is running.

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/epiclabs-cc/ctmgr/internal/config"
)

// relwatchFake is one RelWatch stand-in: canned body + status, request
// counter, and (optionally) a bearer token the fake REQUIREs — proving the
// daemon actually presents the configured token.
type relwatchFake struct {
	URL     string
	Fetches *atomic.Int64
}

func newRelwatchFake(t *testing.T, code int, body string, wantToken string) relwatchFake {
	t.Helper()
	var fetches atomic.Int64
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/images" {
			t.Errorf("RelWatch fake got unexpected path %q", r.URL.Path)
		}
		if auth := r.Header.Get("Authorization"); auth != wantToken {
			t.Errorf("RelWatch fake got Authorization %q, want %q", auth, wantToken)
		}
		fetches.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(s.Close)
	return relwatchFake{URL: s.URL, Fetches: &fetches}
}

// relStackFixture is the canned one-stack host this file's tests render:
// IMG_TAG=1.0 tracked and running web:1.0 (OK), or overridden per test.
func relStackFixture(env, ps string) *cannedRunner {
	return newCannedRunner().add("web", stackFixture{
		env:      env,
		usedVars: "${IMG_TAG}\n",
		ps:       ps,
	})
}

// withRelwatch builds a test server with both fakes wired: the canned
// runner over the connect seam and serve.relwatch.url at the RelWatch fake.
func withRelwatch(t *testing.T, cr *cannedRunner, rw relwatchFake, token string) *testServer {
	t.Helper()
	cfg := testConfig(t)
	cfg.Serve = config.ServeConfig{RelWatch: &config.RelWatchConfig{URL: rw.URL, Token: token}}
	ts := newTestServer(t, cfg)
	ts.sv.connect = func(_ context.Context, _ config.HostConfig) (runnerCloser, error) {
		return cr, nil
	}
	return ts
}

// webImageList is a RelWatch image list that knows the repo "web" (docker
// hub) at latest 2.1.0.
const webImageList = `[{"id":"1","name":"web","registry":"docker.io","repo":"web","created_at":"2026-11-30T00:00:00Z","latest_tag":"2.1.0","latest_digest":"sha256:aaa","latest_observed_at":"2026-12-07T23:00:00Z"}]`

// --- status API: the relwatch map ----------------------------------------

func TestStatusAPIRelWatchUpdateAvailable(t *testing.T) {
	rw := newRelwatchFake(t, http.StatusOK, webImageList, "Bearer rw-secret")
	ts := withRelwatch(t, relStackFixture("IMG_TAG=1.0\n", `[{"Service":"app","Image":"web:1.0","State":"running"}]`), rw, "rw-secret")
	_, token, _ := ts.login(t, "admin", "password123")

	w := ts.do(t, http.MethodGet, "/api/v1/hosts/default/stacks/web/status", bearerHeader(token), "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %q)", w.Code, w.Body.String())
	}
	var resp stackStatusJSON
	decodeInto(t, w, &resp)
	if resp.State != "OK" {
		t.Fatalf("state = %q, want OK (the fixture runs the configured tag)", resp.State)
	}
	entry, ok := resp.RelWatch["web"]
	if !ok {
		t.Fatalf("no relwatch entry for repo web: %+v", resp.RelWatch)
	}
	if entry.LatestTag != "2.1.0" {
		t.Errorf("latest_tag = %q, want 2.1.0", entry.LatestTag)
	}
	if entry.UpdateAvailable == nil || !*entry.UpdateAvailable {
		t.Errorf("update_available = %v, want true (configured 1.0 < latest 2.1.0)", entry.UpdateAvailable)
	}
}

func TestStatusAPIRelWatchUpToDateIsRealFalse(t *testing.T) {
	// Running exactly the latest: update_available must be present as a
	// real false — a positive "no update" claim, distinct from absent.
	rw := newRelwatchFake(t, http.StatusOK, webImageList, "")
	ts := withRelwatch(t, relStackFixture("IMG_TAG=2.1.0\n", `[{"Service":"app","Image":"web:2.1.0","State":"running"}]`), rw, "")
	_, token, _ := ts.login(t, "admin", "password123")

	w := ts.do(t, http.MethodGet, "/api/v1/hosts/default/stacks/web/status", bearerHeader(token), "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	var resp stackStatusJSON
	decodeInto(t, w, &resp)
	entry, ok := resp.RelWatch["web"]
	if !ok {
		t.Fatalf("no relwatch entry for repo web: %+v", resp.RelWatch)
	}
	if entry.UpdateAvailable == nil || *entry.UpdateAvailable {
		t.Errorf("update_available = %v, want pointer(false) (configured == latest)", entry.UpdateAvailable)
	}
}

func TestStatusAPIRelWatchUnmatchedRepoAbsent(t *testing.T) {
	// RelWatch configured but it tracks no matching repo: the relwatch key
	// is absent entirely (not an empty map, not an error).
	rw := newRelwatchFake(t, http.StatusOK, `[{"id":"1","registry":"docker.io","repo":"somethingelse","latest_tag":"9.9.9"}]`, "")
	ts := withRelwatch(t, relStackFixture("IMG_TAG=1.0\n", `[{"Service":"app","Image":"web:1.0","State":"running"}]`), rw, "")
	_, token, _ := ts.login(t, "admin", "password123")

	w := ts.do(t, http.MethodGet, "/api/v1/hosts/default/stacks/web/status", bearerHeader(token), "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	var resp stackStatusJSON
	decodeInto(t, w, &resp)
	if len(resp.RelWatch) != 0 {
		t.Errorf("relwatch = %+v, want absent (unmatched repo)", resp.RelWatch)
	}
}

func TestStatusAPIRelWatchDownDegradesToAbsent(t *testing.T) {
	// RelWatch answers 500: the status itself must still be 200 with the
	// full shape, the relwatch key absent, and the reason on the daemon
	// log (ADR-0013: never an error response, never silent in the logs).
	rw := newRelwatchFake(t, http.StatusInternalServerError, "relwatch exploded", "")
	ts := withRelwatch(t, relStackFixture("IMG_TAG=1.0\n", `[{"Service":"app","Image":"web:1.0","State":"running"}]`), rw, "")
	_, token, _ := ts.login(t, "admin", "password123")

	var logged strings.Builder
	ts.sv.SetLogf(func(format string, args ...any) { fmt.Fprintf(&logged, format, args...) })

	w := ts.do(t, http.MethodGet, "/api/v1/hosts/default/stacks/web/status", bearerHeader(token), "")
	if w.Code != http.StatusOK {
		t.Fatalf("status with RelWatch down = %d, want 200", w.Code)
	}
	var resp stackStatusJSON
	decodeInto(t, w, &resp)
	if len(resp.RelWatch) != 0 {
		t.Errorf("relwatch = %+v, want absent when RelWatch fails", resp.RelWatch)
	}
	if !strings.Contains(logged.String(), "degraded to absent") {
		t.Errorf("daemon log %q does not carry the degrade line", logged.String())
	}
}

func TestStatusAPIRelWatchDriftCarriesNoUpdateClaim(t *testing.T) {
	// Drifted stack (running 1.9, configured 2.0): the informational
	// latest_tag is still surfaced, but update_available must be ABSENT —
	// the running tag is not the configured one, so the entry's comparison
	// is not configured-vs-latest and no update claim is made.
	rw := newRelwatchFake(t, http.StatusOK, webImageList, "")
	ts := withRelwatch(t, relStackFixture("IMG_TAG=2.0\n", `[{"Service":"app","Image":"web:1.9","State":"running"}]`), rw, "")
	_, token, _ := ts.login(t, "admin", "password123")

	w := ts.do(t, http.MethodGet, "/api/v1/hosts/default/stacks/web/status", bearerHeader(token), "")
	var resp stackStatusJSON
	decodeInto(t, w, &resp)
	if resp.State != "DRIFT" {
		t.Fatalf("state = %q, want DRIFT (fixture precondition)", resp.State)
	}
	entry, ok := resp.RelWatch["web"]
	if !ok || entry.LatestTag != "2.1.0" {
		t.Fatalf("informational latest_tag missing: %+v", resp.RelWatch)
	}
	if entry.UpdateAvailable != nil {
		t.Errorf("update_available = %v, want absent on a drifted stack", entry.UpdateAvailable)
	}
}

func TestStatusAPIMultiVarRelWatchPrimaryOnlyUpdateClaim(t *testing.T) {
	// Multi-var stack: IMG_TAG=3.0 (running app:3.0) and IMG_TAG_DB=16.4
	// (running postgres:15.2). The primary IMG_TAG repo gets
	// update_available; the db repo gets latest_tag informationally only —
	// matching a suffix var to its image is heuristic, and a wrong update
	// claim there would be worse than no claim.
	list := `[
      {"id":"1","registry":"docker.io","repo":"app","latest_tag":"3.1.0"},
      {"id":"2","registry":"docker.io","repo":"postgres","latest_tag":"16.5.0"}
    ]`
	rw := newRelwatchFake(t, http.StatusOK, list, "")
	cr := newCannedRunner().add("app", stackFixture{
		env:      "IMG_TAG=3.0\nIMG_TAG_DB=16.4\n",
		usedVars: "${IMG_TAG}\n${IMG_TAG_DB}\n",
		ps:       `[{"Service":"app","Image":"app:3.0","State":"running"},{"Service":"db","Image":"postgres:15.2","State":"running"}]`,
	})
	ts := withRelwatch(t, cr, rw, "")
	_, token, _ := ts.login(t, "admin", "password123")

	w := ts.do(t, http.MethodGet, "/api/v1/hosts/default/stacks/app/status", bearerHeader(token), "")
	var resp stackStatusJSON
	decodeInto(t, w, &resp)
	app, ok := resp.RelWatch["app"]
	if !ok || app.LatestTag != "3.1.0" {
		t.Fatalf("relwatch app entry wrong: %+v", resp.RelWatch)
	}
	if app.UpdateAvailable == nil || !*app.UpdateAvailable {
		t.Errorf("IMG_TAG repo update_available = %v, want true", app.UpdateAvailable)
	}
	db, ok := resp.RelWatch["postgres"]
	if !ok || db.LatestTag != "16.5.0" {
		t.Fatalf("relwatch postgres entry wrong: %+v", resp.RelWatch)
	}
	if db.UpdateAvailable != nil {
		t.Errorf("non-primary repo update_available = %v, want absent", db.UpdateAvailable)
	}
}

func TestStatusAPINonSemverTagOmitsUpdateAvailable(t *testing.T) {
	// A configured tag of "latest" (running web:latest): no update claim,
	// informational latest only.
	rw := newRelwatchFake(t, http.StatusOK, webImageList, "")
	ts := withRelwatch(t, relStackFixture("IMG_TAG=latest\n", `[{"Service":"app","Image":"web:latest","State":"running"}]`), rw, "")
	_, token, _ := ts.login(t, "admin", "password123")

	w := ts.do(t, http.MethodGet, "/api/v1/hosts/default/stacks/web/status", bearerHeader(token), "")
	var resp stackStatusJSON
	decodeInto(t, w, &resp)
	entry, ok := resp.RelWatch["web"]
	if !ok || entry.LatestTag != "2.1.0" {
		t.Fatalf("relwatch entry wrong: %+v", resp.RelWatch)
	}
	if entry.UpdateAvailable != nil {
		t.Errorf("update_available = %v, want absent (non-semver configured tag)", entry.UpdateAvailable)
	}
}

// --- the dashboard host page: the updates line ---------------------------

func TestHostPageRelWatchUpdatesLine(t *testing.T) {
	rw := newRelwatchFake(t, http.StatusOK, webImageList, "Bearer rw-secret")
	ts := withRelwatch(t, relStackFixture("IMG_TAG=1.0\n", `[{"Service":"app","Image":"web:1.0","State":"running"}]`), rw, "rw-secret")
	cookie := loginCookie(t, ts)

	w := ts.do(t, http.MethodGet, "/dashboard/hosts/default", cookieHeader(cookie), "")
	assertHTML(t, w)
	body := w.Body.String()
	if !strings.Contains(body, "available: 2.1.0") {
		t.Errorf("host page has no updates line for the matched repo: %s", body)
	}
	if !strings.Contains(body, `class="detail relwatch"`) {
		t.Error("the updates line is not styled as a relwatch detail (subtle line, ADR-0013)")
	}
}

func TestHostPageRelWatchUpToDateHasNoLine(t *testing.T) {
	// Up-to-date is the good state: no updates line (silence), even though
	// the repo matched.
	rw := newRelwatchFake(t, http.StatusOK, webImageList, "")
	ts := withRelwatch(t, relStackFixture("IMG_TAG=2.1.0\n", `[{"Service":"app","Image":"web:2.1.0","State":"running"}]`), rw, "")
	cookie := loginCookie(t, ts)

	w := ts.do(t, http.MethodGet, "/dashboard/hosts/default", cookieHeader(cookie), "")
	assertHTML(t, w)
	if strings.Contains(w.Body.String(), "available:") {
		t.Errorf("up-to-date stack rendered an updates line: %s", w.Body.String())
	}
}

func TestHostPageRelWatchNonSemverNotedLine(t *testing.T) {
	rw := newRelwatchFake(t, http.StatusOK, webImageList, "")
	ts := withRelwatch(t, relStackFixture("IMG_TAG=latest\n", `[{"Service":"app","Image":"web:latest","State":"running"}]`), rw, "")
	cookie := loginCookie(t, ts)

	w := ts.do(t, http.MethodGet, "/dashboard/hosts/default", cookieHeader(cookie), "")
	assertHTML(t, w)
	if !strings.Contains(w.Body.String(), "available: 2.1.0 (not semver-comparable)") {
		t.Errorf("non-semver case has no informational line: %s", w.Body.String())
	}
}

func TestHostPageRelWatchDownRendersNormally(t *testing.T) {
	// RelWatch down: the page renders exactly as without RelWatch — the
	// status table, no updates lines, no error panel, no 500.
	rw := newRelwatchFake(t, http.StatusInternalServerError, "down", "")
	ts := withRelwatch(t, relStackFixture("IMG_TAG=1.0\n", `[{"Service":"app","Image":"web:1.0","State":"running"}]`), rw, "")
	cookie := loginCookie(t, ts)

	w := ts.do(t, http.MethodGet, "/dashboard/hosts/default", cookieHeader(cookie), "")
	assertHTML(t, w)
	body := w.Body.String()
	if strings.Contains(body, "available:") {
		t.Errorf("RelWatch-down page still renders updates lines: %s", body)
	}
	if strings.Contains(body, "panel error") {
		t.Errorf("RelWatch down rendered an error panel (must degrade to absent): %s", body)
	}
	if !strings.Contains(body, "<td>1.0</td>") {
		t.Errorf("RelWatch down broke the status table: %s", body)
	}
}

func TestHostPageRelWatchUnmatchedRepoNoLine(t *testing.T) {
	rw := newRelwatchFake(t, http.StatusOK, `[{"id":"1","registry":"docker.io","repo":"other","latest_tag":"9.9.9"}]`, "")
	ts := withRelwatch(t, relStackFixture("IMG_TAG=1.0\n", `[{"Service":"app","Image":"web:1.0","State":"running"}]`), rw, "")
	cookie := loginCookie(t, ts)

	w := ts.do(t, http.MethodGet, "/dashboard/hosts/default", cookieHeader(cookie), "")
	assertHTML(t, w)
	if strings.Contains(w.Body.String(), "available:") {
		t.Errorf("unmatched repo rendered an updates line: %s", w.Body.String())
	}
}

func TestHostPageRelWatchStoppedStackInformationalLine(t *testing.T) {
	// A stopped stack shows its LAST-RUN image; its repo still matches and
	// the update is computed against what ran last (informational, and the
	// line names the repo since it is not the primary-var image).
	list := `[{"id":"1","registry":"docker.io","repo":"redis","latest_tag":"1.5.0"}]`
	rw := newRelwatchFake(t, http.StatusOK, list, "")
	cr := newCannedRunner().add("cache", stackFixture{
		env:      "IMG_TAG=1.2\n",
		usedVars: "${IMG_TAG}\n",
		ps:       `[{"Service":"cache","Image":"redis:1.1","State":"exited"}]`,
	})
	ts := withRelwatch(t, cr, rw, "")
	cookie := loginCookie(t, ts)

	w := ts.do(t, http.MethodGet, "/dashboard/hosts/default", cookieHeader(cookie), "")
	assertHTML(t, w)
	if !strings.Contains(w.Body.String(), "available: 1.5.0 (redis)") {
		t.Errorf("stopped stack's matched repo has no informational line: %s", w.Body.String())
	}
}

// --- the cost contract: ONE fetch per request -----------------------------

func TestRelWatchOneFetchPerHostPage(t *testing.T) {
	// The four-stack fixture (web, api, app with two images, cache) is
	// resolved with exactly ONE Images call — per-stack fetching would
	// multiply the RelWatch load and the latency.
	rw := newRelwatchFake(t, http.StatusOK, `[{"id":"1","registry":"docker.io","repo":"web","latest_tag":"2.1.0"}]`, "")
	ts := withRelwatch(t, statusFixture(), rw, "")
	cookie := loginCookie(t, ts)

	w := ts.do(t, http.MethodGet, "/dashboard/hosts/default", cookieHeader(cookie), "")
	assertHTML(t, w)
	if n := rw.Fetches.Load(); n != 1 {
		t.Errorf("RelWatch fetches for one host page = %d, want 1", n)
	}
}

// --- unconfigured RelWatch: status views unchanged ------------------------

func TestStatusViewsUnchangedWithoutRelWatch(t *testing.T) {
	// No serve.relwatch in the config: the status API has no relwatch key
	// and the host page renders identically (the existing pass-3 tests pin
	// the rest of the page; here we pin the absence of the new key).
	ts := withCannedRunner(t, relStackFixture("IMG_TAG=1.0\n", `[{"Service":"app","Image":"web:1.0","State":"running"}]`))
	_, token, _ := ts.login(t, "admin", "password123")

	w := ts.do(t, http.MethodGet, "/api/v1/hosts/default/stacks/web/status", bearerHeader(token), "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	var resp stackStatusJSON
	decodeInto(t, w, &resp)
	if len(resp.RelWatch) != 0 {
		t.Errorf("relwatch = %+v, want absent when unconfigured", resp.RelWatch)
	}
}
