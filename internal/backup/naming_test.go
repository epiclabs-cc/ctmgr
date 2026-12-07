package backup

import (
	"strings"
	"testing"
	"time"
)

// fixedAt is the instant the pinned-clock tests use: 2026-12-07 09:05 UTC
// (a Monday morning, so every component of the name is non-trivial).
var fixedAt = time.Date(2026, 12, 7, 9, 5, 0, 0, time.UTC)

// pinNow pins the package clock (naming.go's `now`) to at for the test's
// duration; t.Cleanup restores the real clock so tests never leak state.
func pinNow(t *testing.T, at time.Time) {
	t.Helper()
	orig := now
	now = func() time.Time { return at }
	t.Cleanup(func() { now = orig })
}

func TestTarballNameUTC(t *testing.T) {
	// The name layout is <host>_<stack>_<YYYYMMDD-HHmm>.tar.gz (ADR-0004);
	// a UTC clock renders the instant as-is.
	got := TarballName("host1", "web", fixedAt.UTC())
	want := "host1_web_20261207-0905.tar.gz"
	if got != want {
		t.Errorf("TarballName = %q, want %q", got, want)
	}
}

func TestTarballNameHonorsEmbeddedLocation(t *testing.T) {
	// TarballName formats with t's embedded location: the same instant in a
	// fixed IANA zone produces a different name (Dec is CET = UTC+1). That is
	// by design — the name reflects the configured timezone (naming.go).
	berlin, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Skipf("Europe/Berlin zone data unavailable: %v", err)
	}
	got := TarballName("host1", "web", fixedAt.In(berlin))
	want := "host1_web_20261207-1005.tar.gz"
	if got != want {
		t.Errorf("TarballName = %q, want %q (UTC+1 shifts the stamp)", got, want)
	}
}

func TestTarballNameHostilePartsSurviveFormat(t *testing.T) {
	// TarballName itself does not sanitize (Run sanitizes the hostname and
	// the stack name is allowlisted upstream); this pins the pure format so
	// any future change to it is a deliberate contract change.
	got := TarballName("a.b-c", "d_e", time.Date(2026, 1, 2, 3, 4, 0, 0, time.UTC))
	want := "a.b-c_d_e_20260102-0304.tar.gz"
	if got != want {
		t.Errorf("TarballName = %q, want %q", got, want)
	}
}

func TestSanitizeHostname(t *testing.T) {
	tests := []struct {
		name string
		raw  string // remote-derived hostname output (untrusted)
		fb   string // configured host address (already sanitized upstream)
		want string
	}{
		{"clean hostname kept as-is", "host1", "host.example.com:2222", "host1"},
		{
			"hostile input stripped to [A-Za-z0-9.-]",
			"h o$(st`x\n;rm -rf /", "fallback",
			"hostxrm-rf",
		},
		{
			"empty raw falls back to the sanitized address (dots/colons → dashes)",
			"", "host.example.com:2222",
			"host-example-com-2222",
		},
		{
			"hostile fallback is sanitized too (dots→dashes first, then charset strip)",
			"", "h@st!.example.com",
			"hst-example-com",
		},
		{"both hostile → unknown-host", "   ", "!!!", "unknown-host"},
		{"both empty → unknown-host", "", "", "unknown-host"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := SanitizeHostname(tt.raw, tt.fb); got != tt.want {
				t.Errorf("SanitizeHostname(%q, %q) = %q, want %q", tt.raw, tt.fb, got, tt.want)
			}
		})
	}
}

func TestSanitizeHostnameNeverEmitsShellMetacharacters(t *testing.T) {
	// The sanitized name is re-interpolated into remote commands (retention
	// matching) and file names: no command substitution, whitespace, or
	// separator may survive, whatever the input.
	raw := "host`id`$(touch /tmp/pwned);x|y&z\n"
	got := SanitizeHostname(raw, "")
	for _, bad := range []string{"$", "`", ";", "|", "&", " ", "\n", "/"} {
		if strings.Contains(got, bad) {
			t.Errorf("SanitizeHostname output %q contains %q", got, bad)
		}
	}
	want := "hostidtouchtmppwnedxyz" // only [A-Za-z0-9.-] survives
	if got != want {
		t.Errorf("SanitizeHostname = %q, want %q", got, want)
	}
}

func TestResolveLocation(t *testing.T) {
	// resolveLocation is the package's one home for timezone resolution;
	// "local"/"UTC" are case-insensitive, IANA names load, junk errors.
	loc, err := resolveLocation("UTC")
	if err != nil || loc != time.UTC {
		t.Errorf("resolveLocation(\"UTC\") = %v, %v; want time.UTC, nil", loc, err)
	}
	loc, err = resolveLocation("LoCaL")
	if err != nil || loc != time.Local {
		t.Errorf("resolveLocation(\"LoCaL\") = %v, %v; want time.Local, nil", loc, err)
	}
	loc, err = resolveLocation("Europe/Berlin")
	if err != nil || loc == nil || loc.String() != "Europe/Berlin" {
		t.Errorf("resolveLocation(\"Europe/Berlin\") = %v, %v; want the zone, nil", loc, err)
	}
	_, err = resolveLocation("Not/AZone")
	if err == nil || !strings.Contains(err.Error(), "Not/AZone") {
		t.Errorf("resolveLocation(\"Not/AZone\") err = %v, want an error naming the value", err)
	}
}
