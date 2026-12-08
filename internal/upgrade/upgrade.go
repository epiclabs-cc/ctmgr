package upgrade

import (
	"context"
	"fmt"
	"regexp"
	"sort"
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
// guidance) one per line; callers print it verbatim. From/To render the
// per-variable change ("" when the flow stopped before reading/writing
// them): a single-var upgrade (including the bare-tag compat form) shows
// the bare tag ("1.2.3" → "1.3.0", unchanged from v0.1.x); a multi-var
// upgrade shows "VAR=tag" pairs in sorted-variable order — the same order
// the edits run in — comma-separated ("IMG_TAG_DB=16.4, IMG_TAG=1.2.3" →
// "IMG_TAG_DB=16.5, IMG_TAG=1.3.0"). Affected/Untouched are image refs that
// changed / stayed the same, nil when either side of the comparison could
// not be resolved.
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

// Upgrade upgrades one stack's IMG_TAG (ADR-0005, as amended: pull-as-verify).
// It is the single-var compat entry — the v0.1.x behavior and CLI unchanged —
// and delegates to UpgradeVars with the IMG_TAG variable. See UpgradeVars for
// the full flow contract.
func Upgrade(ctx context.Context, r ssh.Runner, cfg config.Config, stack, newTag string) Result {
	return UpgradeVars(ctx, r, cfg, stack, map[string]string{"IMG_TAG": newTag})
}

// UpgradeVars upgrades one or more of the stack's configured .env variables
// to new tags (the ADR-0005 amended follow-up). The flow is the single-var
// flow, generalized all-or-nothing:
//
//   - EVERY requested variable is preflighted (name charset via
//     core.ValidateVarName, the IMG_TAG* naming convention via
//     core.IsTagVar, tag charset via core.ValidateTag) BEFORE any
//     remote command, so a bad variable name or tag changes nothing at all.
//     A variable outside the IMG_TAG* convention (an image NAME like
//     IMG_NAME_DB) is refused with an actionable error — only IMG_TAG /
//     IMG_TAG_<SUFFIX> variables are ctmgr-managed; the bare-tag compat
//     form (IMG_TAG) is unaffected.
//     The same gates apply to the CURRENT value of each variable read from
//     .env: a digest-pinned stack refuses to upgrade loudly. Every requested
//     variable must be configured in .env — a missing one is a loud
//     "nothing to upgrade" error, not a silent append.
//   - The drift advisory, the pre-rewrite image set, and the rollback
//     sidecar snapshot are UNCHANGED from the single-var flow: one status
//     probe, one image-set resolution, ONE full .env snapshot before the
//     FIRST edit.
//   - The edits run in deterministic (sorted-variable) order, one
//     core.SetConfiguredTag per variable. ANY edit failure restores .env
//     from the sidecar (a full-file copy, so every variable is undone at
//     once) and aborts loudly — a half-edited .env must never survive.
//   - Pull-as-verify, `up -d`, and the deploy/verify core are unchanged. The
//     `config --images` expected-set check resolves ALL interpolations, so
//     multi-var verification needs no new machinery.
//
// Rollback needs no changes either: `ctmgr rollback` restores the sidecar
// with one cp, which restores every variable at once.
//
// It never returns an error — every failure is a Result with State StateError
// and an actionable Detail — and it always leaves the remote host in a
// documented state:
//
//   - A failed pull restores .env from the sidecar, removes the sidecar, and
//     leaves the stack untouched (old containers still running) — no `up -d`
//     is ever attempted.
//   - If `up -d` or the post-rewrite verification fails after a successful
//     pull, the images are already local, so .env stays at the new values
//     and the sidecar is KEPT for `ctmgr rollback`.
//
// Drift (running tag ≠ configured tag) is advisory (ADR-0003): it adds a
// Detail note and never blocks the upgrade. cfg must be a config the caller
// loaded (defaults applied).
func UpgradeVars(ctx context.Context, r ssh.Runner, cfg config.Config, stack string, vars map[string]string) Result {
	if cfg.StacksDir == "" {
		return errorResult(stack, "", "", `stacks_dir is empty; set it in the config (e.g. "containers")`)
	}
	if !stackNameRe.MatchString(stack) || stack == "." || stack == ".." {
		return errorResult(stack, "", "",
			fmt.Sprintf("invalid stack name %q; stack names may contain only letters, digits, dot, underscore, dash", stack))
	}
	if len(vars) == 0 {
		return errorResult(stack, "", "", "refusing to upgrade: no variables requested; nothing was changed")
	}

	// Sorted variable names: the preflight, the current-value gates, and the
	// edit sequence all iterate in this one deterministic order.
	names := make([]string, 0, len(vars))
	for name := range vars {
		names = append(names, name)
	}
	sort.Strings(names)

	// Preflight per variable, BEFORE any remote command: name charset, then
	// the IMG_TAG* naming convention, then tag charset. Zero commands on
	// any failure. The convention gate is what keeps `upgrade web
	// IMG_NAME_DB=postgres` from rewriting an image-NAME variable (which
	// the status layer would then report as permanent false drift): only
	// IMG_TAG / IMG_TAG_<SUFFIX> variables are ctmgr-managed.
	for _, name := range names {
		if err := core.ValidateVarName(name); err != nil {
			return errorResult(stack, "", "", "refusing to upgrade: "+err.Error()+"; nothing was changed")
		}
		if !core.IsTagVar(name) {
			return errorResult(stack, "", "",
				fmt.Sprintf("refusing to upgrade: variable %q is not a ctmgr-managed tag variable (naming convention: IMG_TAG or IMG_TAG_<SOMETHING>); nothing was changed", name))
		}
		if err := core.ValidateTag(vars[name]); err != nil {
			return errorResult(stack, "", "", "refusing to upgrade: "+err.Error()+"; nothing was changed")
		}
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

	// One cat parses every requested variable's current value.
	current, err := core.ReadConfiguredVars(ctx, r, stackDir, names)
	if err != nil {
		return errorResult(stack, "", "", err.Error())
	}
	for _, name := range names {
		if _, ok := current[name]; !ok {
			return errorResult(stack, "", "",
				fmt.Sprintf("stack has no %s; nothing to upgrade (no %s assignment found in %s)", name, name, envPath))
		}
	}
	// Charset gate on every CURRENT value too: a .env carrying a full ref or
	// a digest ("sha256:...") cannot be rewritten as <var>=<tag> meaningfully.
	for _, name := range names {
		if err := core.ValidateTag(current[name]); err != nil {
			return errorResult(stack, renderChange(names, current), "",
				fmt.Sprintf("the current %s %q is not a valid tag (%v); fix the .env manually first", name, current[name], err))
		}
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

	// Rollback sidecar: full .env copy at a fixed name, 0600 — taken ONCE
	// before the FIRST edit, whatever the variable count. Failure aborts
	// loudly BEFORE the .env is touched — no snapshot, no edit. The umask
	// guards the create window: cp on a NEW destination applies the source
	// mode & ~umask, so without it a 0644 .env would briefly exist as a
	// world-readable 0644 sidecar (it holds the same secrets). The chmod
	// stays for the other branch: cp preserves an EXISTING destination's
	// mode, and a leftover sidecar from a previous run could be wider.
	snapCmd := fmt.Sprintf("(umask 077; cp %s %s) && chmod 600 %s",
		ssh.QuotePOSIX(envPath), ssh.QuotePOSIX(sidecar), ssh.QuotePOSIX(sidecar))
	res, err := r.Run(ctx, snapCmd)
	if err != nil || res.Truncated || res.ExitCode != 0 {
		return errorResult(stack, renderChange(names, current), renderChange(names, vars),
			"could not snapshot "+envPath+" to "+sidecar+" before editing; .env was NOT modified; fix the remote error and retry"+stderrTail(res, err))
	}

	// Rewrite each variable in sorted order. On ANY failure, restore .env
	// from the sidecar — which is KEPT so a retry can re-snapshot (or
	// rollback from) it. The cp restores the FULL pre-upgrade file, so a
	// half-edited .env never survives.
	fromRendering := renderChange(names, current)
	for _, name := range names {
		if err := core.SetConfiguredTag(ctx, r, stackDir, name, vars[name]); err != nil {
			restoreCmd := "cp " + ssh.QuotePOSIX(sidecar) + " " + ssh.QuotePOSIX(envPath)
			rres, rerr := r.Run(ctx, restoreCmd)
			line := err.Error()
			switch {
			case rerr != nil || rres.Truncated || rres.ExitCode != 0:
				line += "\nWARNING: restoring .env from the sidecar failed too; inspect the remote files before retrying" + stderrTail(rres, rerr)
			default:
				line += fmt.Sprintf("\n.env restored to %s from the rollback sidecar (which is kept for the retry)", fromRendering)
			}
			return errorResult(stack, fromRendering, "", line)
		}
	}

	// The shared deploy/verify core: pull → up -d → verify. The .env and
	// sidecar handling around it stays here (callers own those).
	tags := make([]string, 0, len(names))
	for _, name := range names {
		tags = append(tags, vars[name])
	}
	out := deployAndVerify(ctx, r, stackDir, file, tags)
	toRendering := renderChange(names, vars)
	switch out.Stage {
	case stagePull:
		// Pull-as-verify: the pull is the tag-existence check. On failure
		// the stack is untouched; .env is restored and the sidecar removed.
		var detail string
		if len(names) == 1 {
			// Single-var compat wording (the v0.1.x Detail, unchanged).
			detail = fmt.Sprintf("tag %s is not pullable — .env restored to %s, sidecar removed; stack untouched (old containers still running)",
				vars[names[0]], fromRendering)
		} else {
			detail = fmt.Sprintf("pull failed — .env restored to %s, sidecar removed; stack untouched (old containers still running)", fromRendering)
		}
		detail += restoreAndCleanup(ctx, r, sidecar, envPath)
		detail += stderrTail(out.PullRes, out.PullErr)
		return errorResult(stack, fromRendering, toRendering, detail)
	case stageUp:
		// Deploy. From here the images are local, so the sidecar is kept and
		// .env stays at the new values: the state is recoverable via rollback.
		return errorResult(stack, fromRendering, toRendering,
			fmt.Sprintf("deploy failed after successful pull; images are local; .env left at %s; run 'ctmgr rollback %s' or fix and re-run", toRendering, stack)+
				stderrTail(out.UpRes, out.UpErr)+"\nrollback sidecar kept at "+sidecar)
	case stageVerify:
		return verificationFailed(stack, fromRendering, toRendering, sidecar, out.Cause)
	}

	// Success. Post-rewrite reporting notes, in the same conditions the
	// pre-refactor flow used.
	if out.FallbackUsed {
		notes = append(notes, "could not resolve the post-upgrade image set; verification used the running-image tag heuristic; affected/untouched reporting unavailable")
	} else if out.Dropped > 0 {
		notes = append(notes, fmt.Sprintf("discarded %d line(s) of config --images output that are not image refs", out.Dropped))
	}

	oldMap := make(map[string]bool, len(oldSet))
	for _, ref := range oldSet {
		oldMap[ref] = true
	}
	var affected, untouched []string
	for _, ref := range out.NewSet {
		if oldMap[ref] {
			untouched = append(untouched, ref)
		} else {
			affected = append(affected, ref)
		}
	}
	// Affected/untouched are only meaningful when BOTH image sets resolved;
	// with an unknown old set (or a heuristic verification) the buckets
	// above are garbage, so report nothing (nil) and let the notes explain
	// why.
	reportSets := oldKnown && out.NewKnown
	if !reportSets {
		affected, untouched = nil, nil
	}
	return okResult(stack, fromRendering, toRendering, sidecar, notes, reportSets, affected, untouched)
}

// renderChange renders a From/To field for the requested variables: one
// variable → the bare value (the v0.1.x single-var compat form); several →
// "VAR=value" pairs in the given (sorted) order, comma-separated — the same
// order the edits run in.
func renderChange(names []string, values map[string]string) string {
	if len(names) == 1 {
		return values[names[0]]
	}
	parts := make([]string, 0, len(names))
	for _, name := range names {
		parts = append(parts, name+"="+values[name])
	}
	return strings.Join(parts, ", ")
}

// Rollback restores the stack's .env from the rollback sidecar written by
// the last Upgrade, then re-deploys via the shared deploy/verify core. On
// success the sidecar is consumed (removed); on ANY failure it is kept so
// the rollback can be re-attempted.
//
// Rollback's tags never enter a remote command: the restore is a file copy
// (cp sidecar .env), so no charset gate applies to them — From and To are
// parsed out of the .env files for display only, and may be full image refs
// or digest-pinned values without any validation. It never returns an
// error — every failure is a Result with State StateError and an actionable
// Detail — and on every failure path the sidecar survives at its fixed
// path so 'ctmgr rollback <stack>' can be re-run.
func Rollback(ctx context.Context, r ssh.Runner, cfg config.Config, stack string) Result {
	if cfg.StacksDir == "" {
		return errorResult(stack, "", "", `stacks_dir is empty; set it in the config (e.g. "containers")`)
	}
	if !stackNameRe.MatchString(stack) || stack == "." || stack == ".." {
		return errorResult(stack, "", "",
			fmt.Sprintf("invalid stack name %q; stack names may contain only letters, digits, dot, underscore, dash", stack))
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

	// Sidecar existence gate: without it there is nothing to restore, and
	// NOTHING else runs. A transport failure here is reported like a missing
	// sidecar (nothing was changed either way), with the cause attached.
	sidecarProbe := "[ -f " + ssh.QuotePOSIX(sidecar) + " ]"
	res, err := r.Run(ctx, sidecarProbe)
	if err != nil || res.Truncated {
		return errorResult(stack, "", "",
			fmt.Sprintf("no rollback point for %s: checking %s failed%s; only the most recent upgrade is restorable",
				stack, sidecar, stderrTail(res, err)))
	}
	if res.ExitCode != 0 {
		return errorResult(stack, "", "",
			fmt.Sprintf("no rollback point for %s (%s does not exist); only the most recent upgrade is restorable", stack, sidecar))
	}

	// From is display only: no charset gate — the sidecar restore is a file
	// copy, so whatever the old .env held (digest, full ref) is legal here.
	from, configured, err := core.ReadConfiguredTag(ctx, r, stackDir)
	if err != nil {
		return errorResult(stack, "", "", err.Error())
	}
	var notes []string
	if !configured {
		notes = append(notes, fmt.Sprintf("current %s has no IMG_TAG; the pre-rollback tag is unknown", envPath))
	}

	// Restore: the whole point of the flow. On failure .env may be
	// untouched or partially written — either way the sidecar is kept.
	res, err = r.Run(ctx, "cp "+ssh.QuotePOSIX(sidecar)+" "+ssh.QuotePOSIX(envPath))
	if err != nil || res.Truncated || res.ExitCode != 0 {
		return errorResult(stack, from, "",
			fmt.Sprintf("could not restore .env from the sidecar; inspect the remote files before retrying; sidecar kept at %s", sidecar)+stderrTail(res, err))
	}

	// To is display only, like From.
	to, toConfigured, err := core.ReadConfiguredTag(ctx, r, stackDir)
	if err != nil {
		return errorResult(stack, from, "", err.Error()+"\nsidecar kept at "+sidecar)
	}
	if !toConfigured {
		return errorResult(stack, from, "", "restored .env has no IMG_TAG; sidecar kept at "+sidecar)
	}

	// The shared deploy/verify core with the restored tag as the fallback
	// heuristic's needle. Every failure below keeps the sidecar so the
	// rollback can be re-attempted (the layers were pulled during the
	// upgrade, so a pull failure here should be rare).
	out := deployAndVerify(ctx, r, stackDir, file, []string{to})
	switch out.Stage {
	case stagePull:
		return errorResult(stack, from, to,
			fmt.Sprintf("rollback pull failed; .env restored to %s; sidecar kept — re-run 'ctmgr rollback %s'", to, stack)+
				stderrTail(out.PullRes, out.PullErr)+
				"\nsidecar kept at "+sidecar)
	case stageUp:
		return errorResult(stack, from, to,
			fmt.Sprintf("rollback deploy failed; .env is at %s; sidecar kept — re-run 'ctmgr rollback %s'", to, stack)+
				stderrTail(out.UpRes, out.UpErr)+
				"\nsidecar kept at "+sidecar)
	case stageVerify:
		return errorResult(stack, from, to,
			fmt.Sprintf("rollback not verified — stack state uncertain; sidecar kept; re-run 'ctmgr rollback %s'", stack)+
				"\ncause: "+out.Cause+
				"\nsidecar kept at "+sidecar)
	}

	// Success: consume the sidecar. A failed rm cannot undo the verified
	// rollback, so it downgrades to a warning instead of a failure.
	if res, err := r.Run(ctx, "rm -f "+ssh.QuotePOSIX(sidecar)); err != nil || res.Truncated || res.ExitCode != 0 {
		notes = append(notes, "WARNING: removing the rollback sidecar FAILED; remove it manually — the rollback itself succeeded and was verified"+stderrTail(res, err))
	}
	if out.FallbackUsed {
		notes = append(notes, "verification used the running-image tag heuristic (config --images unavailable)")
	}
	notes = append(notes, fmt.Sprintf("rolled back %s: %s → %s", stack, from, to))
	return Result{
		Stack:  stack,
		From:   from,
		To:     to,
		State:  StateOK,
		Detail: strings.Join(notes, "\n"),
	}
}

// deployStage identifies where deployAndVerify stopped. Order matters:
// each stage implies the previous ones succeeded.
type deployStage int

const (
	stageOK deployStage = iota
	stagePull
	stageUp
	stageVerify
)

// deployOutcome reports what deployAndVerify did and where it stopped.
// Stage is stageOK when pull, up, and verification all succeeded; otherwise
// it names the failing stage. PullRes/PullErr and UpRes/UpErr carry the raw
// remote result of the failed pull/up so callers can render the remote's
// own cause (stderrTail); Cause is the verification failure cause ("" unless
// Stage is stageVerify). NewSet/NewKnown/Dropped expose the post-deploy
// `config --images` parse so Upgrade can build its affected/untouched
// report (Rollback ignores them).
type deployOutcome struct {
	Stage        deployStage
	FallbackUsed bool // verification used the running-image tag heuristic
	NewSet       []string
	NewKnown     bool
	Dropped      int
	Cause        string
	PullRes      ssh.Result
	PullErr      error
	UpRes        ssh.Result
	UpErr        error
}

// deployAndVerify is the shared deploy/verify core of Upgrade and Rollback:
// `docker compose pull`, then `docker compose up -d`, then the post-deploy
// verification — the stack's `config --images` set must be a superset of
// what compose reports running (core.RunningImages); when `config --images`
// is unavailable, the M2 suffix heuristic applies instead (for EACH
// requested tag, some running image ends in ":<tag>" — the tags the caller
// just deployed).
//
// It performs NO .env mutation and NO sidecar management: callers own the
// .env/sidecar state on every path, and build their own failure Results
// from the returned stage, cause, and raw command results. On success the
// caller still sees NewSet (nil when the heuristic was used) for its
// affected/untouched reporting.
func deployAndVerify(ctx context.Context, r ssh.Runner, stackDir, composeFile string, fallbackTags []string) deployOutcome {
	out := deployOutcome{Stage: stageOK}

	res, err := r.Run(ctx, core.ComposeCommand(stackDir, composeFile, "pull"))
	if err != nil || res.Truncated || res.ExitCode != 0 {
		out.Stage, out.PullRes, out.PullErr = stagePull, res, err
		return out
	}

	res, err = r.Run(ctx, core.ComposeCommand(stackDir, composeFile, "up -d"))
	if err != nil || res.Truncated || res.ExitCode != 0 {
		out.Stage, out.UpRes, out.UpErr = stageUp, res, err
		return out
	}

	imagesCmd := core.ComposeCommand(stackDir, composeFile, "config --images")
	out.NewSet, out.Dropped, out.NewKnown = resolveImageSet(ctx, r, imagesCmd)

	imgs, imgsErr := core.RunningImages(ctx, r, stackDir, composeFile)
	if imgsErr != nil {
		out.Stage, out.Cause = stageVerify, "could not probe running images: "+imgsErr.Error()
		return out
	}

	if !out.NewKnown {
		out.FallbackUsed = true
		var missing []string
		for _, tag := range fallbackTags {
			found := false
			for _, si := range imgs {
				if strings.HasSuffix(si.Image, ":"+tag) {
					found = true
					break
				}
			}
			if !found {
				missing = append(missing, tag)
			}
		}
		if len(missing) > 0 {
			out.Stage, out.Cause = stageVerify, "no running image ends in :"+strings.Join(missing, ",")
			return out
		}
		return out
	}

	running := make(map[string]bool, len(imgs))
	for _, si := range imgs {
		running[si.Image] = true
	}
	var missing []string
	for _, ref := range out.NewSet {
		if !running[ref] {
			missing = append(missing, ref)
		}
	}
	if len(missing) > 0 {
		out.Stage, out.Cause = stageVerify,
			"image(s) in the compose file but not running: "+strings.Join(missing, ", ")
	}
	return out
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
