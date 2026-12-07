package backup

import (
	"path/filepath"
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

// berlinLoc loads Europe/Berlin, skipping the test if zone data is
// unavailable on the host.
func berlinLoc(t *testing.T) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Skipf("Europe/Berlin zone data unavailable: %v", err)
	}
	return loc
}

// plusOneLoc is a fixed +01:00 zone (no DST, no tzdata dependency): the
// offset-form suffix tests pin the clock here so "+0100" is deterministic
// everywhere.
var plusOneLoc = time.FixedZone("PlusOne", 3600)

func TestTarballNameUTC(t *testing.T) {
	// The name layout is <host>_<stack>_<YYYYMMDD-HHmm>_<TZ>.tar.gz
	// (ADR-0004); a configured "UTC" renders the instant as-is and the TZ
	// token as the literal "UTC".
	got := TarballName("host1", "web", fixedAt.UTC(), "UTC")
	want := "host1_web_20261207-0905_UTC.tar.gz"
	if got != want {
		t.Errorf("TarballName = %q, want %q", got, want)
	}
	// "utc" is case-insensitive, like config.ResolveTimezone.
	if got := TarballName("host1", "web", fixedAt.UTC(), "utc"); got != want {
		t.Errorf("TarballName(…, \"utc\") = %q, want %q (case-insensitive)", got, want)
	}
}

func TestTarballNameIANAZoneSuffix(t *testing.T) {
	// An IANA zone config: the stamp shifts with the zone (Dec = CET = +1)
	// and the TZ token is the name with "/" replaced by "-".
	got := TarballName("host1", "web", fixedAt.In(berlinLoc(t)), "Europe/Berlin")
	want := "host1_web_20261207-1005_Europe-Berlin.tar.gz"
	if got != want {
		t.Errorf("TarballName = %q, want %q", got, want)
	}
}

func TestTarballNameHonorsEmbeddedLocation(t *testing.T) {
	// TarballName formats with t's embedded location: the same instant in a
	// fixed IANA zone produces a different stamp (Dec is CET = UTC+1). That
	// is by design — the stamp reflects the timestamp's location. The TZ
	// token, by contrast, follows the RAW config value, not the stamp's
	// zone: this pair (Berlin stamp + "UTC" config) pins that the two are
	// independent inputs, so nobody "simplifies" the suffix into a
	// t.Format("MST")-style derivation later.
	got := TarballName("host1", "web", fixedAt.In(berlinLoc(t)), "UTC")
	want := "host1_web_20261207-1005_UTC.tar.gz"
	if got != want {
		t.Errorf("TarballName = %q, want %q (UTC+1 shifts the stamp)", got, want)
	}
}

func TestTarballNameHostilePartsSurviveFormat(t *testing.T) {
	// TarballName itself does not sanitize the hostname (Run sanitizes it)
	// or the stack name (allowlisted upstream); this pins the pure format so
	// any future change to it is a deliberate contract change.
	got := TarballName("a.b-c", "d_e", time.Date(2026, 1, 2, 3, 4, 0, 0, time.UTC), "UTC")
	want := "a.b-c_d_e_20260102-0304_UTC.tar.gz"
	if got != want {
		t.Errorf("TarballName = %q, want %q", got, want)
	}
}

func TestTarballNameTZSuffix(t *testing.T) {
	// The TZ token's three forms and the fallbacks (ADR-0004). The offset
	// cases use a fixed +01:00 clock so "+0100" is deterministic.
	plusOne := fixedAt.In(plusOneLoc)
	tests := []struct {
		name string
		tz   string // the RAW configured backup.timezone value
		t    time.Time
		want string
	}{
		{"lowercase utc → literal UTC", "utc", fixedAt.UTC(), "host1_web_20261207-0905_UTC.tar.gz"},
		{"local → the timestamp's offset (+01:00)", "local", plusOne, "host1_web_20261207-1005_+0100.tar.gz"},
		{"IANA name: / becomes -", "Europe/Berlin", plusOne, "host1_web_20261207-1005_Europe-Berlin.tar.gz"},
		{"IANA zone with '+' kept: Etc/GMT+5 → Etc-GMT+5", "Etc/GMT+5", fixedAt.UTC(), "host1_web_20261207-0905_Etc-GMT+5.tar.gz"},
		{"hostile label stripped to [A-Za-z0-9+-]", "h@ck//me!", plusOne, "host1_web_20261207-1005_hck--me.tar.gz"},
		{"label sanitizing to nothing → offset fallback", "!!!", plusOne, "host1_web_20261207-1005_+0100.tar.gz"},
		{"empty config → offset fallback", "", plusOne, "host1_web_20261207-1005_+0100.tar.gz"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := TarballName("host1", "web", tt.t, tt.tz); got != tt.want {
				t.Errorf("TarballName(…, %q) = %q, want %q", tt.tz, got, tt.want)
			}
		})
	}
}

func TestTarballNameTZTokenNeverCarriesMetacharacters(t *testing.T) {
	// Whatever the configured timezone value, the TZ token must stay within
	// [A-Za-z0-9+-]: it lands inside a file name that retention matches with
	// an anchored regex — no "/", "$", quotes, or whitespace may survive.
	hostile := []string{"Etc/GMT+5", "N$o/pe!!", "`id`", "a b/c d", "../../x", ";rm -rf /"}
	for _, tz := range hostile {
		got := TarballName("host1", "web", fixedAt.UTC(), tz)
		token := strings.TrimSuffix(strings.TrimPrefix(got, "host1_web_20261207-0905_"), ".tar.gz")
		for _, r := range token {
			legal := r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '+'
			if !legal {
				t.Errorf("TarballName(…, %q) = %q: TZ token carries illegal rune %q", tz, got, r)
			}
		}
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
		{
			"dot-only hostname falls back to the sanitized address (CWE-22 regression: a '..' path segment would escape the backup dir)",
			"..", "host:22",
			"host-22",
		},
		{
			"lone dot falls back too",
			".", "host:22",
			"host-22",
		},
		{
			"dots around a real name are kept (they stay under the backup dir)",
			".x.", "host:22",
			".x.",
		},
		{
			"hostile input that reduces to leading dots is kept as a non-traversal segment",
			"..;rm", "",
			"..rm",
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

func TestDotOnlyHostnamePathsStayUnderBackupDir(t *testing.T) {
	// M5.2 review H2 (CWE-22) regression: remote `uname -n` output that
	// sanitizes to a dot-only (or traversal-shaped) hostname used to survive
	// SanitizeHostname, and filepath.Join(dir, "..", …) then placed the
	// tarball one level ABOVE the backup dir — a remote-controlled write
	// outside backup.dir. Whatever the raw hostname, the built local path
	// must stay strictly UNDER the backup dir with no ".." segment anywhere.
	backupDir := t.TempDir()
	for _, raw := range []string{".", "..", ".x.", "..;rm", ".. ; $(x) .."} {
		host := SanitizeHostname(raw, "host.example.com:2222")
		name := TarballName(host, "web", fixedAt.UTC(), "UTC")
		localPath := filepath.Join(backupDir, host, "web", name)
		if !strings.HasPrefix(localPath, backupDir+string(filepath.Separator)) {
			t.Errorf("raw hostname %q: local path %q does not stay under backup dir %q", raw, localPath, backupDir)
		}
		for seg := range strings.SplitSeq(filepath.Clean(localPath), string(filepath.Separator)) {
			if seg == ".." {
				t.Errorf("raw hostname %q: cleaned local path %q contains a \"..\" segment", raw, localPath)
			}
		}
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
