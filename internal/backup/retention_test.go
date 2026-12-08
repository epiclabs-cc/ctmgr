package backup

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// pruneListings builds an ls -1 stdout body from the given lines.
func pruneListings(lines ...string) string {
	return strings.Join(lines, "\n") + "\n"
}

func TestPruneRemoteMatchesBothNameFormats(t *testing.T) {
	// The `_<TZ>` suffix (ADR-0004) is optional in the retention matcher:
	// legacy no-suffix names from backups made before the suffix existed
	// must be pruned exactly like new suffixed ones. One listing, both
	// formats; keep 4 → the two oldest (one of each format) go.
	f := newFakeRunner().
		expect(cmdLs, result(0, pruneListings(
			"host1_web_20261201-0900.tar.gz",               // LEGACY: no suffix
			"host1_web_20261202-0900_UTC.tar.gz",           // new: UTC config
			"host1_web_20261203-0900.tar.gz",               // LEGACY: no suffix
			"host1_web_20261204-0900_Europe-Berlin.tar.gz", // new: IANA config
			"host1_web_20261205-0900_+0100.tar.gz",         // new: local config
			"host1_web_20261207-0905_UTC.tar.gz",           // the fresh backup
			"other_web_20261201-0900_UTC.tar.gz",           // other host
			"host1_db_20261201-0900_UTC.tar.gz",            // other stack
		), "")).
		expect("rm -f ~/backups/ctmgr/'host1_web_20261201-0900.tar.gz'", result(0, "", "")).
		expect("rm -f ~/backups/ctmgr/'host1_web_20261202-0900_UTC.tar.gz'", result(0, "", ""))

	warnings := pruneRemote(context.Background(), f, "host1", "web", "~/backups/ctmgr", 4)
	if len(warnings) != 0 {
		t.Errorf("warnings = %v, want none", warnings)
	}
	wantSeq := []string{
		cmdLs,
		"rm -f ~/backups/ctmgr/'host1_web_20261201-0900.tar.gz'",
		"rm -f ~/backups/ctmgr/'host1_web_20261202-0900_UTC.tar.gz'",
	}
	if len(f.ran) != len(wantSeq) {
		t.Fatalf("ran %v, want %v", f.ran, wantSeq)
	}
	for i, c := range wantSeq {
		if f.ran[i] != c {
			t.Errorf("command %d = %q, want %q", i, f.ran[i], c)
		}
	}
}

func TestPruneRemoteSuffixVariantsKeepOldestFirstOrder(t *testing.T) {
	// The same minute under different timezone configs (a config change can
	// produce this): lexical order is decided by the characters after the
	// timestamp — the legacy name's '.' (0x2E) sorts BEFORE the suffixed
	// variants' '_' (0x5F), and among suffixes '+' (0x2B) < 'U' (0x55) — so
	// pruning stays deterministic even though the suffix is not
	// chronologically meaningful (documented in ADR-0004). Same-minute
	// collisions are refused at creation; this only matters for mixed
	// histories.
	f := newFakeRunner().
		expect(cmdLs, result(0, pruneListings(
			"host1_web_20261201-0900_UTC.tar.gz",   // sorts last of the three ('_' + 'U')
			"host1_web_20261201-0900.tar.gz",       // legacy: '.' sorts before every '_'
			"host1_web_20261201-0900_+0100.tar.gz", // first of the suffixes ('_' + '+')
			"host1_web_20261207-0905_UTC.tar.gz",   // the fresh backup
		), "")).
		expect("rm -f ~/backups/ctmgr/'host1_web_20261201-0900.tar.gz'", result(0, "", "")).
		expect("rm -f ~/backups/ctmgr/'host1_web_20261201-0900_+0100.tar.gz'", result(0, "", "")).
		expect("rm -f ~/backups/ctmgr/'host1_web_20261201-0900_UTC.tar.gz'", result(0, "", ""))

	warnings := pruneRemote(context.Background(), f, "host1", "web", "~/backups/ctmgr", 1)
	if len(warnings) != 0 {
		t.Errorf("warnings = %v, want none", warnings)
	}
	// Oldest-first pruning in exactly the lexical order: the legacy name,
	// then the '+0100' variant, then the same-minute '_UTC' variant — the
	// fresh 09:05 backup is the newest and survives.
	wantSeq := []string{
		cmdLs,
		"rm -f ~/backups/ctmgr/'host1_web_20261201-0900.tar.gz'",
		"rm -f ~/backups/ctmgr/'host1_web_20261201-0900_+0100.tar.gz'",
		"rm -f ~/backups/ctmgr/'host1_web_20261201-0900_UTC.tar.gz'",
	}
	if len(f.ran) != len(wantSeq) {
		t.Fatalf("ran %v, want %v", f.ran, wantSeq)
	}
	for i, c := range wantSeq {
		if f.ran[i] != c {
			t.Errorf("command %d = %q, want %q", i, f.ran[i], c)
		}
	}
}

func TestPruneRemoteEtcGmtPlusLabelMatches(t *testing.T) {
	// Regression for the M3 '+' retention bug: a timezone config like
	// "Etc/GMT+5" sanitizes (sanitizeTZLabel) to the label "Etc-GMT+5" —
	// the label charset is [A-Za-z0-9+-], so '+' survives — but the
	// retention matcher's label branch used to reject '+', so those
	// tarballs were created and then NEVER pruned. The label branch must
	// accept '+' (after the leading letter) so such names match and prune.
	// keep 1 → the two oldest of ours go, oldest first.
	f := newFakeRunner().
		expect(cmdLs, result(0, pruneListings(
			"host1_web_20261201-0900_Etc-GMT+5.tar.gz",
			"host1_web_20261206-0900_Etc-GMT+5.tar.gz",
			"host1_web_20261207-0905_Etc-GMT+5.tar.gz", // the fresh backup
		), "")).
		expect("rm -f ~/backups/ctmgr/'host1_web_20261201-0900_Etc-GMT+5.tar.gz'", result(0, "", "")).
		expect("rm -f ~/backups/ctmgr/'host1_web_20261206-0900_Etc-GMT+5.tar.gz'", result(0, "", ""))

	warnings := pruneRemote(context.Background(), f, "host1", "web", "~/backups/ctmgr", 1)
	if len(warnings) != 0 {
		t.Errorf("warnings = %v, want none", warnings)
	}
	wantSeq := []string{
		cmdLs,
		"rm -f ~/backups/ctmgr/'host1_web_20261201-0900_Etc-GMT+5.tar.gz'",
		"rm -f ~/backups/ctmgr/'host1_web_20261206-0900_Etc-GMT+5.tar.gz'",
	}
	if len(f.ran) != len(wantSeq) {
		t.Fatalf("ran %v, want %v", f.ran, wantSeq)
	}
	for i, c := range wantSeq {
		if f.ran[i] != c {
			t.Errorf("command %d = %q, want %q", i, f.ran[i], c)
		}
	}
}

// TestTarballNameReAgreesWithSanitizeTZLabel is a direct round-trip check:
// every label sanitizeTZLabel can emit must be matched by the retention
// regex, and the widening for '+' must not break the offset alternation.
func TestTarballNameReAgreesWithSanitizeTZLabel(t *testing.T) {
	re := tarballNameRe("host1", "web")
	matches := []string{
		"host1_web_20261207-0900_UTC.tar.gz",           // literal
		"host1_web_20261207-0900_Europe-Berlin.tar.gz", // plain label
		"host1_web_20261207-0900_Etc-GMT+5.tar.gz",     // label containing '+'
		"host1_web_20261207-0900_+0100.tar.gz",         // offset form (with sign)
		"host1_web_20261207-0900.tar.gz",               // legacy: no suffix
	}
	for _, name := range matches {
		if !re.MatchString(name) {
			t.Errorf("tarballNameRe does not match %q", name)
		}
	}
	never := []string{
		"host1_web_20261207-0900_Etc-GMT+5.tar.gz/", // trailing separator
		"host1_web_20261207-0900_+Etc.tar.gz",       // '+' leading the token
		"host1_web_20261207-0900_123.tar.gz",        // digits-only token (3)
		"host1_web_20261207-0900_1234.tar.gz",       // digits-only token (4): offset branch demands a sign
		"host1_web_20261207-0900_Etc/GMT+5.tar.gz",  // '/' may not survive
		"host1_web_20261207-0900_Etc-GMT+5.tar.gzx", // wrong extension
	}
	for _, name := range never {
		if re.MatchString(name) {
			t.Errorf("tarballNameRe matches hostile name %q", name)
		}
	}
}

func TestPruneRemoteHostileTZTokensNeverMatch(t *testing.T) {
	// TZ-like tokens that the naming rule can never emit (path tricks, a
	// metacharacter, a digit-leading or malformed token, an empty token)
	// must never match the anchored regex — below the keep threshold,
	// nothing is deleted at all.
	f := newFakeRunner().expect(cmdLs, result(0, pruneListings(
		"host1_web_20261201-0900_../x.tar.gz",  // path traversal in the token
		"host1_web_20261201-0900_a/b.tar.gz",   // separator in the token
		"host1_web_20261201-0900_.tar.gz",      // empty token
		"host1_web_20261201-0900_1abc.tar.gz",  // digit-leading token
		"host1_web_20261201-0900_-12.tar.gz",   // malformed offset
		"host1_web_20261201-0900_UTC!x.tar.gz", // metacharacter in the token
		"host1_web_20261201-0900_+1.tar.gz",    // short offset
		"host1_web_20261201-0900_+abc.tar.gz",  // token starting with '+' but not a 4-digit offset
		"host1_web_20261201-0900_123.tar.gz",   // digits-only token (3): no branch matches
		"host1_web_20261201-0900_1234.tar.gz",  // digits-only token (4): offset branch demands a sign
		"host1_web_20261201-0900_UTC.tar.gz/",  // trailing separator after the extension
		"host1_web_20261206-0900_UTC.tar.gz",   // ours, new format
		"host1_web_20261207-0905_UTC.tar.gz",   // ours, new format (keep 2 → no pruning)
	), ""))

	warnings := pruneRemote(context.Background(), f, "host1", "web", "~/backups/ctmgr", 2)
	if len(warnings) != 0 {
		t.Errorf("warnings = %v, want none", warnings)
	}
	if len(f.ran) != 1 || f.ran[0] != cmdLs {
		t.Errorf("ran %v, want only the ls (hostile TZ tokens are never prune candidates)", f.ran)
	}
}

func TestPruneRemoteDeletesOnlyMatchingOldestFirst(t *testing.T) {
	// 6 of ours (fresh one included), keep 4 → the 2 oldest are pruned,
	// oldest first. Everything else in the listing is noise of the kinds
	// retention must never touch (see TestPruneRemoteNeverTouchesForeignNames).
	f := newFakeRunner().
		expect(cmdLs, result(0, pruneListings(
			"host1_web_20261201-0900.tar.gz",
			"host1_web_20261202-0900.tar.gz",
			"host1_web_20261203-0900.tar.gz",
			"host1_web_20261204-0900.tar.gz",
			"host1_web_20261205-0900.tar.gz",
			"host1_web_20261207-0905.tar.gz", // the fresh backup (legacy format: still matched)
			"other_web_20261201-0900.tar.gz", // other host
			"host1_db_20261201-0900.tar.gz",  // other stack
			"host1_web_20261201-0900.tar.gz2",
		), "")).
		expect("rm -f ~/backups/ctmgr/'host1_web_20261201-0900.tar.gz'", result(0, "", "")).
		expect("rm -f ~/backups/ctmgr/'host1_web_20261202-0900.tar.gz'", result(0, "", ""))

	warnings := pruneRemote(context.Background(), f, "host1", "web", "~/backups/ctmgr", 4)
	if len(warnings) != 0 {
		t.Errorf("warnings = %v, want none", warnings)
	}
	// Exact sequence: ls, then exactly the two oldest deletions in order —
	// each rm against the FULL remote path (a bare name would resolve
	// against the remote HOME and make rm -f a silent no-op; see
	// TestPruneRemoteRmTargetsFullRemotePath).
	wantSeq := []string{
		cmdLs,
		"rm -f ~/backups/ctmgr/'host1_web_20261201-0900.tar.gz'",
		"rm -f ~/backups/ctmgr/'host1_web_20261202-0900.tar.gz'",
	}
	if len(f.ran) != len(wantSeq) {
		t.Fatalf("ran %v, want %v", f.ran, wantSeq)
	}
	for i, c := range wantSeq {
		if f.ran[i] != c {
			t.Errorf("command %d = %q, want %q", i, f.ran[i], c)
		}
	}
}

func TestPruneRemoteNeverTouchesForeignNames(t *testing.T) {
	// Hostile and foreign names are never prune candidates — anchored
	// hostname/stack/timestamp/extension matching only. Below the keep
	// threshold, nothing is deleted at all.
	f := newFakeRunner().expect(cmdLs, result(0, pruneListings(
		"../../etc/passwd",
		"other-host_web_20261201-0900.tar.gz",        // other host
		"host1_db_20261201-0900.tar.gz",              // other stack
		"host1_web_20261201-0900.tar.gz2",            // wrong extension
		"host1_web_20261201-0900.tar.gz.bak",         // suffix sneaks past a sloppy regex
		"host1Xexample.com_web_20261201-0900.tar.gz", // dot must not match any char
		" host1_web_20261201-0900.tar.gz",            // leading whitespace breaks the anchor
		"host1_web_20261201-0900.tar.gz ",            // trailing whitespace breaks the anchor
		"junk",
		"",                               // empty line
		"host1_web_20261206-0900.tar.gz", // ours (1 of 2, keep 7 → no pruning)
		"host1_web_20261207-0905.tar.gz",
	), ""))

	warnings := pruneRemote(context.Background(), f, "host1", "web", "~/backups/ctmgr", 7)
	if len(warnings) != 0 {
		t.Errorf("warnings = %v, want none", warnings)
	}
	if len(f.ran) != 1 || f.ran[0] != cmdLs {
		t.Errorf("ran %v, want only the ls (no rm for foreign names, ever)", f.ran)
	}
}

func TestPruneRemoteDottedHostnameEscaping(t *testing.T) {
	// A hostname containing dots must match exactly (QuoteMeta), so a name
	// that differs only at a dot position can never sneak through.
	f := newFakeRunner().
		expect("ls -1 ~/rbk", result(0, pruneListings(
			"host.example.com_web_20261201-0900.tar.gz",
			"hostXexample.com_web_20261201-0900.tar.gz",
			"hostaexample.com_web_20261201-0900.tar.gz",
		), "")).
		expect("rm -f ~/rbk/'host.example.com_web_20261201-0900.tar.gz'", result(0, "", ""))

	warnings := pruneRemote(context.Background(), f, "host.example.com", "web", "~/rbk", 0)
	if len(warnings) != 0 {
		t.Errorf("warnings = %v, want none", warnings)
	}
	if len(f.ran) != 2 || f.ran[1] != "rm -f ~/rbk/'host.example.com_web_20261201-0900.tar.gz'" {
		t.Errorf("ran %v, want ls plus exactly the one matching rm", f.ran)
	}
}

// TestPruneRemoteRmTargetsFullRemotePath is the regression test for the M3
// retention bug: prune once issued `rm -f '<name>'` — a bare relative name
// the remote shell resolved against HOME. `rm -f` exits 0 on missing paths,
// so pruning was a silent no-op and the remote backup dir grew unboundedly.
// Every rm must target the full remote path (remote dir + quoted name).
func TestPruneRemoteRmTargetsFullRemotePath(t *testing.T) {
	const dir = "~/backups/ctmgr"
	f := newFakeRunner().
		expect(cmdLs, result(0, pruneListings(
			"host1_web_20261201-0900.tar.gz",
			"host1_web_20261202-0900.tar.gz",
			"host1_web_20261203-0900.tar.gz",
		), "")).
		expect("rm -f "+dir+"/'host1_web_20261201-0900.tar.gz'", result(0, "", "")).
		expect("rm -f "+dir+"/'host1_web_20261202-0900.tar.gz'", result(0, "", ""))

	if warnings := pruneRemote(context.Background(), f, "host1", "web", dir, 1); len(warnings) != 0 {
		t.Errorf("warnings = %v, want none", warnings)
	}
	var rmCount int
	for _, c := range f.ran {
		if !strings.HasPrefix(c, "rm -f") {
			continue
		}
		rmCount++
		// Regression assertion: every rm carries the remote dir prefix — a
		// bare-name rm (missing/hostile prefix) must fail this test.
		if !strings.HasPrefix(c, "rm -f "+dir+"/") {
			t.Errorf("rm %q does not target the remote backup dir %q; a bare name would resolve against the remote HOME and make rm -f a silent no-op", c, dir)
		}
	}
	if rmCount != 2 {
		t.Fatalf("issued %d rm commands, want 2", rmCount)
	}
	// Belt and braces: a bare-name rm starts with a quote right after
	// "rm -f ", so that literal must never appear in the recorded log.
	for _, c := range f.ran {
		if strings.Contains(c, "rm -f '") {
			t.Errorf("bare-name rm issued (would resolve against HOME): %q", c)
		}
	}
}

func TestPruneRemoteRmFailureWarnsAndContinues(t *testing.T) {
	// Each rm failure is a warning; the loop must continue pruning the rest.
	f := newFakeRunner().
		expect(cmdLs, result(0, pruneListings(
			"host1_web_20261201-0900.tar.gz",
			"host1_web_20261202-0900.tar.gz",
			"host1_web_20261203-0900.tar.gz",
			"host1_web_20261204-0900.tar.gz",
		), "")).
		expect("rm -f ~/backups/ctmgr/'host1_web_20261201-0900.tar.gz'", result(1, "", "rm: permission denied")).
		expectErr("rm -f ~/backups/ctmgr/'host1_web_20261202-0900.tar.gz'", errors.New("connection dropped")).
		expect("rm -f ~/backups/ctmgr/'host1_web_20261203-0900.tar.gz'", result(0, "", ""))

	warnings := pruneRemote(context.Background(), f, "host1", "web", "~/backups/ctmgr", 1)
	if len(warnings) != 2 {
		t.Fatalf("warnings = %v, want exactly 2", warnings)
	}
	if !strings.Contains(warnings[0], "warning: could not delete old backup host1_web_20261201-0900.tar.gz (exit 1)") ||
		!strings.Contains(warnings[0], "permission denied") {
		t.Errorf("warnings[0] = %q, want the exit-code warning with stderr", warnings[0])
	}
	if !strings.Contains(warnings[1], "warning: could not delete old backup host1_web_20261202-0900.tar.gz") ||
		!strings.Contains(warnings[1], "connection dropped") {
		t.Errorf("warnings[1] = %q, want the transport-error warning", warnings[1])
	}
	// The successful third deletion still ran after the two failures.
	if len(f.ran) != 4 {
		t.Fatalf("ran %v, want ls plus all three rms", f.ran)
	}
	if f.ran[3] != "rm -f ~/backups/ctmgr/'host1_web_20261203-0900.tar.gz'" {
		t.Errorf("last command = %q, want the third rm", f.ran[3])
	}
}

func TestPruneRemoteLsFailuresSkipPruning(t *testing.T) {
	tests := []struct {
		name     string
		setup    func(*fakeRunner)
		wantWarn string
	}{
		{
			"transport error",
			func(f *fakeRunner) { f.expectErr(cmdLs, errors.New("connection reset")) },
			"warning: could not list ~/backups/ctmgr for retention",
		},
		{
			"non-zero exit",
			func(f *fakeRunner) { f.expect(cmdLs, result(2, "", "ls: cannot access")) },
			"warning: listing ~/backups/ctmgr failed (exit 2)",
		},
		{
			"truncated listing",
			func(f *fakeRunner) {
				r := result(0, "host1_web_20261201-0900.tar.gz\n", "")
				r.Truncated = true
				f.expect(cmdLs, r)
			},
			"warning: listing ~/backups/ctmgr was truncated; skipping retention",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFakeRunner()
			tt.setup(f)
			// A listing below the keep threshold would otherwise prune
			// nothing either — feed data that WOULD trigger deletions if
			// it were trusted, to prove the skip is what held them back.
			if res, ok := f.results[cmdLs]; ok && !res.Truncated && res.ExitCode == 0 {
				t.Fatal("setup must make the listing unusable for this test")
			}
			warnings := pruneRemote(context.Background(), f, "host1", "web", "~/backups/ctmgr", 1)
			if len(warnings) != 1 || !strings.Contains(warnings[0], tt.wantWarn) {
				t.Errorf("warnings = %v, want one containing %q", warnings, tt.wantWarn)
			}
			for _, c := range f.ran {
				if strings.HasPrefix(c, "rm -f") {
					t.Errorf("rm issued despite an unusable listing: %q", c)
				}
			}
			if len(f.ran) != 1 || f.ran[0] != cmdLs {
				t.Errorf("ran %v, want only the ls", f.ran)
			}
		})
	}
}

func TestPruneRemoteKeepThreshold(t *testing.T) {
	// keep >= len(ours): nothing to delete, no rm commands at all.
	f := newFakeRunner().expect(cmdLs, result(0, pruneListings(
		"host1_web_20261201-0900.tar.gz",
		"host1_web_20261202-0900.tar.gz",
		"host1_web_20261203-0900.tar.gz",
	), ""))

	if warnings := pruneRemote(context.Background(), f, "host1", "web", "~/backups/ctmgr", 3); len(warnings) != 0 {
		t.Errorf("warnings = %v, want none", warnings)
	}
	if len(f.ran) != 1 || f.ran[0] != cmdLs {
		t.Errorf("ran %v, want only the ls (at-threshold means no deletions)", f.ran)
	}
}

// seedTarballs creates empty regular files named names inside dir (the
// per-host, per-stack scope pruneLocal works on) and returns their full
// paths, for existence assertions.
func seedTarballs(t *testing.T, dir string, names ...string) []string {
	t.Helper()
	paths := make([]string, len(names))
	for i, n := range names {
		p := filepath.Join(dir, n)
		if err := os.WriteFile(p, []byte("tarball"), 0o600); err != nil {
			t.Fatalf("seed %s: %v", p, err)
		}
		paths[i] = p
	}
	return paths
}

func TestPruneLocalKeepsNewestDeletesOldest(t *testing.T) {
	// keep_local=2 over 4 seeded matching names → the oldest two are
	// removed from disk, the newest two survive. Lexical order is
	// chronological order (ADR-0004), exactly like the remote prune.
	dir := t.TempDir()
	names := []string{
		"host1_web_20261201-0900.tar.gz",
		"host1_web_20261202-0900.tar.gz",
		"host1_web_20261203-0900.tar.gz",
		"host1_web_20261204-0900.tar.gz",
	}
	paths := seedTarballs(t, dir, names...)

	warnings := pruneLocal(dir, "host1", "web", 2)
	if len(warnings) != 0 {
		t.Errorf("warnings = %v, want none", warnings)
	}
	for _, p := range paths[:2] {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("%s still exists (stat err %v), want it removed", p, err)
		}
	}
	for _, p := range paths[2:] {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("%s should have survived pruning: %v", p, err)
		}
	}
}

func TestPruneLocalTouchesOnlyMatchingNames(t *testing.T) {
	// Foreign names (other host, other stack, wrong extension, junk) and a
	// directory named like a tarball are never candidates: below the keep
	// threshold nothing is removed at all, and a non-regular entry wearing a
	// matching name is skipped loudly rather than removed — os.Remove would
	// happily delete an empty directory or a symlink this package did not
	// create.
	dir := t.TempDir()
	foreign := seedTarballs(t, dir,
		"other-host_web_20261201-0900.tar.gz", // other host
		"host1_db_20261201-0900.tar.gz",       // other stack
		"host1_web_20261201-0900.tar.gz2",     // wrong extension
		"host1_web_20261201-0900.tar.gz.bak",  // trailing junk
		"junk",                                // not even close
	)
	// A directory whose name matches the tarball pattern exactly.
	tarballDir := filepath.Join(dir, "host1_web_20261201-0900.tar.gz")
	if err := os.Mkdir(tarballDir, 0o700); err != nil {
		t.Fatal(err)
	}

	warnings := pruneLocal(dir, "host1", "web", 9)
	if len(warnings) != 1 || !strings.Contains(warnings[0],
		"warning: skipping "+tarballDir+": not a regular file; local backups left as-is") {
		t.Errorf("warnings = %v, want exactly the not-a-regular-file warning", warnings)
	}
	for _, p := range foreign {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("foreign file %s was removed: %v", p, err)
		}
	}
	if _, err := os.Stat(tarballDir); err != nil {
		t.Errorf("the tarball-named directory was removed: %v", err)
	}
}

func TestPruneLocalOtherStackDirUntouched(t *testing.T) {
	// pruneLocal operates on ONE stack's directory (the host-major
	// <dir>/<hostname>/<stack>/ level); a sibling stack's directory next to
	// it is a different scope and must never be reached.
	root := t.TempDir()
	webDir := filepath.Join(root, "host1", "web")
	dbDir := filepath.Join(root, "host1", "db")
	for _, d := range []string{webDir, dbDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	webPaths := seedTarballs(t, webDir,
		"host1_web_20261201-0900.tar.gz",
		"host1_web_20261202-0900.tar.gz",
		"host1_web_20261203-0900.tar.gz",
		"host1_web_20261204-0900.tar.gz",
	)
	dbPaths := seedTarballs(t, dbDir,
		"host1_db_20261201-0900.tar.gz",
		"host1_db_20261202-0900.tar.gz",
	)

	if warnings := pruneLocal(webDir, "host1", "web", 2); len(warnings) != 0 {
		t.Errorf("warnings = %v, want none", warnings)
	}
	// web: keep the newest two, as everywhere else.
	if _, err := os.Stat(webPaths[0]); !os.IsNotExist(err) {
		t.Errorf("%s still exists, want it removed", webPaths[0])
	}
	if _, err := os.Stat(webPaths[1]); !os.IsNotExist(err) {
		t.Errorf("%s still exists, want it removed", webPaths[1])
	}
	for _, p := range webPaths[2:] {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("%s should have survived: %v", p, err)
		}
	}
	// db: untouched, byte-for-byte the same directory contents.
	for _, p := range dbPaths {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("sibling stack file %s was touched: %v", p, err)
		}
	}
}

func TestPruneLocalZeroKeepRemovesNothing(t *testing.T) {
	// keep == 0 means UNLIMITED local retention (the default, opt-in
	// pruning): never a "delete everything" command. Defense in depth —
	// tarPullRetain also gates on keepLocal > 0.
	dir := t.TempDir()
	paths := seedTarballs(t, dir,
		"host1_web_20261201-0900.tar.gz",
		"host1_web_20261202-0900.tar.gz",
	)

	if warnings := pruneLocal(dir, "host1", "web", 0); len(warnings) != 0 {
		t.Errorf("warnings = %v, want none", warnings)
	}
	for _, p := range paths {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("%s was removed under keep_local=0: %v", p, err)
		}
	}
}

func TestPruneLocalListingFailureWarnsOnly(t *testing.T) {
	// An unreadable scope directory is a warning, never an error: a backup
	// that already succeeded must not be reported as failed because cleanup
	// hiccups.
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o000); err != nil {
		t.Fatal(err)
	}
	// Restore perms so t.TempDir's deferred removal succeeds.
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

	warnings := pruneLocal(dir, "host1", "web", 2)
	if len(warnings) != 1 || !strings.Contains(warnings[0],
		"warning: could not list "+dir+" for local retention") {
		t.Errorf("warnings = %v, want the listing-failure warning", warnings)
	}
}
