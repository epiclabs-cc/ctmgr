package core

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/epiclabs-cc/ctmgr/internal/config"
	"github.com/epiclabs-cc/ctmgr/internal/ssh"
)

// State is the outcome class of one stack's status row.
type State int

const (
	// StateOK: a configured tag is running.
	StateOK State = iota
	// StateDrift: something is running, but no image carries the configured
	// tag. Informational (ADR-0003): status never auto-corrects drift.
	StateDrift
	// StateStopped: the project has containers but none of them is running
	// (or none at all). A deliberately stopped stack is NOT drift
	// (ADR-0003, amended): drift means a running mismatch; "not running" is
	// its own state. Informational like OK/drift: exit 0.
	StateStopped
	// StateUnconfigured: the stack has no tracked variable — compose
	// references no ${VAR} that .env defines — so there is nothing to
	// compare the running images against.
	StateUnconfigured
	// StateError: a probe failed (transport, truncation, malformed output).
	StateError
)

func (s State) String() string {
	switch s {
	case StateOK:
		return "OK"
	case StateDrift:
		return "DRIFT"
	case StateStopped:
		return "STOPPED"
	case StateUnconfigured:
		return "UNCONFIGURED"
	default:
		return "ERROR"
	}
}

// StackStatus is one row of `ctmgr status`.
type StackStatus struct {
	// Stack is the directory name under stacks_dir (as `ls` reported it).
	Stack string
	// ComposeFile is "compose.yml" or "docker-compose.yml".
	ComposeFile string
	// ConfiguredTag is the IMG_TAG value from the stack's .env, and
	// Configured reports whether the stack has anything to compare the
	// running images against (ADR-0003, amended 2026-12-08: configured means
	// at least one tracked variable — compose references ${VAR} and .env
	// defines it — not merely an IMG_TAG assignment).
	ConfiguredTag string
	Configured    bool
	// TrackedVars are the stack's tracked variables in sorted order: the
	// variables the compose file references (${VAR}) that .env also defines.
	// When the compose-reference probe failed, this is the IMG_TAG-only
	// fallback (the v0.1.x semantic) and Note says so. Empty exactly when
	// Configured is false.
	TrackedVars []string
	// VarValues maps each tracked variable to its .env value.
	VarValues map[string]string
	// VarSatisfied reports, per tracked variable, whether some RUNNING image
	// reference ends in ":"+value (the per-var drift rule). A variable whose
	// .env value is empty cannot participate: it reports false and is noted
	// in VarDetails — in the multi-var path an empty value never causes
	// drift by itself (the IMG_TAG-only legacy path keeps the v0.1.x
	// behavior, where an empty configured tag drifts).
	VarSatisfied map[string]bool
	// VarDetails are the per-variable status lines ("DB_TAG=16.4: satisfied")
	// rendered as additional ↳ detail lines: one per tracked variable OTHER
	// than IMG_TAG (the CONFIGURED column already shows the IMG_TAG value,
	// so an IMG_TAG line would repeat it). Kept OFF for the pure-IMG_TAG
	// case (the v0.1.x output must stay byte-identical) and for STOPPED and
	// UNCONFIGURED rows (no per-var drift is claimed there).
	VarDetails []string
	// Note carries an informational note shown on ANY state — the
	// IMG_TAG-only fallback after a failed compose-variable probe, or
	// compose referencing a variable .env does not define. Empty most of
	// the time; unlike Detail it is not tied to a non-OK state.
	Note string
	// Running is what the RUNNING column shows: for a running stack the
	// running images; for a STOPPED stack the last-run image (first
	// container compose reports).
	Running []ServiceImage
	State   State
	// Detail explains a non-OK state; empty when State is StateOK.
	Detail string
}

// RunningTags returns the display tags of the running images: the plain tag
// for tagged references, the digest form ("sha256:...") for digest-pinned
// ones, and "latest" for untagged ones (imageRepoTag rules).
func (s StackStatus) RunningTags() []string {
	tags := make([]string, 0, len(s.Running))
	for _, si := range s.Running {
		_, tag := imageRepoTag(si.Image)
		tags = append(tags, tag)
	}
	return tags
}

// StackStatuses discovers the stacks under cfg.StacksDir and builds one
// status row per stack (optionally limited to the stack named by filter).
//
// Per stack, in order: probe ALL of the stack's containers via docker
// compose ps -a (ALWAYS, even for unconfigured stacks — the user still
// wants to see what is there; the row just says UNCONFIGURED instead of
// comparing); scan the compose file for the ${VAR} references it
// interpolates (core.UsedVars); read the referenced variables' values from
// .env with ONE cat (core.ReadConfiguredVars). Any probe failure
// (transport, truncation, malformed output) marks that row StateError and
// probing continues with the remaining stacks — one broken stack must not
// hide the state of the others. A failed compose-variable scan is the one
// soft failure: the row falls back to the IMG_TAG-only check (the v0.1.x
// semantic — an old compose file that references no variables still gets a
// meaningful status) and carries a Note saying so.
//
// Tracked variables and the configured redefinition (ADR-0003, amended
// 2026-12-08 — per-var drift): a stack's tracked variables are the ones its
// compose file references AND its .env defines (referenced-but-undefined is
// an informational Note, not unconfigured). A stack is configured iff it
// has at least one tracked variable; a db-only stack driven by DB_TAG is
// therefore CONFIGURED without any IMG_TAG, while a stack whose compose
// file references no variables at all stays UNCONFIGURED exactly as before.
//
// Drift rule (heuristic, ADR-0003 as amended 2026-12-08): drift is a RUNNING
// mismatch only, now per tracked variable — a tracked var is satisfied iff
// some RUNNING image reference ends in ":" + its value (last-colon
// semantics via suffix match). Any tracked var unsatisfied → DRIFT (the
// Detail names the unsatisfied variables); all satisfied → OK. A var whose
// .env value is empty cannot participate and is noted, not failed. The
// pure-IMG_TAG case (the only tracked variable is IMG_TAG) keeps the exact
// v0.1.x row: legacy Detail wording, no per-variable lines.
// Digest-pinned running images never match a plain tag, so they always
// report DRIFT — an intentional, documented consequence of the rule. A
// stack whose containers are all stopped (or that has no containers at all)
// is StateStopped, never drift: "not running" is its own state, and the
// last-run image is shown; no per-var drift is claimed for a stopped stack.
// Containers that report no State field are treated as NOT running for this
// computation and the Detail says so.
//
// A missing stacks dir surfaces as ErrStacksDirMissing (wrapped) so the cmd
// layer can print the `ctmgr host check` hint; every other discovery error
// is returned as-is. The filter is an exact name match; a filter that
// matches nothing is an error, not a silent empty table.
func StackStatuses(ctx context.Context, r ssh.Runner, cfg config.Config, filter string) ([]StackStatus, error) {
	cands, err := discoverStacks(ctx, r, cfg.StacksDir)
	if err != nil {
		return nil, err
	}
	if filter != "" {
		var matched []stackCandidate
		for _, c := range cands {
			if c.Name == filter {
				matched = []stackCandidate{c}
				break
			}
		}
		if len(matched) == 0 {
			return nil, fmt.Errorf("stack %q not found in %s", filter, cfg.StacksDir)
		}
		cands = matched
	}

	statuses := make([]StackStatus, 0, len(cands))
	for _, c := range cands {
		statuses = append(statuses, stackStatus(ctx, r, c))
	}
	return statuses, nil
}

// stackStatus probes one stack; a probe error becomes a StateError row, so
// the other stacks are still probed by the caller's loop.
//
// Probe order: containers (ps -a), then the compose-file ${VAR} scan, then
// ONE .env cat for every referenced variable plus IMG_TAG. The IMG_TAG-only
// fallback (compose scan failed) keeps the v0.1.x semantics; the
// pure-IMG_TAG case keeps the v0.1.x row byte-identical (legacy Detail, no
// per-variable lines).
func stackStatus(ctx context.Context, r ssh.Runner, c stackCandidate) StackStatus {
	st := StackStatus{Stack: c.Name, ComposeFile: c.ComposeFile}

	containers, err := ProjectImages(ctx, r, c.Dir, c.ComposeFile)
	if err != nil {
		st.State, st.Detail = StateError, err.Error()
		return st
	}

	// Only containers compose reports as "running" count for the drift
	// computation; an unknown State ("") is NOT running (documented choice:
	// status would rather say STOPPED than claim a healthy running set it
	// cannot see).
	running := make([]ContainerState, 0, len(containers))
	unknown := 0
	for _, cs := range containers {
		if cs.State == "running" {
			running = append(running, cs)
		}
		if cs.State == "" {
			unknown++
		}
	}

	// Referenced variables: the ${VAR} tokens the compose file interpolates.
	// A probe failure is the ONE soft failure: fall back to IMG_TAG-only
	// semantics (the v0.1.x behavior) and say so — an old compose file that
	// references no variables (or a broken scan) must not blind status.
	referenced, refErr := UsedVars(ctx, r, c.Dir, c.ComposeFile)
	if refErr != nil {
		st.Note = "compose variable probe failed (" + refErr.Error() + "); status fell back to the IMG_TAG-only check"
		referenced = []string{"IMG_TAG"}
	}

	// ONE .env cat for every referenced variable plus IMG_TAG (the legacy
	// fallback needle). A variable with no assignment is simply absent from
	// the map; a missing .env yields an empty map (unconfigured stack).
	names := referencedUnion(referenced)
	envVars, err := ReadConfiguredVars(ctx, r, c.Dir, names)
	if err != nil {
		st.State, st.Detail = StateError, err.Error()
		return st
	}

	// Tracked = referenced ∩ defined. Referenced-but-undefined is
	// informational (an .env not yet updated for a new compose variable is
	// worth pointing at, but the stack is not broken by it).
	if refErr == nil {
		if missing := referencedMissing(referenced, envVars); len(missing) > 0 {
			st.Note = referencedMissingNote(missing)
		}
	}
	tracked := make([]string, 0, len(referenced))
	for _, name := range referenced {
		if _, ok := envVars[name]; ok {
			tracked = append(tracked, name)
		}
	}
	st.TrackedVars = tracked
	st.ConfiguredTag = envVars["IMG_TAG"]
	st.Configured = len(tracked) > 0
	st.VarValues = make(map[string]string, len(tracked))
	st.VarSatisfied = make(map[string]bool, len(tracked))
	for _, name := range tracked {
		st.VarValues[name] = envVars[name]
	}

	if len(tracked) == 0 {
		// Unchanged behavior: show what is running, say UNCONFIGURED. Zero
		// tracked variables — either .env has no IMG_TAG (the classic case)
		// or the compose file references no ${VAR} at all (the multi-var
		// era's "nothing to compare against").
		st.Running = toServiceImages(running)
		st.State = StateUnconfigured
		st.Detail = unconfiguredDetail(c, envVars)
		return st
	}

	// Nothing running: its own state, never drift, no per-var claim (ADR-0003
	// amendment). The last-run image (the first container compose reports)
	// goes into the RUNNING column.
	if len(running) == 0 {
		st.State = StateStopped
		if len(containers) == 0 {
			st.Detail = "no containers found for this project (run 'docker compose up -d' to deploy it)"
			return st
		}
		if si := toServiceImages(containers[:1]); len(si) == 1 {
			st.Running = si
		}
		_, lastTag := imageRepoTag(containers[0].Image)
		detail := "no running containers (stack stopped); last image: " + lastTag
		if unknown > 0 {
			detail += fmt.Sprintf("; %d container(s) report no state (treated as not running)", unknown)
		}
		st.Detail = detail
		return st
	}

	st.Running = toServiceImages(running)

	// Pure-IMG_TAG stack: the exact v0.1.x row — legacy drift check and
	// Detail, no per-variable lines (the single-var compat contract).
	if len(tracked) == 1 && tracked[0] == "IMG_TAG" {
		for _, si := range st.Running {
			if strings.HasSuffix(si.Image, ":"+st.ConfiguredTag) {
				st.State = StateOK
				return st
			}
		}
		st.State = StateDrift
		st.Detail = fmt.Sprintf("no running image ends in :%s", st.ConfiguredTag)
		return st
	}

	// Multi-var stack: per-variable satisfaction over the RUNNING set only.
	// IMG_TAG is tracked and reported in VarSatisfied but never gets a
	// VarDetails line: the CONFIGURED column already shows its value (and
	// the pure-IMG_TAG row must stay byte-identical to v0.1.x).
	var unsatisfied []string
	for _, name := range tracked {
		value := envVars[name]
		satisfied := false
		if value != "" {
			for _, si := range st.Running {
				if strings.HasSuffix(si.Image, ":"+value) {
					satisfied = true
					break
				}
			}
		}
		st.VarSatisfied[name] = satisfied
		if name == "IMG_TAG" {
			continue
		}
		switch {
		case value == "":
			// An empty value cannot participate: noted, never a drift cause
			// by itself (the image reference it interpolates into is broken
			// anyway — compose would not have built this project).
			st.VarDetails = append(st.VarDetails, fmt.Sprintf("%s=: no value in .env (cannot check drift)", name))
		case satisfied:
			st.VarDetails = append(st.VarDetails, fmt.Sprintf("%s=%s: satisfied", name, value))
		default:
			st.VarDetails = append(st.VarDetails, fmt.Sprintf("%s=%s: no running image ends in :%s", name, value, value))
			unsatisfied = append(unsatisfied, name)
		}
	}
	if len(unsatisfied) > 0 {
		st.State = StateDrift
		st.Detail = unsatisfiedDriftDetail(unsatisfied, envVars)
		return st
	}
	st.State = StateOK
	return st
}

// referencedUnion returns the sorted union of referenced and IMG_TAG: the
// variable list for the one .env cat.
func referencedUnion(referenced []string) []string {
	names := make([]string, 0, len(referenced)+1)
	seen := map[string]bool{"IMG_TAG": true}
	names = append(names, "IMG_TAG")
	for _, name := range referenced {
		if !seen[name] {
			seen[name] = true
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
}

// referencedMissing returns the referenced variables .env does not define,
// in the referenced (sorted) order.
func referencedMissing(referenced []string, envVars map[string]string) []string {
	var missing []string
	for _, name := range referenced {
		if _, ok := envVars[name]; !ok {
			missing = append(missing, name)
		}
	}
	return missing
}

// referencedMissingNote renders the informational note for referenced-but-
// undefined variables (exact wording for the single-variable case).
func referencedMissingNote(missing []string) string {
	refs := make([]string, len(missing))
	for i, m := range missing {
		refs[i] = "${" + m + "}"
	}
	if len(missing) == 1 {
		return "compose references " + refs[0] + " but .env does not define it"
	}
	return "compose references " + strings.Join(refs, ", ") + " but .env does not define them"
}

// unconfiguredDetail explains a zero-tracked-variable row: the classic
// no-IMG_TAG wording, or the multi-var-era wording when IMG_TAG is set but
// the compose file references no ${VAR} at all.
func unconfiguredDetail(c stackCandidate, envVars map[string]string) string {
	if _, ok := envVars["IMG_TAG"]; !ok {
		return fmt.Sprintf("no IMG_TAG in %s/.env — nothing to compare the running images against", c.Dir)
	}
	return fmt.Sprintf("no tracked variables: %s references no ${VAR} that .env defines (IMG_TAG is set but unused by the compose file) — nothing to compare the running images against",
		c.Dir+"/"+c.ComposeFile)
}

// unsatisfiedDriftDetail is the stack-level DRIFT summary for a multi-var
// stack: which tracked variables are unsatisfied and what their values are.
// The pure-IMG_TAG case never reaches here (it keeps the v0.1.x wording).
func unsatisfiedDriftDetail(unsatisfied []string, envVars map[string]string) string {
	parts := make([]string, 0, len(unsatisfied))
	for _, name := range unsatisfied {
		parts = append(parts, ":"+envVars[name]+" ("+name+")")
	}
	return "no running image ends in " + strings.Join(parts, ", ")
}

// toServiceImages converts compose container rows to the ServiceImage shape
// the RUNNING column displays.
func toServiceImages(css []ContainerState) []ServiceImage {
	imgs := make([]ServiceImage, 0, len(css))
	for _, cs := range css {
		imgs = append(imgs, ServiceImage{Service: cs.Service, Image: cs.Image})
	}
	return imgs
}

// StatusExitCode maps statuses to a process exit code: 1 on the overall
// error, any StateUnconfigured row (the host fails its documented
// convention), or any StateError row; 0 when every row is OK, DRIFT or
// STOPPED (drift and stopped stacks are informational per ADR-0003).
func StatusExitCode(statuses []StackStatus, err error) int {
	if err != nil {
		return 1
	}
	for _, s := range statuses {
		if s.State == StateUnconfigured || s.State == StateError {
			return 1
		}
	}
	return 0
}
