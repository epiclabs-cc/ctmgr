package upgrade

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"github.com/epiclabs-cc/ctmgr/internal/config"
	"github.com/epiclabs-cc/ctmgr/internal/core"
	"github.com/epiclabs-cc/ctmgr/internal/ssh"
)

// ResultState says how an upgrade ended.
type ResultState int

const (
	// StateOK: the stack runs the new tag and was verified (rollback
	// sidecar preserved in Detail, not a failure).
	StateOK ResultState = iota
	// StateError: the upgrade failed; Detail carries the cause and the
	// recovery guidance (including what the remote state actually is).
	StateError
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

// Result is one stack's upgrade outcome (ADR-0005). Detail carries the
// human-readable lines (drift advisory, affected/untouched images, recovery
// guidance) one per line; callers print it verbatim. From/To are the
// configured tag before the upgrade and the requested new tag ("" when the
// flow stopped before reading/writing them). Affected/Untouched are image
// refs that changed / stayed the same, nil when either side of the
// comparison could not be resolved.
type Result struct {
	Stack     string
	From, To  string
	State     ResultState
	Detail    string
	Affected  []string
	Untouched []string
}

// rollbackEnvName is the fixed rollback-sidecar file name inside the stack
// directory: a FULL copy of the pre-upgrade .env, 0600, single generation.
// The dot-name is a constant, not user input — no allowlist needed.
const rollbackEnvName = ".ctmgr-rollback.env"

// stackNameRe is the allowlist for stack names entering this package: a
// stack name ends up inside remote paths (cp, sed, compose -f), so anything
// outside [A-Za-z0-9._-]+ is rejected before any command runs. It mirrors
// backup's rule so both layers agree.
var stackNameRe = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

// imageRefRe is the strict-untrusted gate for `docker compose config
// --images` output lines: a repository path, optional tag, and/or optional
// sha256 digest. Lines that do not match are DISCARDED (never interpolated
// anywhere) with a Detail note, keeping remote output from ever becoming
// command input.
var imageRefRe = regexp.MustCompile(`^[A-Za-z0-9._/-]+(:[A-Za-z0-9._-]+)?(@sha256:[a-f0-9]+)?$`)

// Upgrade upgrades one stack's image tag (ADR-0005, as amended:
// pull-as-verify). It never returns an error — every failure is a Result
// with State StateError and an actionable Detail — and it always leaves the
// remote host in a documented state:
//
//   - The requested newTag is validated (core.ValidateTag) BEFORE any
//     remote command, so a bad tag (colon, space, digest form, ...) changes
//     nothing at all. The same gate applies to the CURRENT tag read from
//     .env: a digest-pinned stack refuses to upgrade loudly.
//   - Before rewriting .env, the file is copied to the rollback sidecar
//     (<stackDir>/.ctmgr-rollback.env, 0600). If the rewrite fails, .env is
//     restored from it (best effort, sidecar kept for a retry).
//   - The pull IS the tag-existence check: if `docker compose pull` fails,
//     .env is restored, the sidecar is removed, and the stack is untouched
//     (old containers still running) — no `up -d` is ever attempted.
//   - If `up -d` or the post-rewrite verification fails after a successful
//     pull, the images are already local, so .env stays at the new tag and
//     the sidecar is KEPT for `ctmgr rollback`.
//
// Drift (running tag ≠ configured tag) is advisory (ADR-0003): it adds a
// Detail note and never blocks the upgrade. cfg must be a config the caller
// loaded (defaults applied).
func Upgrade(ctx context.Context, r ssh.Runner, cfg config.Config, stack, newTag string) Result {
	if cfg.StacksDir == "" {
		return errorResult(stack, "", "", `stacks_dir is empty; set it in the config (e.g. "containers")`)
	}
	if !stackNameRe.MatchString(stack) {
		return errorResult(stack, "", "",
			fmt.Sprintf("invalid stack name %q; stack names may contain only letters, digits, dot, underscore, dash", stack))
	}
	if err := core.ValidateTag(newTag); err != nil {
		return errorResult(stack, "", "", "refusing to upgrade: "+err.Error()+"; nothing was changed")
	}

	stackDir := cfg.StacksDir + "/" + stack
	envPath := stackDir + "/.env"
	sidecar := stackDir + "/" + rollbackEnvName

	file, err := core.ComposeFile(ctx, r, stackDir)
	if err != nil {
		return errorResult(stack, "", "", "locate compose file in "+stackDir+": "+err.Error())
	}
	if file == "" {
		return errorResult(stack, "", "", fmt.Sprintf("no compose.yml or docker-compose.yml in %s; not a stack", stackDir))
	}

	from, configured, err := core.ReadConfiguredTag(ctx, r, stackDir)
	if err != nil {
		return errorResult(stack, "", "", err.Error())
	}
	if !configured {
		return errorResult(stack, "", "",
			fmt.Sprintf("stack has no IMG_TAG; nothing to upgrade (no IMG_TAG assignment found in %s)", envPath))
	}
	// Charset gate on the CURRENT tag too: a .env carrying a full ref or a
	// digest ("sha256:...") cannot be rewritten as IMG_TAG=<tag> meaningfully.
	if err := core.ValidateTag(from); err != nil {
		return errorResult(stack, from, "",
			fmt.Sprintf("the current IMG_TAG %q is not a valid tag (%v); fix the .env manually first", from, err))
	}

	// Drift advisory: informational only, never a blocker (ADR-0003).
	var notes []string
	if sts, serr := core.StackStatuses(ctx, r, cfg, stack); serr != nil {
		notes = append(notes, "advisory: status probe failed ("+serr.Error()+"); continuing")
	} else if len(sts) == 1 {
		switch s := sts[0]; s.State {
		case core.StateDrift, core.StateUnconfigured:
			notes = append(notes, fmt.Sprintf("advisory: stack status is %s (%s); continuing", s.State, s.Detail))
		case core.StateError:
			notes = append(notes, "advisory: status probe failed ("+s.Detail+"); continuing")
		}
	}

	// Pre-rewrite expected images (BEST EFFORT): needed only for
	// affected/untouched reporting. Old compose versions lack `config
	// --images` and a broken compose file will fail the pull below anyway,
	// so a failure here downgrades the report, never the upgrade.
	imagesCmd := core.ComposeCommand(stackDir, file, "config --images")
	oldSet, dropped, oldKnown := resolveImageSet(ctx, r, imagesCmd)
	if !oldKnown {
		notes = append(notes, "could not resolve image set; affected/untouched reporting unavailable")
	} else if dropped > 0 {
		notes = append(notes, fmt.Sprintf("discarded %d line(s) of config --images output that are not image refs", dropped))
	}

	// Rollback sidecar: full .env copy at a fixed name, 0600. Failure aborts
	// loudly BEFORE the .env is touched — no snapshot, no edit.
	snapCmd := fmt.Sprintf("cp %s %s && chmod 600 %s",
		ssh.QuotePOSIX(envPath), ssh.QuotePOSIX(sidecar), ssh.QuotePOSIX(sidecar))
	res, err := r.Run(ctx, snapCmd)
	if err != nil || res.Truncated || res.ExitCode != 0 {
		return errorResult(stack, from, newTag,
			"could not snapshot "+envPath+" to "+sidecar+" before editing; .env was NOT modified; fix the remote error and retry"+stderrTail(res, err))
	}

	// Rewrite IMG_TAG. On failure, best-effort restore from the sidecar —
	// which is KEPT so a retry can re-snapshot (or rollback from) it.
	if err := core.SetConfiguredTag(ctx, r, stackDir, "IMG_TAG", newTag); err != nil {
		restoreCmd := "cp " + ssh.QuotePOSIX(sidecar) + " " + ssh.QuotePOSIX(envPath)
		rres, rerr := r.Run(ctx, restoreCmd)
		line := err.Error()
		switch {
		case rerr != nil || rres.Truncated || rres.ExitCode != 0:
			line += "\nWARNING: restoring .env from the sidecar failed too; inspect the remote files before retrying" + stderrTail(rres, rerr)
		default:
			line += fmt.Sprintf("\n.env restored to %s from the rollback sidecar (which is kept for the retry)", from)
		}
		return errorResult(stack, from, "", line)
	}

	// Pull-as-verify: the pull is the tag-existence check. On failure the
	// stack is untouched; .env is restored and the sidecar removed.
	pullCmd := core.ComposeCommand(stackDir, file, "pull")
	res, err = r.Run(ctx, pullCmd)
	if err != nil || res.Truncated || res.ExitCode != 0 {
		detail := fmt.Sprintf("tag %s is not pullable — .env restored to %s, sidecar removed; stack untouched (old containers still running)", newTag, from)
		detail += restoreAndCleanup(ctx, r, sidecar, envPath)
		detail += stderrTail(res, err)
		return errorResult(stack, from, newTag, detail)
	}

	// Deploy. From here the images are local, so the sidecar is kept and
	// .env stays at the new tag: the state is recoverable via rollback.
	upCmd := core.ComposeCommand(stackDir, file, "up -d")
	res, err = r.Run(ctx, upCmd)
	if err != nil || res.Truncated || res.ExitCode != 0 {
		return errorResult(stack, from, newTag,
			fmt.Sprintf("deploy failed after successful pull; images are local; .env left at %s; run 'ctmgr rollback %s' or fix and re-run", newTag, stack)+
				stderrTail(res, err)+"\nrollback sidecar kept at "+sidecar)
	}

	// Verify: the post-rewrite image set must be a subset of what compose
	// reports running. If config --images fails post-rewrite, fall back to
	// the M2 suffix heuristic (some running image ends in ":<newTag>").
	newSet, dropped, newKnown := resolveImageSet(ctx, r, imagesCmd)
	if newKnown && dropped > 0 {
		notes = append(notes, fmt.Sprintf("discarded %d line(s) of config --images output that are not image refs", dropped))
	}
	imgs, imgsErr := core.RunningImages(ctx, r, stackDir, file)
	if imgsErr != nil {
		return verificationFailed(stack, from, newTag, sidecar, "could not probe running images: "+imgsErr.Error())
	}

	if !newKnown {
		notes = append(notes, "could not resolve the post-upgrade image set; verification used the running-image tag heuristic; affected/untouched reporting unavailable")
		found := false
		for _, si := range imgs {
			if strings.HasSuffix(si.Image, ":"+newTag) {
				found = true
				break
			}
		}
		if !found {
			return verificationFailed(stack, from, newTag, sidecar,
				fmt.Sprintf("no running image ends in :%s", newTag))
		}
		return okResult(stack, from, newTag, sidecar, notes, false, nil, nil)
	}

	running := make(map[string]bool, len(imgs))
	for _, si := range imgs {
		running[si.Image] = true
	}
	var affected, untouched, missing []string
	oldMap := make(map[string]bool, len(oldSet))
	for _, ref := range oldSet {
		oldMap[ref] = true
	}
	for _, ref := range newSet {
		if !running[ref] {
			missing = append(missing, ref)
			continue
		}
		if oldMap[ref] {
			untouched = append(untouched, ref)
		} else {
			affected = append(affected, ref)
		}
	}
	if len(missing) > 0 {
		return verificationFailed(stack, from, newTag, sidecar,
			"image(s) in the compose file but not running: "+strings.Join(missing, ", "))
	}
	// Affected/untouched are only meaningful when BOTH image sets resolved;
	// with an unknown old set the buckets above are garbage, so report
	// nothing (nil) and let the pre-rewrite note explain why.
	reportSets := oldKnown
	if !oldKnown {
		affected, untouched = nil, nil
	}
	return okResult(stack, from, newTag, sidecar, notes, reportSets, affected, untouched)
}

// resolveImageSet runs a `docker compose config --images` command and parses
// its stdout into image refs (strict-untrusted: every line must match
// imageRefRe; non-matching lines are counted as dropped, never used). ok is
// false when the command itself fails (transport, non-zero exit,
// truncation) — the caller then downgrades affected/untouched reporting
// rather than aborting. A successful run with no images yields an empty,
// non-nil set.
func resolveImageSet(ctx context.Context, r ssh.Runner, cmd string) (set []string, dropped int, ok bool) {
	res, err := r.Run(ctx, cmd)
	if err != nil || res.Truncated || res.ExitCode != 0 {
		return nil, 0, false
	}
	set = make([]string, 0)
	for _, line := range strings.Split(res.Stdout, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if imageRefRe.MatchString(line) {
			set = append(set, line)
		} else {
			dropped++
		}
	}
	return set, dropped, true
}

// restoreAndCleanup runs the pull-failure restore (cp sidecar → .env) and
// sidecar removal, reporting any cleanup failure in the returned lines. It
// is best effort: the primary error is already loud, these lines only
// escalate if the undo itself failed.
func restoreAndCleanup(ctx context.Context, r ssh.Runner, sidecar, envPath string) string {
	var lines []string
	restoreCmd := "cp " + ssh.QuotePOSIX(sidecar) + " " + ssh.QuotePOSIX(envPath)
	if res, err := r.Run(ctx, restoreCmd); err != nil || res.Truncated || res.ExitCode != 0 {
		lines = append(lines, "WARNING: restoring .env from the sidecar FAILED; inspect the remote files before retrying"+stderrTail(res, err))
	}
	if res, err := r.Run(ctx, "rm -f "+ssh.QuotePOSIX(sidecar)); err != nil || res.Truncated || res.ExitCode != 0 {
		lines = append(lines, "WARNING: removing the rollback sidecar FAILED; remove it manually once .env is confirmed restored"+stderrTail(res, err))
	}
	if len(lines) == 0 {
		return ""
	}
	return "\n" + strings.Join(lines, "\n")
}

// verificationFailed builds the post-deploy verification error: images are
// already local, so the sidecar is kept and .env stays at the new tag.
func verificationFailed(stack, from, to, sidecar, cause string) Result {
	return errorResult(stack, from, to,
		fmt.Sprintf("verification failed — stack may be running mixed versions; recovery: 'ctmgr rollback %s' (the pre-upgrade .env is preserved) or 'ctmgr backup %s' first", stack, stack)+
			"\ncause: "+cause+
			"\nrollback sidecar kept at "+sidecar)
}

// okResult assembles the success Detail: notes first (advisory, best-effort
// downgrades), then the summary, the affected/untouched report (only when
// both image sets resolved), and the sidecar notice.
func okResult(stack, from, to, sidecar string, notes []string, reportSets bool, affected, untouched []string) Result {
	lines := notes
	lines = append(lines, fmt.Sprintf("upgraded %s: %s → %s", stack, from, to))
	if reportSets {
		lines = append(lines, renderSet("affected images", affected), renderSet("untouched images", untouched))
	}
	lines = append(lines, "rollback sidecar kept at "+sidecar+" (overwritten by the next upgrade)")
	return Result{
		Stack:     stack,
		From:      from,
		To:        to,
		State:     StateOK,
		Detail:    strings.Join(lines, "\n"),
		Affected:  affected,
		Untouched: untouched,
	}
}

// renderSet renders one image-ref set for Detail: the joined refs, or
// "none" for an empty set.
func renderSet(label string, refs []string) string {
	if len(refs) == 0 {
		return label + ": none"
	}
	return label + ": " + strings.Join(refs, ", ")
}

// errorResult builds a StateError Result with the given Detail lines.
func errorResult(stack, from, to, detail string) Result {
	return Result{Stack: stack, From: from, To: to, State: StateError, Detail: detail}
}

// stderrTail renders a remote failure's cause for appending to a Detail:
// the transport error, or the exit code with the remote's stderr. Empty
// when the command succeeded.
func stderrTail(res ssh.Result, err error) string {
	switch {
	case err != nil:
		return "\nremote error: " + err.Error()
	case res.Truncated:
		return "\n(remote output truncated)"
	case res.ExitCode != 0:
		if s := strings.TrimSpace(res.Stderr); s != "" {
			return fmt.Sprintf("\n(exit code %d: %s)", res.ExitCode, s)
		}
		return fmt.Sprintf("\n(exit code %d)", res.ExitCode)
	}
	return ""
}
