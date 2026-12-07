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
// t: <host>_<stack>_<YYYYMMDD-HHmm>.tar.gz (ADR-0004).
//
// t must arrive already localized by the caller (via config.ResolveTimezone
// — see Run); formatting uses the Time's embedded location, so a
// Europe/Berlin clock and a UTC clock produce different names for the same
// instant. That is by design: the name reflects the configured timezone.
func TarballName(hostname, stack string, t time.Time) string {
	return fmt.Sprintf("%s_%s_%s.tar.gz", hostname, stack, t.Format(nameLayout))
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
// that yields nothing, "unknown-host" keeps names well-formed.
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
// every other rune.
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
	return b.String()
}

// resolveLocation wraps config.ResolveTimezone — one home for the rule.
// "local"/"UTC" (case-insensitive) map to time.Local/time.UTC, anything
// else goes through time.LoadLocation as an IANA zone name; the error names
// the offending value.
func resolveLocation(tz string) (*time.Location, error) {
	return config.ResolveTimezone(tz)
}
