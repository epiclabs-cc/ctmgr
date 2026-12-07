package cmd

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/epiclabs-cc/ctmgr/internal/selfupdate"
)

// selfupdateServer serves just the latest-release API endpoint; --check
// never downloads assets, and the up-to-date install path stops there too,
// so asset URLs in the JSON (empty here) are never fetched.
func selfupdateServer(t *testing.T, tag string) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/epiclabs-cc/ctmgr/releases/latest" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(map[string]any{
			"tag_name": tag,
			"html_url": "https://github.com/epiclabs-cc/ctmgr/releases/tag/" + tag,
			"assets":   []map[string]string{},
		}); err != nil {
			t.Errorf("encode release JSON: %v", err)
		}
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(selfupdate.SetBaseURLForTests(srv.URL + "/repos/epiclabs-cc/ctmgr"))
}

func TestSelfUpdateCheckCmdRendersAvailableLine(t *testing.T) {
	selfupdateServer(t, "v9.9.9")
	prevVersion := rootCmd.Version
	rootCmd.Version = "0.0.0-dev.test"
	t.Cleanup(func() { rootCmd.Version = prevVersion })

	var out strings.Builder
	rootCmd.SetOut(&out)
	t.Cleanup(func() { rootCmd.SetOut(nil) })
	rootCmd.SetArgs([]string{"self-update", "--check"})
	t.Cleanup(func() { selfupdateCheck = false })

	if err := rootCmd.Execute(); err != nil {
		t.Fatalf("self-update --check = %v, want nil", err)
	}
	got := out.String()
	for _, want := range []string{
		"note: running a development build (0.0.0-dev.test)",
		"ctmgr 0.0.0-dev.test → v9.9.9 available:",
		"https://github.com/epiclabs-cc/ctmgr/releases/tag/v9.9.9",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("output %q: missing %q", got, want)
		}
	}
	if strings.Contains(got, "installed") {
		t.Errorf("output %q: --check must not claim an install", got)
	}
}

func TestSelfUpdateCmdWithoutFlagRunsInstallMode(t *testing.T) {
	// Install mode with an equal version reports up-to-date and does
	// nothing — the cheap way to prove the flag passes through (no --check
	// means install mode runs, which for an equal version ends at the API
	// call).
	selfupdateServer(t, "v9.9.9")
	prevVersion := rootCmd.Version
	rootCmd.Version = "9.9.9"
	t.Cleanup(func() { rootCmd.Version = prevVersion })

	var out strings.Builder
	rootCmd.SetOut(&out)
	t.Cleanup(func() { rootCmd.SetOut(nil) })
	rootCmd.SetArgs([]string{"self-update"})

	if err := rootCmd.Execute(); err != nil {
		t.Fatalf("self-update = %v, want nil", err)
	}
	if got := out.String(); !strings.Contains(got, "ctmgr 9.9.9 is up to date (latest: v9.9.9)") {
		t.Errorf("output %q: missing the up-to-date line", got)
	}
}

func TestSelfUpdateCmdRejectsArgs(t *testing.T) {
	if err := selfupdateCmd.Args(selfupdateCmd, []string{"extra"}); err == nil {
		t.Error("self-update Args(extra) = nil, want an error")
	}
	if err := selfupdateCmd.Args(selfupdateCmd, nil); err != nil {
		t.Errorf("self-update Args() = %v, want nil", err)
	}
	if selfupdateCmd.Flags().Lookup("check") == nil {
		t.Error("self-update has no --check flag")
	}
}
