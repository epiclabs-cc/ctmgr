package backup

import (
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/epiclabs-cc/ctmgr/internal/config"
	"github.com/epiclabs-cc/ctmgr/internal/core"
	"github.com/epiclabs-cc/ctmgr/internal/ssh"
)

// ResultState says how a stack's backup ended.
type ResultState int

const (
	// StateOK: the tarball was created, pulled, and verified (retention
	// hiccups are warnings in Detail, not a failure).
	StateOK ResultState = iota
	// StateError: the backup failed; err carries the cause.
	StateError
	// StateStackDown: stop-start mode completed the backup, but the stack
	// did not come back up after the restart (one automatic retry
	// exhausted). The local tarball is the safety net and the Detail names
	// it and the remote copy loudly — a stack left down must never be
	// silent (ADR-0004). Callers must treat this as a failure (exit 1).
	StateStackDown
)

// String renders the state for human output.
func (s ResultState) String() string {
	switch s {
	case StateOK:
		return "ok"
	case StateError:
		return "error"
	case StateStackDown:
		return "stack-down"
	default:
		return fmt.Sprintf("ResultState(%d)", int(s))
	}
}

// Result is one stack's backup outcome. Detail carries the human-readable
// summary line (tarball name, local count and size) plus any best-effort
// warnings (e.g. retention failures), one per line; callers print it
// verbatim. LocalPath is the pulled tarball's path on the local machine
// ("" when no tarball was produced — every error path leaves none behind
// except the stack-down path, where it names the safety net).
type Result struct {
	Stack     string
	State     ResultState
	Detail    string
	LocalPath string
}

// stackNameRe is the allowlist for stack names entering this package: a
// stack name ends up inside remote paths (the tar -C directory) and inside
// the tarball file name, which is embedded unquoted, so anything outside
// [A-Za-z0-9._-]+ is rejected up front. It mirrors config's stacks-map-key
// rule so both layers agree.
var stackNameRe = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

// backupSpec is the resolved, validated backup policy for one stack: the
// shared preflight both modes run before any remote command is issued.
type backupSpec struct {
	stack     string
	stacksDir string
	remoteDir string
	localDir  string
	hostAddr  string // sanitized-hostname fallback (config's host address)
	loc       *time.Location
	tz        string // the RAW configured timezone value; TarballName maps it to the name's TZ token
	keep      int
	keepLocal int // 0 = unlimited local retention (the default; no local pruning)
	mode      string
}

// tarOutcome is what the shared tar/pull/verify/retention core produced for
// one stack. stop-start needs the paths too: its stack-down Detail names the
// local tarball (the safety net) and the remote copy.
type tarOutcome struct {
	name       string   // tarball file name
	remotePath string   // remote tarball path (remoteDir + "/" + name)
	localPath  string   // local pulled copy
	summary    string   // the human summary line
	warnings   []string // retention/summary warnings for Detail
}

// Run backs up one stack (ADR-0004), dispatching on the stack's effective
// backup mode:
//
//   - live (the default): tar the stack directory on the container host
//     while it keeps running, pull the tarball through Stream, verify the
//     full gzip stream, then enforce remote retention (liveBackup).
//   - stop-start: stop the stack's containers, run the same tar/pull/verify
//     core, then bring the stack back up and verify it is running again
//     (stopStartBackup). A stack that will not come back up is never
//     silent: the Result is StateStackDown with a loud Detail naming the
//     local tarball (the safety net) and the remote copy. Drift is
//     advisory here and never blocks the backup (ADR-0003).
//
// cfg must be a config the caller loaded (defaults applied); stack names a
// stack discovered under stacks_dir, and hostname output from the host are
// untrusted and sanitized/parsed locally — remote-derived output is never
// re-interpolated into commands unquoted (see pruneRemote) or unsanitized
// (see SanitizeHostname).
func Run(ctx context.Context, r ssh.Runner, cfg config.Config, stack string) (Result, error) {
	if !stackNameRe.MatchString(stack) || stack == "." || stack == ".." {
		return Result{Stack: stack, State: StateError}, fmt.Errorf("backup %q: invalid stack name; stack names may contain only letters, digits, dot, underscore, dash", stack)
	}
	spec, err := prepareBackup(cfg, stack)
	if err != nil {
		return Result{Stack: stack, State: StateError}, err
	}
	switch spec.mode {
	case config.ModeLive:
		return liveBackup(ctx, r, spec)
	case config.ModeStopStart:
		return stopStartBackup(ctx, r, cfg, spec)
	default:
		return Result{Stack: stack, State: StateError}, fmt.Errorf("backup %s: unknown backup mode %q; use %q or %q", stack, spec.mode, config.ModeLive, config.ModeStopStart)
	}
}

// prepareBackup resolves and validates the backup policy for stack: the
// preflight shared by every mode, so validation always happens before any
// remote command and a config problem can never leave a half-run behind.
func prepareBackup(cfg config.Config, stack string) (backupSpec, error) {
	b := cfg.EffectiveBackup(stack)

	// Defense in depth: config.Load validates remote_dir, but this package
	// must not rely on its caller having loaded the config through Load.
	if err := config.ValidateRemoteDir(b.RemoteDir); err != nil {
		return backupSpec{}, fmt.Errorf("backup %s: %w", stack, err)
	}
	loc, err := resolveLocation(b.Timezone)
	if err != nil {
		return backupSpec{}, fmt.Errorf("backup %s: %w", stack, err)
	}
	// The local dir is expanded here (not trusted to have been expanded):
	// Load expands the top-level dir, and a per-stack dir override can carry
	// a raw ~ through EffectiveBackup.
	localDir, err := config.ExpandPath(b.Dir)
	if err != nil {
		return backupSpec{}, fmt.Errorf("backup %s: local backup dir: %w", stack, err)
	}
	if b.KeepRemote < 0 {
		return backupSpec{}, fmt.Errorf("backup %s: keep_remote %d is negative; backups to keep must be 0 or more", stack, b.KeepRemote)
	}
	// Defense in depth again: config.ValidateShape rejects a negative
	// keep_local at load, but this package must not rely on its caller.
	if b.KeepLocal < 0 {
		return backupSpec{}, fmt.Errorf("backup %s: keep_local %d is negative; backups to keep must be 0 or more (0 = keep everything locally)", stack, b.KeepLocal)
	}
	if cfg.StacksDir == "" {
		return backupSpec{}, fmt.Errorf("backup %s: stacks_dir is empty; set it in the config (e.g. \"containers\")", stack)
	}
	return backupSpec{
		stack:     stack,
		stacksDir: cfg.StacksDir,
		remoteDir: b.RemoteDir,
		localDir:  localDir,
		hostAddr:  cfg.Host.Address,
		loc:       loc,
		tz:        b.Timezone,
		keep:      b.KeepRemote,
		keepLocal: b.KeepLocal,
		mode:      b.Mode,
	}, nil
}

// liveBackup is the live-tar mode: back the stack up while it keeps running.
func liveBackup(ctx context.Context, r ssh.Runner, spec backupSpec) (Result, error) {
	out, err := tarPullRetain(ctx, r, spec)
	if err != nil {
		return Result{Stack: spec.stack, State: StateError}, err
	}
	return Result{
		Stack:     spec.stack,
		State:     StateOK,
		Detail:    joinDetail(out.summary, out.warnings...),
		LocalPath: out.localPath,
	}, nil
}

// recoveryTimeout bounds every post-failure recovery attempt (the tar-
// failure best-effort `up -d`, and restartAndVerify's `up -d` + verify).
// Recovery runs on a context derived with context.WithoutCancel, so it
// survives the caller's cancellation (SIGINT, a keepalive dead-peer
// self-close) — exactly when the stack is down is when the automatic
// recovery matters most — but never indefinitely: 2 minutes, then it fails
// loudly like any other attempt.
const recoveryTimeout = 2 * time.Minute

// stopStartBackup is the stop-tar-start mode (ADR-0004): stop the stack's
// containers so the tarball is consistent, run the same tar/pull/verify/
// retention core as the live mode, then bring the stack back up and verify
// it is actually running again.
//
// Order is deliberate:
//
//  1. resolve the compose file (the discovery probe, exported as
//     core.ComposeFile — compose.yml preferred, ADR-0003);
//  2. drift advisory — informational only, never a blocker (ADR-0003);
//  3. `docker compose stop` — a failure aborts BEFORE any tar: no remote
//     file, no local file, and the stack keeps running as it was;
//  4. the shared tar/pull/verify/retention core, while the stack is down —
//     a failure here brings the stack back up best-effort before the loud
//     error (a stopped stack is never left behind silently, ADR-0004);
//     that recovery runs on an independent, 2-minute-bounded context that
//     survives caller-context cancellation (see recoveryTimeout);
//  5. `docker compose up -d`, then 6. `docker compose ps` must report at
//     least one running container. One failed attempt (a failed up, or a
//     ps that reports nothing) buys ONE automatic retry; still failing →
//     Result{State: StateStackDown} with a Detail that states STACK MAY BE
//     DOWN and names the local tarball (the safety net, already pulled and
//     verified) and the remote copy. The local file is never deleted on
//     this path.
func stopStartBackup(ctx context.Context, r ssh.Runner, cfg config.Config, spec backupSpec) (Result, error) {
	res := Result{Stack: spec.stack, State: StateError}
	stackDir := spec.stacksDir + "/" + spec.stack

	// 1. Resolve the compose file. "" means the directory holds neither
	// compose file: not a stack directory, nothing to stop or back up.
	composeFile, err := core.ComposeFile(ctx, r, stackDir)
	if err != nil {
		return res, fmt.Errorf("backup %s: cannot probe the compose file in %s: %w", spec.stack, stackDir, err)
	}
	if composeFile == "" {
		return res, fmt.Errorf("backup %s: no compose.yml or docker-compose.yml in %s; not a stack directory", spec.stack, stackDir)
	}

	// 2. Drift advisory — appended to Detail, never blocks (ADR-0003).
	advisory := driftAdvisory(ctx, r, cfg, spec.stack)

	// 3. Stop the stack before any tar. Quoting: stackDir is config- and
	// discovery-derived (QuotePOSIX'd), composeFile is one of two literals
	// the probe echoed — quoted anyway, per the standing rule.
	if err := runCompose(ctx, r, stackDir, composeFile, "stop"); err != nil {
		return res, fmt.Errorf("backup %s: docker compose stop failed; nothing was backed up and the stack is unchanged: %w", spec.stack, err)
	}

	// 4. The shared tar/pull/verify/retention core, stack stopped. It stays
	// on the caller ctx on purpose: cancellation must abort the tar/pull
	// promptly — that is correct behavior, not a bug to route around.
	out, tarErr := tarPullRetain(ctx, r, spec)
	if tarErr != nil {
		// The stack is DOWN here and the backup failed: never leave it
		// behind silently (ADR-0004). Bring it back up best-effort; the
		// backup failure stays the headline.
		//
		// The recovery runs on an independent context (recoveryTimeout):
		// the caller's ctx may be canceled already — SIGINT, or a keepalive
		// dead-peer self-close mid-backup — and a canceled ctx would fail
		// the recovery instantly, leaving the ADR-promised automatic
		// restart dead exactly when it matters most. The bound does not
		// conjure a dead SSH connection back to life: recovery commands
		// travel over the same Runner, so connection loss still fails the
		// recovery loudly and the manual `docker compose up -d` in the
		// error remains the fallback.
		rc, cancel := context.WithTimeout(context.WithoutCancel(ctx), recoveryTimeout)
		defer cancel()
		if upErr := runCompose(rc, r, stackDir, composeFile, "up -d"); upErr != nil {
			return res, fmt.Errorf("backup %s: %w; the stack was stopped for the backup and COULD NOT be brought back up (STACK MAY BE DOWN — run `docker compose up -d` manually in %s): %v",
				spec.stack, tarErr, stackDir, upErr)
		}
		return res, fmt.Errorf("backup %s: %w (the stack was stopped for the backup and has been brought back up)", spec.stack, tarErr)
	}

	// 5+6. Bring the stack back up and verify it is running again.
	if err := restartAndVerify(ctx, r, stackDir, composeFile); err != nil {
		res.State = StateStackDown
		// The safety net: the pulled tarball exists and stays — name it in
		// LocalPath so cmd can print the path even though Detail is long.
		res.LocalPath = out.localPath
		res.Detail = joinDetail(
			fmt.Sprintf("backup of %s: STACK MAY BE DOWN — the stack was stopped for the backup but did not come back up (%v)", spec.stack, err),
			fmt.Sprintf("the backup itself succeeded: the local tarball is safe at %s; a remote copy is at %s", out.localPath, out.remotePath),
		)
		if len(out.warnings) > 0 || advisory != "" {
			rest := append(append([]string{}, out.warnings...), advisory)
			res.Detail = joinDetail(res.Detail, rest...)
		}
		return res, nil
	}

	return Result{
		Stack:     spec.stack,
		State:     StateOK,
		Detail:    joinDetail(out.summary, append(out.warnings, advisory)...),
		LocalPath: out.localPath,
	}, nil
}

// composeCmd renders one `docker compose` invocation for the stack. It
// delegates to core.ComposeCommand, which runs the command from INSIDE the
// stack directory (docker compose resolves -f against the process working
// directory, not --project-directory). Both paths are QuotePOSIX-quoted:
// stackDir is config- and discovery-derived, composeFile a probe-echoed
// literal — quoting is the standing rule for anything that travels into a
// remote command.
func composeCmd(stackDir, composeFile, verb string) string {
	return core.ComposeCommand(stackDir, composeFile, verb)
}

// runCompose runs one `docker compose` verb for the stack and maps a failure
// (transport, truncation, non-zero exit) to a loud error carrying the
// remote's own stderr.
func runCompose(ctx context.Context, r ssh.Runner, stackDir, composeFile, verb string) error {
	res, err := r.Run(ctx, composeCmd(stackDir, composeFile, verb))
	switch {
	case err != nil:
		return err
	case res.Truncated:
		// Truncated is an error, never a shrug: a clipped diagnostic is not
		// a verified outcome.
		return fmt.Errorf("remote output truncated; retry")
	case res.ExitCode != 0:
		return fmt.Errorf("exit %d: %s", res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	return nil
}

// verifyRunning asks compose whether the stack is running again. It reuses
// core.RunningImages (same command and parsing rules as status); "running"
// means at least one container reported. Empty output is a verification
// FAILURE here, not a valid state: a stack that came back with nothing
// running is exactly the loud failure stop-start exists to catch.
func verifyRunning(ctx context.Context, r ssh.Runner, stackDir, composeFile string) (bool, error) {
	imgs, err := core.RunningImages(ctx, r, stackDir, composeFile)
	if err != nil {
		return false, err
	}
	return len(imgs) > 0, nil
}

// restartAndVerify brings the stack back up and verifies it is running: up
// -d, then ps must report at least one container. A failed up skips the ps
// (the attempt failed on its own terms) and a ps that reports nothing (or
// fails) both buy ONE automatic retry; a second failure returns the last
// cause for the caller's loud stack-down Detail.
//
// Every attempt runs on an independent context (recoveryTimeout, 2 minutes,
// via context.WithoutCancel): a caller whose ctx was canceled — SIGINT or a
// keepalive dead-peer self-close — while the stack is stopped must still
// get the ADR-0004 automatic recovery, not an instant failure of the up/ps
// calls. The independence is bounded in two ways: recovery never outlives
// its own 2-minute budget, and it does NOT survive a dead SSH connection —
// recovery commands travel over the same Runner, so a dead connection (or a
// stream/dead-conn reality on an independently-canceled parent) still fails
// the recovery loudly, leaving the manual command in the caller's error as
// the fallback.
func restartAndVerify(ctx context.Context, r ssh.Runner, stackDir, composeFile string) error {
	// Recovery outlives caller cancellation (WithoutCancel) but not
	// forever: bounded at recoveryTimeout, then it fails loudly like any
	// other attempt.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), recoveryTimeout)
	defer cancel()
	var lastErr error
	for attempt := 0; attempt < 2; attempt++ {
		if err := runCompose(ctx, r, stackDir, composeFile, "up -d"); err != nil {
			lastErr = err
			continue
		}
		running, err := verifyRunning(ctx, r, stackDir, composeFile)
		switch {
		case err != nil:
			lastErr = err
		case !running:
			lastErr = fmt.Errorf("docker compose ps reports no running containers")
		default:
			return nil
		}
	}
	return lastErr
}

// driftAdvisory runs the status probe for this one stack and returns an
// advisory Detail line when the stack is not in its configured state —
// DRIFT, UNCONFIGURED (ADR-0003: both are informational), or a probe that
// failed outright (a broken status probe must not block a backup either).
// "" means "no advisory". It reuses core.StackStatuses with a filter, so the
// drift rules live in exactly one place.
func driftAdvisory(ctx context.Context, r ssh.Runner, cfg config.Config, stack string) string {
	stats, err := core.StackStatuses(ctx, r, cfg, stack)
	switch {
	case err != nil:
		return "advisory: drift check skipped: " + err.Error()
	case len(stats) != 1:
		return "advisory: drift check skipped: stack not found by the status probe"
	}
	switch st := stats[0]; st.State {
	case core.StateDrift:
		return "advisory: drift detected: " + st.Detail
	case core.StateUnconfigured:
		return "advisory: " + st.Detail
	case core.StateError:
		return "advisory: drift check failed: " + st.Detail
	default:
		return "" // StateOK: no advisory
	}
}

// remoteFilePath joins remoteDir and a tarball file name into the full
// remote path every command that touches the file uses (the [ -f ] probe,
// tar czf, cat, and the retention rm). remoteDir is allowlist-validated by
// config.ValidateRemoteDir and embedded UNQUOTED (tilde expansion intact —
// see tarPullRetain); the name is built locally from sanitized/allowlisted
// parts, and callers QuotePOSIX-quote it whenever it is remote-derived.
func remoteFilePath(remoteDir, name string) string {
	return remoteDir + "/" + name
}

// tarPullRetain is the shared core of both backup modes: read the container
// host's hostname, ensure the remote backup dir exists, refuse a same-minute
// name collision, tar the stack directory remotely, pull the tarball through
// Stream, verify the full gzip stream (the trailer's CRC/ISIZE included,
// matching ADR-0010's claim), then enforce retention — remote first
// (pruneRemote), then the local pulled copies when keep_local opted into
// pruning (pruneLocal). Errors are loud and carry the stack prefix;
// retention hiccups are warnings on the outcome, never errors.
func tarPullRetain(ctx context.Context, r ssh.Runner, spec backupSpec) (tarOutcome, error) {
	stack := spec.stack

	// Remote hostname — untrusted output, sanitized before it reaches a
	// name; the (already sanitized) address is the fallback.
	hostRes, err := r.Run(ctx, "uname -n")
	switch {
	case err != nil:
		return tarOutcome{}, fmt.Errorf("backup %s: cannot read the container host's hostname: %w", stack, err)
	case hostRes.Truncated:
		return tarOutcome{}, fmt.Errorf("backup %s: hostname output was truncated", stack)
	case hostRes.ExitCode != 0:
		return tarOutcome{}, fmt.Errorf("backup %s: uname -n failed (exit %d): %s", stack, hostRes.ExitCode, strings.TrimSpace(hostRes.Stderr))
	}
	hostname := SanitizeHostname(strings.TrimSpace(hostRes.Stdout), spec.hostAddr)

	// The remote backup dir and everything derived from it. remote_dir is
	// validated against config's allowlist (optional leading ~, then
	// [A-Za-z0-9._/-]+), so it is embedded UNQUOTED on purpose: quoting would
	// defeat the remote shell's tilde expansion, so instead the charset is
	// restricted until no shell metacharacter can exist (CWE-78, defense by
	// construction; see config.ValidateRemoteDir — ADR-0010-to-be). The
	// tarball name is built locally from the sanitized hostname, the
	// allowlisted stack name, a timestamp, and the sanitized timezone label
	// (spec.tz — see TarballName), so the file path is inert by
	// construction too. Every OTHER remote argument (stacks dir, listed
	// names) is QuotePOSIX-quoted.
	remoteDir := spec.remoteDir

	if mk, err := r.Run(ctx, "[ -d "+remoteDir+" ] || mkdir -m 700 -p "+remoteDir); err != nil {
		return tarOutcome{}, fmt.Errorf("backup %s: cannot ensure %s exists on the container host: %w", stack, remoteDir, err)
	} else if mk.ExitCode != 0 {
		return tarOutcome{}, fmt.Errorf("backup %s: cannot create %s on the container host (exit %d): %s",
			stack, remoteDir, mk.ExitCode, strings.TrimSpace(mk.Stderr))
	}

	name := TarballName(hostname, stack, now().In(spec.loc), spec.tz)
	file := remoteFilePath(remoteDir, name)

	// Per-minute collision: `[ -f ]` is true when a backup with this name
	// already exists. Refuse loudly instead of silently overwriting (or
	// racing a concurrent backup of the same minute).
	probe, err := r.Run(ctx, "[ -f "+file+" ]")
	if err != nil {
		return tarOutcome{}, fmt.Errorf("backup %s: cannot check for an existing tarball: %w", stack, err)
	}
	if probe.ExitCode == 0 {
		return tarOutcome{}, fmt.Errorf("backup %s: %s already exists: backup already exists for this minute; retry in a minute", stack, name)
	}

	// tar runs inside a subshell with umask 077: the tarball holds plaintext
	// secrets (ADR-0004), and the REMOTE copy must be 0600 in a 0700 dir too
	// — the remote umask is typically 0022, which would leave it 0644 in a
	// 0755 dir (CWE-732). The local pull writes 0600 explicitly; this is the
	// remote half of the same contract. remote_dir is allowlist-validated
	// (safe unquoted per ADR-0010); the -C path is QuotePOSIX'd.
	tarRes, err := r.Run(ctx, "(umask 077; tar czf "+file+" -C "+ssh.QuotePOSIX(spec.stacksDir+"/"+stack)+" .)")
	if err != nil {
		return tarOutcome{}, fmt.Errorf("backup %s: tar failed: %w", stack, err)
	}
	if tarRes.ExitCode != 0 {
		return tarOutcome{}, fmt.Errorf("backup %s: tar failed (exit %d): %s", stack, tarRes.ExitCode, strings.TrimSpace(tarRes.Stderr))
	}

	// Pull through Stream: Run/Result cap stdout at 8 MiB, which would
	// truncate a tarball (Truncated is an error, never partial data), while
	// Stream writes incrementally and never buffers. The local file is
	// created 0600 in a 0700 directory: tarballs contain plaintext secrets
	// from .env (ADR-0004). The local layout is host-major —
	// <localDir>/<hostname>/<stack>/<name> — matching the hostname already
	// embedded in the tarball name (one source, one sanitizer: dir and
	// filename always agree; ADR-0004), so backups from several container
	// hosts aggregate cleanly under one local dir.
	localPath := filepath.Join(spec.localDir, hostname, stack, name)
	if err := os.MkdirAll(filepath.Dir(localPath), 0o700); err != nil {
		return tarOutcome{}, fmt.Errorf("backup %s: cannot create the local backup directory: %w", stack, err)
	}
	lf, err := os.OpenFile(localPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return tarOutcome{}, fmt.Errorf("backup %s: cannot create the local file: %w", stack, err)
	}
	pullRes, pullErr := r.Stream(ctx, "cat "+file, lf)
	closeErr := lf.Close()
	switch {
	case pullErr != nil:
		// Best-effort cleanup of the partial local file; the remote tarball
		// stays untouched (a retry can reuse it, retention will prune it).
		_ = os.Remove(localPath)
		return tarOutcome{}, fmt.Errorf("backup %s: pull of %s failed: %w (partial local file removed; remote tarball left in place)", stack, name, pullErr)
	case pullRes.ExitCode != 0:
		_ = os.Remove(localPath)
		return tarOutcome{}, fmt.Errorf("backup %s: pull of %s failed (exit %d): %s (partial local file removed; remote tarball left in place)",
			stack, name, pullRes.ExitCode, strings.TrimSpace(pullRes.Stderr))
	case closeErr != nil:
		_ = os.Remove(localPath)
		return tarOutcome{}, fmt.Errorf("backup %s: pull of %s failed: closing the local file: %w (partial local file removed; remote tarball left in place)", stack, name, closeErr)
	}

	// Post-pull verification: the bytes on disk must actually be a complete,
	// intact gzip stream, never a truncated or mangled transfer wearing a
	// .tar.gz name — gzip's trailer (CRC32 + ISIZE) is only validated when
	// the stream is read to the end, so a header check alone would accept
	// truncated transfers. Draining to EOF enforces the trailer.
	if err := verifyGzip(localPath); err != nil {
		_ = os.Remove(localPath)
		return tarOutcome{}, fmt.Errorf("backup %s: pulled file is not a valid gzip archive: %v (local file removed; remote tarball left in place)", stack, err)
	}

	// Retention on the container host; failures are warnings, not errors.
	warnings := pruneRemote(ctx, r, hostname, stack, remoteDir, spec.keep)

	// Local retention (ADR-0004, amended 2026-12-08): keep_local > 0 prunes
	// the pulled copies under the host-major local tree the same way the
	// container host's copies are pruned — pure filesystem work, no SSH.
	// keep_local 0 (the default) means UNLIMITED: no local pruning at all,
	// the v0.1.x posture, so pruning only ever happens by explicit opt-in.
	// Failures are warnings here too. Pruning runs BEFORE the summary
	// below, so the summary reports the post-prune state.
	scope := filepath.Join(spec.localDir, hostname, stack)
	if spec.keepLocal > 0 {
		warnings = append(warnings, pruneLocal(scope, hostname, stack, spec.keepLocal)...)
	}

	// Local summary: report how much is on disk after this run (this host's
	// copy of this stack) — post-prune when keep_local opted into pruning.
	n, size, err := localSummary(scope)
	if err != nil {
		warnings = append(warnings, "warning: could not summarize the local backup directory: "+err.Error())
	}

	return tarOutcome{
		name:       name,
		remotePath: file,
		localPath:  localPath,
		summary:    fmt.Sprintf("backup of %s ok: pulled %s; %d tarball(s), %d bytes total locally", stack, name, n, size),
		warnings:   warnings,
	}, nil
}

// joinDetail assembles a Result's Detail: the first line, then each
// non-empty extra line (warnings, advisories) on its own line. Callers print
// Detail verbatim.
func joinDetail(first string, rest ...string) string {
	var d strings.Builder
	d.WriteString(first)
	for _, l := range rest {
		if l != "" {
			d.WriteString("\n" + l)
		}
	}
	return d.String()
}

// verifyGzip checks that path is a COMPLETE, intact gzip stream: after
// gzip.NewReader validates the header, the stream is drained to EOF so the
// trailer's CRC32 and ISIZE are enforced too — a truncated or corrupted
// transfer fails here, not just one with a mangled header (ADR-0010).
// Close is called on every path: on the drain-error path explicitly (before
// returning, mirroring the deferred-close discipline elsewhere in this
// package) and as the function's result otherwise.
func verifyGzip(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	zr, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	if _, err := io.Copy(io.Discard, zr); err != nil {
		_ = zr.Close() // best-effort; the drain error is the one that matters
		return err
	}
	return zr.Close()
}

// localSummary counts the pulled tarballs and their total size in dir (one
// stack's local backup directory).
func localSummary(dir string) (n int, size int64, err error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0, 0, err
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".tar.gz") {
			continue
		}
		fi, err := e.Info()
		if err != nil {
			continue // vanished between listing and stat: skip, don't fail
		}
		n++
		size += fi.Size()
	}
	return n, size, nil
}
