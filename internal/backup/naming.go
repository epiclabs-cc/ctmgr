package backup

import (
	"fmt"
	"strings"
	"time"

	"github.com/epiclabs-cc/ctmgr/internal/config"
)

// now is the clock the package reads for tarball timestamps. A
// package-level variable so tests can pin it to a fixed instant.
var now = time.Now

// nameLayout is the timestamp layout inside a tarball name: YYYYMMDD-HHmm.
// Within a day, lexical order of the name equals chronological order of the
// backup (ADR-0004), which is what the retention prune relies on.
const nameLayout = "20060102-1504"

// TarballName renders the tarball file name for hostname and stack at time
// t: <host>_<stack>_<YYYYMMDD-HHmm>_<TZ>.tar.gz (ADR-0004).
//
// t must arrive already localized by the caller (via config.ResolveTimezone
// — see Run); formatting uses the Time's embedded location, so a
// Europe/Berlin clock and a UTC clock produce different names for the same
// instant. That is by design: the name reflects the configured timezone.
//
// tzConfig is the RAW configured backup.timezone value: the call site
// passes it straight from the config (prepareBackup has already verified
// it resolves — see resolveLocation) and TarballName owns the mapping to
// the name's TZ token, in one place:
//
//   - "UTC" (case-insensitive)  → the literal "UTC";
//   - "local" (case-insensitive) → the timestamp's UTC offset, formatted
//     +HHMM / -HHMM (e.g. "+0100");
//   - anything else (an IANA zone name) → the name with "/" replaced by
//     "-" and everything outside [A-Za-z0-9+-] dropped (e.g.
//     "Europe/Berlin" → "Europe-Berlin"); a label that sanitizes to
//     nothing falls back to the offset form.
func TarballName(hostname, stack string, t time.Time, tzConfig string) string {
	return fmt.Sprintf("%s_%s_%s_%s.tar.gz", hostname, stack, t.Format(nameLayout), tzSuffix(tzConfig, t))
}

// tzSuffix maps the raw configured timezone value to the TZ token of a
// tarball name (see TarballName for the three forms). The offset fallback
// formats t's OWN offset — t is already localized by the caller, so
// "-0700" renders the configured zone's UTC offset at that instant
// (+HHMM / -HHMM).
func tzSuffix(tzConfig string, t time.Time) string {
	offset := t.Format("-0700")
	switch strings.ToLower(tzConfig) {
	case "utc":
		return "UTC"
	case "local":
		return offset
	}
	if label := sanitizeTZLabel(tzConfig); label != "" {
		return label
	}
	return offset
}

// sanitizeTZLabel reduces a configured timezone label to the TZ token
// charset [A-Za-z0-9+-]: the IANA separator "/" becomes "-" and every
// other rune outside the charset is dropped. The token is inert by
// construction — it lands inside a file name that retention matches with
// an anchored regex (tarballNameRe) — so no shell metacharacter may
// survive.
func sanitizeTZLabel(raw string) string {
	s := strings.ReplaceAll(raw, "/", "-")
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9',
			r == '-', r == '+':
			b.WriteRune(r)
		}
	}
	return b.String()
}

// SanitizeHostname reduces remote-derived hostname output (e.g. the stdout
// of `uname -n`) to the charset a tarball name may contain —
// [A-Za-z0-9.-] — stripping everything else. Remote output is untrusted
// (ADR-0002): it never reaches a command or file name unsanitized, and the
// sanitized name is the only form that is re-interpolated (retention
// matches it with an anchored regex; QuotePOSIX covers the rest).
//
// An empty result falls back to the sanitized host address, with dots and
// colons turned into dashes (so "host.example.com:2222" becomes
// "host-example-com-2222"); the fallback itself is sanitized too. If even
// that yields nothing, "unknown-host" keeps names well-formed. A result
// made of dots only (remote `uname -n` = "..", say) counts as empty and
// takes the same fallback: as a path segment it would escape the backup
// directory (CWE-22).
func SanitizeHostname(raw, fallbackAddress string) string {
	if s := keepNameChars(raw); s != "" {
		return s
	}
	fallback := strings.NewReplacer(":", "-", ".", "-").Replace(fallbackAddress)
	if s := keepNameChars(fallback); s != "" {
		return s
	}
	return "unknown-host"
}

// keepNameChars keeps only the tarball-name charset [A-Za-z0-9.-] and drops
// every other rune. A result made of dots only (".", "..", ".."-shaped
// output) is treated as empty: as a path segment such a name would escape
// the backup directory (CWE-22 — remote `uname -n` output is untrusted, and
// filepath.Join(dir, "..", …) climbs a level), so the caller's fallback
// chain must apply instead.
func keepNameChars(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9',
			r == '.', r == '-':
			b.WriteRune(r)
		}
	}
	if out := b.String(); strings.Trim(out, ".") != "" {
		return out
	}
	return ""
}

// resolveLocation wraps config.ResolveTimezone — one home for the rule.
// "local"/"UTC" (case-insensitive) map to time.Local/time.UTC, anything
// else goes through time.LoadLocation as an IANA zone name; the error names
// the offending value.
func resolveLocation(tz string) (*time.Location, error) {
	return config.ResolveTimezone(tz)
}
