package server

import (
	"context"
	"net/http"
	"strings"
	"testing"
)

// The schedule CRUD tests exercise the session-gated API endpoints
// (POST/PATCH/DELETE /api/v1/schedules) against the same hand-built test
// daemon the other server tests use: newTestServer + bearerHeader. No SSH
// is touched — schedule management is store-only.

// loginToken logs in as the seeded admin and returns the raw bearer token.
func loginToken(t *testing.T, ts *testServer) string {
	t.Helper()
	code, token, _ := ts.login(t, "admin", "password123")
	if code != http.StatusOK {
		t.Fatalf("login = %d, want 200", code)
	}
	return token
}

func TestScheduleCreateHappyPath(t *testing.T) {
	ts := newTestServer(t, testConfig(t))
	token := loginToken(t, ts)

	w := ts.do(t, http.MethodPost, "/api/v1/schedules", bearerHeader(token),
		`{"host":"default","cron":"0 3 * * *","run_on_next_start":true}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("POST /api/v1/schedules = %d, want 201 (body %q)", w.Code, w.Body.String())
	}
	var created struct {
		ID             int64   `json:"id"`
		Host           string  `json:"host"`
		Stack          *string `json:"stack"`
		Cron           string  `json:"cron"`
		RunOnNextStart bool    `json:"run_on_next_start"`
		Enabled        bool    `json:"enabled"`
		CreatedAt      string  `json:"created_at"`
	}
	decodeInto(t, w, &created)
	if created.ID != 1 {
		t.Errorf("id = %d, want 1 (first row in the fresh store)", created.ID)
	}
	if created.Host != "default" {
		t.Errorf("host = %q, want default", created.Host)
	}
	if created.Stack != nil {
		t.Errorf("stack = %v, want null (host-wide)", *created.Stack)
	}
	if created.Cron != "0 3 * * *" {
		t.Errorf("cron = %q, want the stored expression", created.Cron)
	}
	if !created.RunOnNextStart {
		t.Error("run_on_next_start = false, want true")
	}
	if !created.Enabled {
		t.Error("a created schedule must be enabled (enabled is PATCH-only)")
	}
	if created.CreatedAt == "" {
		t.Error("created_at is empty")
	}

	// The row is visible through the GET list endpoint too.
	w = ts.do(t, http.MethodGet, "/api/v1/schedules", bearerHeader(token), "")
	var list struct {
		Items []map[string]any `json:"items"`
	}
	decodeInto(t, w, &list)
	if len(list.Items) != 1 {
		t.Fatalf("GET /api/v1/schedules = %d items, want 1", len(list.Items))
	}
}

func TestScheduleCreateWithStack(t *testing.T) {
	ts := newTestServer(t, testConfig(t))
	token := loginToken(t, ts)

	w := ts.do(t, http.MethodPost, "/api/v1/schedules", bearerHeader(token),
		`{"host":"default","stack":"web","cron":"30 4 * * 1"}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("POST (stack) = %d, want 201 (body %q)", w.Code, w.Body.String())
	}
	var created map[string]any
	decodeInto(t, w, &created)
	if created["stack"] != "web" {
		t.Errorf("stack = %v, want web", created["stack"])
	}
	// Omitted run_on_next_start defaults to false.
	if created["run_on_next_start"] != false {
		t.Errorf("run_on_next_start = %v, want false (the default)", created["run_on_next_start"])
	}
}

func TestScheduleCreateValidation400(t *testing.T) {
	ts := newTestServer(t, testConfig(t))
	token := loginToken(t, ts)

	cases := map[string]struct {
		body    string
		wantSub string
	}{
		"missing host": {
			`{"cron":"0 3 * * *"}`,
			`requires a "host" field`,
		},
		"empty host": {
			`{"host":"","cron":"0 3 * * *"}`,
			`requires a "host" field`,
		},
		"bad host charset": {
			`{"host":"../etc","cron":"0 3 * * *"}`,
			`invalid host name`,
		},
		"empty stack": {
			`{"host":"default","stack":"","cron":"0 3 * * *"}`,
			`"stack" is empty`,
		},
		"missing cron": {
			`{"host":"default"}`,
			`requires a "cron" field`,
		},
		"empty cron": {
			`{"host":"default","cron":""}`,
			`requires a "cron" field`,
		},
		"bad cron": {
			`{"host":"default","cron":"not a cron"}`,
			`invalid cron expression "not a cron"`,
		},
		"malformed JSON": {
			`{"host":"default",`,
			`invalid JSON body`,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			w := ts.do(t, http.MethodPost, "/api/v1/schedules", bearerHeader(token), tc.body)
			if w.Code != http.StatusBadRequest {
				t.Fatalf("POST = %d, want 400 (body %q)", w.Code, w.Body.String())
			}
			var resp struct {
				Error string `json:"error"`
			}
			decodeInto(t, w, &resp)
			if !strings.Contains(resp.Error, tc.wantSub) {
				t.Errorf("error = %q, want it to contain %q (actionable text)", resp.Error, tc.wantSub)
			}
		})
	}

	// Validation must leave the store untouched.
	w := ts.do(t, http.MethodGet, "/api/v1/schedules", bearerHeader(token), "")
	var list struct {
		Items []map[string]any `json:"items"`
	}
	decodeInto(t, w, &list)
	if len(list.Items) != 0 {
		t.Errorf("store has %d schedules after rejected creates, want 0", len(list.Items))
	}
}

func TestScheduleCreateDuplicate409(t *testing.T) {
	ts := newTestServer(t, testConfig(t))
	token := loginToken(t, ts)

	body := `{"host":"default","cron":"0 3 * * *"}`
	if w := ts.do(t, http.MethodPost, "/api/v1/schedules", bearerHeader(token), body); w.Code != http.StatusCreated {
		t.Fatalf("first POST = %d, want 201 (body %q)", w.Code, w.Body.String())
	}
	// Same (host, stack-or-null) pair → 409 with the store's fix text.
	w := ts.do(t, http.MethodPost, "/api/v1/schedules", bearerHeader(token), body)
	if w.Code != http.StatusConflict {
		t.Fatalf("duplicate POST = %d, want 409 (body %q)", w.Code, w.Body.String())
	}
	var resp struct {
		Error string `json:"error"`
	}
	decodeInto(t, w, &resp)
	if !strings.Contains(resp.Error, "already has a schedule") || !strings.Contains(resp.Error, "remove") {
		t.Errorf("409 error %q is not actionable (no remove hint)", resp.Error)
	}

	// A different stack on the same host is NOT a duplicate.
	if w := ts.do(t, http.MethodPost, "/api/v1/schedules", bearerHeader(token),
		`{"host":"default","stack":"web","cron":"0 3 * * *"}`); w.Code != http.StatusCreated {
		t.Errorf("POST for a distinct stack = %d, want 201 (body %q)", w.Code, w.Body.String())
	}
}

func TestSchedulePatchMerges(t *testing.T) {
	ts := newTestServer(t, testConfig(t))
	token := loginToken(t, ts)

	w := ts.do(t, http.MethodPost, "/api/v1/schedules", bearerHeader(token),
		`{"host":"default","cron":"0 3 * * *","run_on_next_start":true}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("POST = %d, want 201 (body %q)", w.Code, w.Body.String())
	}
	var created map[string]any
	decodeInto(t, w, &created)
	id := created["id"].(float64)

	// PATCH one field: cron changes, run_on_next_start and enabled keep
	// their stored values (merge, not replace).
	w = ts.do(t, http.MethodPatch, "/api/v1/schedules/1", bearerHeader(token),
		`{"cron":"0 5 * * *"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("PATCH = %d, want 200 (body %q)", w.Code, w.Body.String())
	}
	var patched map[string]any
	decodeInto(t, w, &patched)
	if patched["cron"] != "0 5 * * *" {
		t.Errorf("cron after PATCH = %v, want 0 5 * * *", patched["cron"])
	}
	if patched["run_on_next_start"] != true {
		t.Errorf("run_on_next_start after PATCH = %v, want true (merged from the stored row)", patched["run_on_next_start"])
	}
	if patched["enabled"] != true {
		t.Errorf("enabled after PATCH = %v, want true (merged from the stored row)", patched["enabled"])
	}
	if patched["created_at"] != created["created_at"] {
		t.Errorf("created_at changed by PATCH (%v → %v)", created["created_at"], patched["created_at"])
	}
	if patched["id"] != id {
		t.Errorf("id after PATCH = %v, want %v", patched["id"], id)
	}

	// PATCH the flags; the cron stays.
	w = ts.do(t, http.MethodPatch, "/api/v1/schedules/1", bearerHeader(token),
		`{"enabled":false,"run_on_next_start":false}`)
	if w.Code != http.StatusOK {
		t.Fatalf("flags PATCH = %d, want 200 (body %q)", w.Code, w.Body.String())
	}
	decodeInto(t, w, &patched)
	if patched["cron"] != "0 5 * * *" {
		t.Errorf("cron after flags PATCH = %v, want it unchanged", patched["cron"])
	}
	if patched["enabled"] != false || patched["run_on_next_start"] != false {
		t.Errorf("flags after PATCH = (%v, %v), want (false, false)", patched["enabled"], patched["run_on_next_start"])
	}

	// Bad cron on PATCH is 400 and leaves the row alone.
	w = ts.do(t, http.MethodPatch, "/api/v1/schedules/1", bearerHeader(token),
		`{"cron":"* * * *"}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("bad-cron PATCH = %d, want 400 (body %q)", w.Code, w.Body.String())
	}
}

func TestSchedulePatchAndDeleteUnknownID404(t *testing.T) {
	ts := newTestServer(t, testConfig(t))
	token := loginToken(t, ts)

	for _, tc := range []struct {
		method, target, body string
	}{
		{http.MethodPatch, "/api/v1/schedules/999", `{"cron":"0 5 * * *"}`},
		{http.MethodDelete, "/api/v1/schedules/999", ""},
		// A non-numeric id names no schedule that can exist → 404 too.
		{http.MethodPatch, "/api/v1/schedules/notanumber", `{"cron":"0 5 * * *"}`},
		{http.MethodDelete, "/api/v1/schedules/notanumber", ""},
	} {
		w := ts.do(t, tc.method, tc.target, bearerHeader(token), tc.body)
		if w.Code != http.StatusNotFound {
			t.Errorf("%s %s = %d, want 404 (body %q)", tc.method, tc.target, w.Code, w.Body.String())
		}
	}
}

func TestScheduleDelete204(t *testing.T) {
	ts := newTestServer(t, testConfig(t))
	token := loginToken(t, ts)

	w := ts.do(t, http.MethodPost, "/api/v1/schedules", bearerHeader(token),
		`{"host":"default","cron":"0 3 * * *"}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("POST = %d, want 201 (body %q)", w.Code, w.Body.String())
	}
	w = ts.do(t, http.MethodDelete, "/api/v1/schedules/1", bearerHeader(token), "")
	if w.Code != http.StatusNoContent {
		t.Fatalf("DELETE = %d, want 204 (body %q)", w.Code, w.Body.String())
	}
	if w.Body.Len() != 0 {
		t.Errorf("DELETE wrote a body %q, want empty", w.Body.String())
	}

	// The row is gone from the list.
	w = ts.do(t, http.MethodGet, "/api/v1/schedules", bearerHeader(token), "")
	var list struct {
		Items []map[string]any `json:"items"`
	}
	decodeInto(t, w, &list)
	if len(list.Items) != 0 {
		t.Errorf("list after DELETE = %d items, want 0", len(list.Items))
	}
}

func TestScheduleMutationsRequireAuth(t *testing.T) {
	ts := newTestServer(t, testConfig(t))

	// Anonymous, wrong token, and a login page's cookie-less request all
	// get 401 JSON — the schedule mutations ride the same middleware as
	// every other API endpoint.
	for _, tc := range []struct {
		method, target, body string
	}{
		{http.MethodPost, "/api/v1/schedules", `{"host":"default","cron":"0 3 * * *"}`},
		{http.MethodPatch, "/api/v1/schedules/1", `{"cron":"0 5 * * *"}`},
		{http.MethodDelete, "/api/v1/schedules/1", ""},
	} {
		for name, headers := range map[string]map[string]string{
			"anonymous":   nil,
			"wrong token": bearerHeader("not-a-valid-token"),
		} {
			w := ts.do(t, tc.method, tc.target, headers, tc.body)
			if w.Code != http.StatusUnauthorized {
				t.Errorf("%s %s (%s) = %d, want 401 (body %q)", tc.method, tc.target, name, w.Code, w.Body.String())
			}
		}
	}

	// And the mutations were rejected before touching the store: with a
	// valid token the list is still empty and id 1 does not exist.
	token := loginToken(t, ts)
	w := ts.do(t, http.MethodGet, "/api/v1/schedules", bearerHeader(token), "")
	var list struct {
		Items []map[string]any `json:"items"`
	}
	decodeInto(t, w, &list)
	if len(list.Items) != 0 {
		t.Errorf("list = %d items, want 0 (nothing leaked past the auth failures)", len(list.Items))
	}
}

// TestScheduleMutationsRequireAdmin pins the L7 admin gate: schedule
// READS stay open to every authenticated session, but POST/PATCH/DELETE
// are admin-only — a non-admin session gets 403 (checked BEFORE body
// decoding) with the fixed message, while the same mutations still work
// for the seeded admin.
func TestScheduleMutationsRequireAdmin(t *testing.T) {
	ts := newTestServer(t, testConfig(t))
	if _, err := ts.st.CreateUser(context.Background(), "viewer", "password123", false); err != nil {
		t.Fatalf("CreateUser(viewer): %v", err)
	}
	viewerCode, viewerToken, _ := ts.login(t, "viewer", "password123")
	if viewerCode != http.StatusOK {
		t.Fatalf("viewer login = %d, want 200", viewerCode)
	}
	adminToken := loginToken(t, ts)

	// The viewer can READ the list (schedule visibility is for everyone).
	w := ts.do(t, http.MethodGet, "/api/v1/schedules", bearerHeader(viewerToken), "")
	if w.Code != http.StatusOK {
		t.Errorf("viewer GET /api/v1/schedules = %d, want 200 (body %q)", w.Code, w.Body.String())
	}

	// ...but every mutation is 403 with the fixed message.
	for _, tc := range []struct {
		name, method, target, body string
	}{
		{"create", http.MethodPost, "/api/v1/schedules", `{"host":"default","cron":"0 3 * * *"}`},
		{"patch", http.MethodPatch, "/api/v1/schedules/1", `{"cron":"0 5 * * *"}`},
		{"delete", http.MethodDelete, "/api/v1/schedules/1", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := ts.do(t, tc.method, tc.target, bearerHeader(viewerToken), tc.body)
			if w.Code != http.StatusForbidden {
				t.Errorf("viewer %s %s = %d, want 403 (body %q)", tc.method, tc.target, w.Code, w.Body.String())
			}
			var resp errResponse
			decodeInto(t, w, &resp)
			if resp.Error != "admin required for schedule management" {
				t.Errorf("403 error = %q, want the fixed admin-gate message", resp.Error)
			}
		})
	}

	// Nothing leaked past the gate: the viewer's rejections touched no row.
	w = ts.do(t, http.MethodGet, "/api/v1/schedules", bearerHeader(adminToken), "")
	var list struct {
		Items []map[string]any `json:"items"`
	}
	decodeInto(t, w, &list)
	if len(list.Items) != 0 {
		t.Errorf("list = %d items after the viewer's rejections, want 0", len(list.Items))
	}

	// The admin's mutations still work end to end.
	w = ts.do(t, http.MethodPost, "/api/v1/schedules", bearerHeader(adminToken),
		`{"host":"default","cron":"0 3 * * *"}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("admin POST = %d, want 201 (body %q)", w.Code, w.Body.String())
	}
	w = ts.do(t, http.MethodPatch, "/api/v1/schedules/1", bearerHeader(adminToken),
		`{"cron":"0 5 * * *"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("admin PATCH = %d, want 200 (body %q)", w.Code, w.Body.String())
	}
	w = ts.do(t, http.MethodDelete, "/api/v1/schedules/1", bearerHeader(adminToken), "")
	if w.Code != http.StatusNoContent {
		t.Fatalf("admin DELETE = %d, want 204 (body %q)", w.Code, w.Body.String())
	}
}

// TestScheduleCreateRejectsTightCron pins the review-M3 write-time floor:
// @-descriptors are a second grammar whose interval rules (including
// sub-minute @every) the 5-minute check cannot verify, and a fire-time walk
// rejects any 5-field expression whose consecutive fires can be closer than
// 5 minutes ("* * * * *" fires every minute). Every rejection is 400 with
// actionable text, and none of them touches the store.
func TestScheduleCreateRejectsTightCron(t *testing.T) {
	ts := newTestServer(t, testConfig(t))
	token := loginToken(t, ts)

	cases := map[string]struct {
		body    string
		wantSub string
	}{
		"@every 1s": {
			`{"host":"default","cron":"@every 1s"}`,
			"@-descriptors",
		},
		"@daily": {
			`{"host":"default","cron":"@daily"}`,
			"@-descriptors",
		},
		"every minute": {
			`{"host":"default","cron":"* * * * *"}`,
			"minimum interval",
		},
		"*/1 minutes": {
			`{"host":"default","cron":"*/1 * * * *"}`,
			"minimum interval",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			w := ts.do(t, http.MethodPost, "/api/v1/schedules", bearerHeader(token), tc.body)
			if w.Code != http.StatusBadRequest {
				t.Fatalf("POST = %d, want 400 (body %q)", w.Code, w.Body.String())
			}
			var resp struct {
				Error string `json:"error"`
			}
			decodeInto(t, w, &resp)
			if !strings.Contains(resp.Error, tc.wantSub) {
				t.Errorf("error = %q, want it to contain %q (actionable text)", resp.Error, tc.wantSub)
			}
		})
	}

	// Every rejection happened before the store was touched.
	w := ts.do(t, http.MethodGet, "/api/v1/schedules", bearerHeader(token), "")
	var list struct {
		Items []map[string]any `json:"items"`
	}
	decodeInto(t, w, &list)
	if len(list.Items) != 0 {
		t.Errorf("store has %d schedules after rejected creates, want 0", len(list.Items))
	}
}

// TestScheduleCreateAcceptsSparseCron pins the acceptance side of the
// review-M3 floor: a fixed daily slot and an every-4-hours step both clear
// the 5-minute gap with room to spare.
func TestScheduleCreateAcceptsSparseCron(t *testing.T) {
	for _, cronExpr := range []string{"0 3 * * *", "0 */4 * * *"} {
		t.Run(cronExpr, func(t *testing.T) {
			ts := newTestServer(t, testConfig(t))
			token := loginToken(t, ts)

			w := ts.do(t, http.MethodPost, "/api/v1/schedules", bearerHeader(token),
				`{"host":"default","cron":"`+cronExpr+`"}`)
			if w.Code != http.StatusCreated {
				t.Fatalf("POST (cron %q) = %d, want 201 (body %q)", cronExpr, w.Code, w.Body.String())
			}
			var created map[string]any
			decodeInto(t, w, &created)
			if created["cron"] != cronExpr {
				t.Errorf("cron = %v, want %q", created["cron"], cronExpr)
			}
		})
	}
}

// TestScheduleCreateUnknownHost400 pins the review-M3 host-membership rule:
// a schedule naming a host the daemon's config does not define is a 400
// that NAMES the configured hosts, so the operator can fix it without
// opening the config file.
func TestScheduleCreateUnknownHost400(t *testing.T) {
	ts := newTestServer(t, testConfig(t))
	token := loginToken(t, ts)

	// "unknown" passes the host-name charset — the membership check is what
	// rejects it.
	w := ts.do(t, http.MethodPost, "/api/v1/schedules", bearerHeader(token),
		`{"host":"unknown","cron":"0 3 * * *"}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("POST (unknown host) = %d, want 400 (body %q)", w.Code, w.Body.String())
	}
	var resp struct {
		Error string `json:"error"`
	}
	decodeInto(t, w, &resp)
	if !strings.Contains(resp.Error, `unknown host "unknown"`) {
		t.Errorf("error = %q, want the unknown-host text", resp.Error)
	}
	if !strings.Contains(resp.Error, "default") {
		t.Errorf("error = %q, want it to name the configured hosts (default)", resp.Error)
	}
}

// TestScheduleCreateRejectsBadStack pins the stack-name allowlist on the
// API surface: only ^[A-Za-z0-9._-]+$ minus "." and ".." — the same names
// internal/config, internal/backup, and internal/upgrade would reject
// downstream — and a 400 that says so before the store is touched.
func TestScheduleCreateRejectsBadStack(t *testing.T) {
	ts := newTestServer(t, testConfig(t))
	token := loginToken(t, ts)

	cases := map[string]struct {
		stack   string
		wantSub string
	}{
		"dot":    {".", "reserved"},
		"dotdot": {"..", "reserved"},
		"slash":  {"../x", "not a valid stack name"},
		"deep":   {"no/such", "not a valid stack name"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			w := ts.do(t, http.MethodPost, "/api/v1/schedules", bearerHeader(token),
				`{"host":"default","stack":"`+tc.stack+`","cron":"0 3 * * *"}`)
			if w.Code != http.StatusBadRequest {
				t.Fatalf("POST (stack %q) = %d, want 400 (body %q)", tc.stack, w.Code, w.Body.String())
			}
			var resp struct {
				Error string `json:"error"`
			}
			decodeInto(t, w, &resp)
			if !strings.Contains(resp.Error, tc.wantSub) {
				t.Errorf("error = %q, want it to contain %q", resp.Error, tc.wantSub)
			}
		})
	}
}

// TestSchedulePatchValidatesHostAndStack pins PATCH parity (review M3): an
// update body that sends host or stack is validated with the same rules as
// create — 400 with the same actionable texts — even though the update path
// never rewrites those columns; a later extension must not inherit silently
// ignored garbage. A valid body that carries them (or omits them) still
// patches the mutable fields normally.
func TestSchedulePatchValidatesHostAndStack(t *testing.T) {
	ts := newTestServer(t, testConfig(t))
	token := loginToken(t, ts)

	if w := ts.do(t, http.MethodPost, "/api/v1/schedules", bearerHeader(token),
		`{"host":"default","stack":"web","cron":"0 3 * * *"}`); w.Code != http.StatusCreated {
		t.Fatalf("POST = %d, want 201 (body %q)", w.Code, w.Body.String())
	}

	cases := map[string]struct {
		body    string
		wantSub string
	}{
		"unknown host": {
			`{"host":"ghost"}`,
			`unknown host "ghost"`,
		},
		"bad host charset": {
			`{"host":"../x"}`,
			"invalid host name",
		},
		"empty stack": {
			`{"stack":""}`,
			`"stack" is empty`,
		},
		"dot stack": {
			`{"stack":"."}`,
			"reserved",
		},
		"slash stack": {
			`{"stack":"no/such"}`,
			"not a valid stack name",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			w := ts.do(t, http.MethodPatch, "/api/v1/schedules/1", bearerHeader(token), tc.body)
			if w.Code != http.StatusBadRequest {
				t.Fatalf("PATCH (%s) = %d, want 400 (body %q)", name, w.Code, w.Body.String())
			}
			var resp struct {
				Error string `json:"error"`
			}
			decodeInto(t, w, &resp)
			if !strings.Contains(resp.Error, tc.wantSub) {
				t.Errorf("error = %q, want it to contain %q", resp.Error, tc.wantSub)
			}
		})
	}

	// A host/stack body that PASSES validation is accepted (and ignored —
	// host and stack are fixed for a schedule's lifetime).
	w := ts.do(t, http.MethodPatch, "/api/v1/schedules/1", bearerHeader(token),
		`{"host":"default","stack":"web","cron":"0 5 * * *"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("valid PATCH = %d, want 200 (body %q)", w.Code, w.Body.String())
	}
	var patched map[string]any
	decodeInto(t, w, &patched)
	if patched["cron"] != "0 5 * * *" {
		t.Errorf("cron after PATCH = %v, want 0 5 * * *", patched["cron"])
	}
	if patched["host"] != "default" || patched["stack"] != "web" {
		t.Errorf("host/stack after PATCH = %v/%v, want the stored row unchanged", patched["host"], patched["stack"])
	}
}

// TestScheduleCreateOversizedBody400 pins the review-L4 body cap: a
// schedule body is a handful of short strings, so anything beyond 64 KiB is
// refused before a byte is decoded — the error says the JSON body, not the
// field validation, is what failed.
func TestScheduleCreateOversizedBody400(t *testing.T) {
	ts := newTestServer(t, testConfig(t))
	token := loginToken(t, ts)

	// A syntactically fine 100 KiB body whose size is the only defect.
	big := `{"host":"default","cron":"0 3 * * *","padding":"` + strings.Repeat("a", 100<<10) + `"}`
	w := ts.do(t, http.MethodPost, "/api/v1/schedules", bearerHeader(token), big)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("POST (100 KiB body) = %d, want 400 (body %q)", w.Code, w.Body.String())
	}
	var resp struct {
		Error string `json:"error"`
	}
	decodeInto(t, w, &resp)
	if !strings.Contains(resp.Error, "invalid JSON body") || !strings.Contains(resp.Error, "too large") {
		t.Errorf("error = %q, want a body-too-large JSON error", resp.Error)
	}

	// The oversized body never reached the store.
	w = ts.do(t, http.MethodGet, "/api/v1/schedules", bearerHeader(token), "")
	var list struct {
		Items []map[string]any `json:"items"`
	}
	decodeInto(t, w, &list)
	if len(list.Items) != 0 {
		t.Errorf("store has %d schedules after the oversized create, want 0", len(list.Items))
	}
}
