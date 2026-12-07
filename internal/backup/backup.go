package backup

import (
	"compress/gzip"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/epiclabs-cc/ctmgr/internal/config"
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
	// StateStackDown is reserved for the stop-tar-start mode: a stack left
	// down after a failed restart must never be silent (ADR-0004). It is
	// introduced together with that mode.
)

// String renders the state for human output.
func (s ResultState) String() string {
	switch s {
	case StateOK:
		return "ok"
	case StateError:
		return "error"
	default:
		return fmt.Sprintf("ResultState(%d)", int(s))
	}
}

// Result is one stack's backup outcome. Detail carries the human-readable
// summary line (tarball name, local count and size) plus any best-effort
// warnings (e.g. retention failures), one per line; callers print it
// verbatim.
type Result struct {
	Stack  string
	State  ResultState
	Detail string
}

// stackNameRe is the allowlist for stack names entering this package: a
// stack name ends up inside remote paths (the tar -C directory) and inside
// the tarball file name, which is embedded unquoted, so anything outside
// [A-Za-z0-9._-]+ is rejected up front. It mirrors config's stacks-map-key
// rule so both layers agree.
var stackNameRe = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

// Run backs up one stack (ADR-0004). Only the live-tar mode is implemented
// so far: tar the stack directory on the container host (while it keeps
// running), pull the tarball through Stream, verify the gzip header, then
// enforce remote retention. stop-start is accepted by the config schema but
// not wired yet — it errors loudly rather than silently live-tarring a
// database stack.
//
// cfg must be a config the caller loaded (defaults applied); stack names a
// stack discovered under stacks_dir, and hostname output from the host are
// untrusted and sanitized/parsed locally — remote-derived output is never
// re-interpolated into commands unquoted (see pruneRemote) or unsanitized
// (see SanitizeHostname).
func Run(ctx context.Context, r ssh.Runner, cfg config.Config, stack string) (Result, error) {
	res := Result{Stack: stack, State: StateError}

	if !stackNameRe.MatchString(stack) {
		return res, fmt.Errorf("backup %q: invalid stack name; stack names may contain only letters, digits, dot, underscore, dash", stack)
	}
	b := cfg.EffectiveBackup(stack)

	// Defense in depth: config.Load validates remote_dir, but this package
	// must not rely on its caller having loaded the config through Load.
	if err := config.ValidateRemoteDir(b.RemoteDir); err != nil {
		return res, fmt.Errorf("backup %s: %w", stack, err)
	}
	loc, err := resolveLocation(b.Timezone)
	if err != nil {
		return res, fmt.Errorf("backup %s: %w", stack, err)
	}
	// The local dir is expanded here (not trusted to have been expanded):
	// Load expands the top-level dir, and a per-stack dir override can carry
	// a raw ~ through EffectiveBackup.
	localDir, err := config.ExpandPath(b.Dir)
	if err != nil {
		return res, fmt.Errorf("backup %s: local backup dir: %w", stack, err)
	}
	if b.KeepRemote < 0 {
		return res, fmt.Errorf("backup %s: keep_remote %d is negative; backups to keep must be 0 or more", stack, b.KeepRemote)
	}
	if cfg.StacksDir == "" {
		return res, fmt.Errorf("backup %s: stacks_dir is empty; set it in the config (e.g. \"containers\")", stack)
	}

	// Remote hostname — untrusted output, sanitized before it reaches a
	// name; the (already sanitized) address is the fallback.
	hostRes, err := r.Run(ctx, "uname -n")
	switch {
	case err != nil:
		return res, fmt.Errorf("backup %s: cannot read the container host's hostname: %w", stack, err)
	case hostRes.Truncated:
		return res, fmt.Errorf("backup %s: hostname output was truncated", stack)
	case hostRes.ExitCode != 0:
		return res, fmt.Errorf("backup %s: uname -n failed (exit %d): %s", stack, hostRes.ExitCode, strings.TrimSpace(hostRes.Stderr))
	}
	hostname := SanitizeHostname(strings.TrimSpace(hostRes.Stdout), cfg.Host.Address)

	// The remote backup dir and everything derived from it. remote_dir is
	// validated against config's allowlist (optional leading ~, then
	// [A-Za-z0-9._/-]+), so it is embedded UNQUOTED on purpose: quoting would
	// defeat the remote shell's tilde expansion, so instead the charset is
	// restricted until no shell metacharacter can exist (CWE-78, defense by
	// construction; see config.ValidateRemoteDir — ADR-0010-to-be). The
	// tarball name is built locally from the sanitized hostname, the
	// allowlisted stack name, and a timestamp, so the file path is inert by
	// construction too. Every OTHER remote argument (stacks dir, listed
	// names) is QuotePOSIX-quoted.
	remoteDir := b.RemoteDir

	if mk, err := r.Run(ctx, "[ -d "+remoteDir+" ] || mkdir -p "+remoteDir); err != nil {
		return res, fmt.Errorf("backup %s: cannot ensure %s exists on the container host: %w", stack, remoteDir, err)
	} else if mk.ExitCode != 0 {
		return res, fmt.Errorf("backup %s: cannot create %s on the container host (exit %d): %s",
			stack, remoteDir, mk.ExitCode, strings.TrimSpace(mk.Stderr))
	}

	name := TarballName(hostname, stack, now().In(loc))
	file := remoteDir + "/" + name

	// Per-minute collision: `[ -f ]` is true when a backup with this name
	// already exists. Refuse loudly instead of silently overwriting (or
	// racing a concurrent backup of the same minute).
	probe, err := r.Run(ctx, "[ -f "+file+" ]")
	if err != nil {
		return res, fmt.Errorf("backup %s: cannot check for an existing tarball: %w", stack, err)
	}
	if probe.ExitCode == 0 {
		return res, fmt.Errorf("backup %s: %s already exists: backup already exists for this minute; retry in a minute", stack, name)
	}

	tarRes, err := r.Run(ctx, "tar czf "+file+" -C "+ssh.QuotePOSIX(cfg.StacksDir+"/"+stack)+" .")
	if err != nil {
		return res, fmt.Errorf("backup %s: tar failed: %w", stack, err)
	}
	if tarRes.ExitCode != 0 {
		return res, fmt.Errorf("backup %s: tar failed (exit %d): %s", stack, tarRes.ExitCode, strings.TrimSpace(tarRes.Stderr))
	}

	// Pull through Stream: Run/Result cap stdout at 8 MiB, which would
	// truncate a tarball (Truncated is an error, never partial data), while
	// Stream writes incrementally and never buffers. The local file is
	// created 0600 in a 0700 directory: tarballs contain plaintext secrets
	// from .env (ADR-0004).
	localPath := filepath.Join(localDir, stack, name)
	if err := os.MkdirAll(filepath.Dir(localPath), 0o700); err != nil {
		return res, fmt.Errorf("backup %s: cannot create the local backup directory: %w", stack, err)
	}
	lf, err := os.OpenFile(localPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return res, fmt.Errorf("backup %s: cannot create the local file: %w", stack, err)
	}
	pullRes, pullErr := r.Stream(ctx, "cat "+file, lf)
	closeErr := lf.Close()
	switch {
	case pullErr != nil:
		// Best-effort cleanup of the partial local file; the remote tarball
		// stays untouched (a retry can reuse it, retention will prune it).
		_ = os.Remove(localPath)
		return res, fmt.Errorf("backup %s: pull of %s failed: %w (partial local file removed; remote tarball left in place)", stack, name, pullErr)
	case pullRes.ExitCode != 0:
		_ = os.Remove(localPath)
		return res, fmt.Errorf("backup %s: pull of %s failed (exit %d): %s (partial local file removed; remote tarball left in place)",
			stack, name, pullRes.ExitCode, strings.TrimSpace(pullRes.Stderr))
	case closeErr != nil:
		_ = os.Remove(localPath)
		return res, fmt.Errorf("backup %s: pull of %s failed: closing the local file: %w (partial local file removed; remote tarball left in place)", stack, name, closeErr)
	}

	// Post-pull verification: the bytes on disk must actually be a gzip
	// stream, never a truncated or mangled transfer wearing a .tar.gz name.
	if err := verifyGzipHeader(localPath); err != nil {
		_ = os.Remove(localPath)
		return res, fmt.Errorf("backup %s: pulled file is not a valid gzip archive: %v (local file removed; remote tarball left in place)", stack, err)
	}

	// Retention on the container host; failures are warnings, not errors.
	warnings := pruneRemote(ctx, r, hostname, stack, remoteDir, b.KeepRemote)

	// Local summary: ctmgr keeps everything it pulls (ADR-0004), so report
	// how much is on disk after this run.
	n, size, err := localSummary(filepath.Join(localDir, stack))
	if err != nil {
		warnings = append(warnings, "warning: could not summarize the local backup directory: "+err.Error())
	}

	var d strings.Builder
	fmt.Fprintf(&d, "backup of %s ok: pulled %s; %d tarball(s), %d bytes total locally", stack, name, n, size)
	for _, w := range warnings {
		d.WriteString("\n" + w)
	}
	res.Detail = d.String()
	res.State = StateOK
	return res, nil
}

// verifyGzipHeader checks that path opens as a gzip stream: gzip.NewReader
// reads and validates the header. A successful header pass is the
// cheap-but-real post-transfer check the live-tar flow relies on.
func verifyGzipHeader(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	zr, err := gzip.NewReader(f)
	if err != nil {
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
