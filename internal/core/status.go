package core

import (
	"context"
	"fmt"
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
	// StateUnconfigured: the stack has no IMG_TAG in .env, so there is
	// nothing to compare the running images against.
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
	// Configured reports whether one was set at all.
	ConfiguredTag string
	Configured    bool
	// Running is what docker compose ps reports for the stack.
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
// Per stack, in order: read the configured IMG_TAG from .env; probe the
// running images via docker compose ps (ALWAYS, even for unconfigured
// stacks — the user still wants to see what is running; the row just says
// UNCONFIGURED instead of comparing). Any probe failure (transport,
// truncation, malformed output) marks that row StateError and probing
// continues with the remaining stacks — one broken stack must not hide the
// state of the others.
//
// Drift rule (heuristic): the row is OK iff some running image reference
// ends in ":" + the configured tag (last-colon semantics via suffix match).
// Digest-pinned running images never match a plain tag, so they always
// report DRIFT — an intentional, documented consequence of the rule. An
// empty running set is DRIFT too (nothing running is not the configured
// state).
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
func stackStatus(ctx context.Context, r ssh.Runner, c stackCandidate) StackStatus {
	st := StackStatus{Stack: c.Name, ComposeFile: c.ComposeFile}

	tag, configured, err := ReadConfiguredTag(ctx, r, c.Dir)
	if err != nil {
		st.State, st.Detail = StateError, err.Error()
		return st
	}
	st.ConfiguredTag, st.Configured = tag, configured

	imgs, err := RunningImages(ctx, r, c.Dir, c.ComposeFile)
	if err != nil {
		st.State, st.Detail = StateError, err.Error()
		return st
	}
	st.Running = imgs

	if !configured {
		st.State = StateUnconfigured
		st.Detail = fmt.Sprintf("no IMG_TAG in %s/.env — nothing to compare the running images against", c.Dir)
		return st
	}

	// Drift heuristic: match the tag by reference suffix (see StackStatuses).
	for _, si := range imgs {
		if strings.HasSuffix(si.Image, ":"+st.ConfiguredTag) {
			st.State = StateOK
			return st
		}
	}
	st.State = StateDrift
	switch {
	case len(imgs) == 0:
		st.Detail = "nothing running; configured tag is " + st.ConfiguredTag
	default:
		st.Detail = fmt.Sprintf("no running image ends in :%s", st.ConfiguredTag)
	}
	return st
}

// StatusExitCode maps statuses to a process exit code: 1 on the overall
// error, any StateUnconfigured row (the host fails its documented
// convention), or any StateError row; 0 when every row is OK or DRIFT
// (drift is informational per ADR-0003).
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
