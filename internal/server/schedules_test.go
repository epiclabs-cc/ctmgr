package server

import (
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
