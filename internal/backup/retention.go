package backup

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/epiclabs-cc/ctmgr/internal/ssh"
)

// pruneRemote enforces the container-host retention policy (ADR-0004): it
// lists remoteDir, keeps the newest `keep` tarballs that match exactly this
// hostname/stack pair, and deletes the rest oldest-first — for tarball
// names, lexical order IS chronological order within a day, and names are
// HHmm-stamped so it holds across days too.
//
// Every failure is best-effort: prune problems are returned as warnings for
// the caller's Detail, never as errors — a backup that already succeeded
// must not be reported as failed because cleanup hiccups. A listing that is
// truncated or otherwise unusable skips pruning entirely: deciding what to
// delete from partial data is never acceptable (Truncated is an error).
func pruneRemote(ctx context.Context, r ssh.Runner, hostname, stack, remoteDir string, keep int) []string {
	var warnings []string
	warnf := func(format string, args ...any) {
		warnings = append(warnings, fmt.Sprintf("warning: "+format, args...))
	}

	// remoteDir is allowlisted by config.ValidateRemoteDir (optional leading
	// ~, then [A-Za-z0-9._/-]+), so it embeds unquoted with tilde expansion
	// intact — same rule as every other remote command in this package.
	res, err := r.Run(ctx, "ls -1 "+remoteDir)
	switch {
	case err != nil:
		warnf("could not list %s for retention: %v; remote backups left as-is", remoteDir, err)
		return warnings
	case res.Truncated:
		// Truncated is an error, never partial data: without the full list we
		// must not decide what to delete.
		warnf("listing %s was truncated; skipping retention (remote backups left as-is)", remoteDir)
		return warnings
	case res.ExitCode != 0:
		warnf("listing %s failed (exit %d): %s; skipping retention (remote backups left as-is)",
			remoteDir, res.ExitCode, strings.TrimSpace(res.Stderr))
		return warnings
	}

	// Parse the listing locally. Only names matching the anchored
	// host_stack_timestamp pattern are ours; everything else (other hosts,
	// other stacks, path tricks, wrong extensions) is never a prune
	// candidate.
	re := tarballNameRe(hostname, stack)
	var ours []string
	for _, line := range strings.Split(res.Stdout, "\n") {
		if line == "" {
			continue
		}
		if re.MatchString(line) {
			ours = append(ours, line)
		}
	}

	sort.Strings(ours) // lexical == oldest-first (ADR-0004)
	excess := len(ours) - keep
	if excess <= 0 {
		return warnings
	}
	for _, name := range ours[:excess] {
		// The name is remote-derived output, so it is quoted even though the
		// anchored regex already restricts its charset (standing rule:
		// remote-derived values never travel unquoted). The command must
		// carry the FULL remote path: a bare `rm -f '<name>'` would resolve
		// against the remote HOME — rm -f exits 0 on missing paths, so
		// pruning would be a silent no-op and the remote dir would grow
		// unboundedly. remoteDir embeds unquoted (allowlisted charset, tilde
		// expansion intact), exactly like the tar/cat/probe paths.
		if res, err := r.Run(ctx, "rm -f "+remoteFilePath(remoteDir, ssh.QuotePOSIX(name))); err != nil {
			warnf("could not delete old backup %s: %v", name, err)
		} else if res.ExitCode != 0 {
			warnf("could not delete old backup %s (exit %d): %s", name, res.ExitCode, strings.TrimSpace(res.Stderr))
		}
	}
	return warnings
}

// pruneLocal enforces the LOCAL retention policy (ADR-0004, amended
// 2026-12-08): it lists dir (one stack's local backup directory — the
// host-major <localDir>/<hostname>/<stack>/ level), keeps the newest `keep`
// pulled tarballs that match exactly this hostname/stack pair, and deletes
// the rest oldest-first with os.Remove. Pure filesystem work on the control
// host — no SSH — mirroring pruneRemote in every safety property: the same
// anchored tarballNameRe discipline (only names matching this host+stack's
// tarball pattern are candidates; lexical order is chronological order), and
// best-effort semantics (every failure is a warning for the caller's Detail,
// never an error — a backup that already succeeded must not be reported as
// failed because cleanup hiccups).
//
// keep == 0 never reaches this function (tarPullRetain gates on keepLocal >
// 0): the default policy is UNLIMITED local retention — the v0.1.x posture —
// so pruning only ever happens by explicit opt-in.
//
// Non-regular entries wearing a tarball name (a directory, a symlink) are
// skipped loudly, never removed: os.Remove would happily delete an empty
// directory or a symlink this package did not create, and "it matched the
// regex" is not consent to remove anything but the regular tarball files the
// pull wrote.
func pruneLocal(dir, hostname, stack string, keep int) []string {
	var warnings []string
	warnf := func(format string, args ...any) {
		warnings = append(warnings, fmt.Sprintf("warning: "+format, args...))
	}

	// Defense in depth: tarPullRetain already gates on keepLocal > 0, but
	// this function must not rely on its caller — keep <= 0 means unlimited
	// retention (the default), never "delete everything", so it is a no-op
	// here too.
	if keep <= 0 {
		return warnings
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		warnf("could not list %s for local retention: %v; local backups left as-is", dir, err)
		return warnings
	}

	// Same anchored discipline as the remote prune: a name is a prune
	// candidate only when the regex accepts it in full. os.ReadDir names
	// carry no separators by construction, but the anchored regex still
	// rejects every other foreign shape (other hosts, other stacks, wrong
	// extensions, path tricks).
	re := tarballNameRe(hostname, stack)
	var ours []string
	for _, e := range entries {
		if !re.MatchString(e.Name()) {
			continue
		}
		if !e.Type().IsRegular() {
			warnf("skipping %s: not a regular file; local backups left as-is", filepath.Join(dir, e.Name()))
			continue
		}
		ours = append(ours, e.Name())
	}

	sort.Strings(ours) // lexical == oldest-first (ADR-0004)
	excess := len(ours) - keep
	if excess <= 0 {
		return warnings
	}
	for _, name := range ours[:excess] {
		if err := os.Remove(filepath.Join(dir, name)); err != nil {
			warnf("could not delete old local backup %s: %v", name, err)
		}
	}
	return warnings
}

// tarballNameRe builds the ANCHORED matcher for exactly this host+stack's
// tarballs. hostname and stack are regex-escaped (both may contain '.' and
// '-'), and the pattern ends at the exact ".tar.gz" extension — so
// "../../etc/passwd", a sibling stack's tarballs, or a ".tar.gz2" file can
// never match, and pruning can never touch a name outside our own naming
// scheme.
//
// The `_<TZ>` suffix is OPTIONAL (ADR-0004): legacy no-suffix names from
// backups made before the timezone suffix existed must still match and be
// pruned. When present, the TZ token is one of the three forms TarballName
// emits — "UTC", an IANA-derived label ([A-Za-z] then [A-Za-z0-9+-]*), or a
// numeric offset ([+-]\d{4}). The label branch keeps '+' because IANA zones
// like "Etc/GMT+5" sanitize to "Etc-GMT+5" (sanitizeTZLabel preserves the
// charset [A-Za-z0-9+-]); dropping '+' from the branch would make those
// backups unprunable. A leading letter still anchors the branch, so the
// offset form ([+-]\d{4}) and hostile tokens never sneak in: a token that
// starts with '+' or '-' can only match the offset branch (exactly 4
// digits), and a digit-leading token is rejected by both.
func tarballNameRe(hostname, stack string) *regexp.Regexp {
	return regexp.MustCompile(`^` +
		regexp.QuoteMeta(hostname) + `_` +
		regexp.QuoteMeta(stack) + `_` +
		`\d{8}-\d{4}(_(UTC|[A-Za-z][A-Za-z0-9+-]*|[-+]\d{4}))?\.tar\.gz$`)
}
