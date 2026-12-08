package server

// relwatch.go — Phase 2 pass 5 (ADR-0013): the RelWatch read-integration
// in the daemon's status views. When serve.relwatch.url is configured, the
// per-stack status API response and the dashboard host page gain
// per-stack availability: RelWatch's latest_tag per MATCHED repo
// (informational), plus update_available for the IMG_TAG primary variable
// when both the configured tag and RelWatch's latest_tag parse as semver.
//
// The matching is against the stack's RUNNING/last image repos
// (core.StackStatus.Running — already fetched for the status views, so NO
// extra SSH round trip; the compose-resolved configured image refs are
// deliberately NOT used, they would cost another remote probe). Honesty
// rules, all pinned by tests:
//
//   - ONE RelWatch fetch per request (the running refs of every stack in
//     the response are resolved in a single Images call), bounded by a 3s
//   - update_available compares the CONFIGURED IMG_TAG value only when
//     IMG_TAG is tracked AND satisfied (some running image carries that
//     tag): for a drifted stack the running tag is NOT the configured one,
//     so no update claim is made — the row already says DRIFT, and
//     availability degrades to the informational latest_tag.
//   - Other tracked vars (IMG_TAG_DB, …) surface latest_tag
//     informationally only: matching a var to its image is heuristic in
//     the multi-var case, and a wrong update claim there would be worse
//     than no claim.
//   - ANY error (RelWatch down, malformed, slow, unmatched) degrades the
//     availability to ABSENT with a daemon-log line (ADR-0013): never an
//     error response, never a half-rendered page.

import (
	"context"
	"maps"
	"slices"
	"time"

	"github.com/epiclabs-cc/ctmgr/internal/core"
	"github.com/epiclabs-cc/ctmgr/internal/relwatch"
)

// relwatchFetchTimeout bounds the single RelWatch fetch per status request:
// a hung RelWatch must not stretch an SSH-backed dashboard request by
// minutes. On expiry the availability degrades to absent like any other
// failure.
const relwatchFetchTimeout = 3 * time.Second

// relwatchRepoJSON is one matched repo's availability in the status API
// (GET /api/v1/hosts/{host}/stacks/{stack}/status, the "relwatch" map).
// update_available is present ONLY for the IMG_TAG primary var's repo when
// the configured tag is running and comparable (omitempty pointer); its
// absence never means "up to date".
type relwatchRepoJSON struct {
	LatestTag       string `json:"latest_tag"`
	UpdateAvailable *bool  `json:"update_available,omitempty"`
}

// relwatchStack is one stack's RelWatch projection: the JSON map the status
// API embeds and the "updates" lines the dashboard host page renders
// beneath the stack row (built from the same availability data, so the two
// views never disagree).
type relwatchStack struct {
	JSON  map[string]relwatchRepoJSON
	Lines []string
}

// relwatchByStack resolves availability for every stack in statuses: one
// RelWatch fetch (all running refs at once), then per-stack projection.
// Nil when RelWatch is unconfigured, the fetch fails, or nothing running
// — every absence is rendered as "no availability".
func (s *Server) relwatchByStack(ctx context.Context, statuses []core.StackStatus) map[string]relwatchStack {
	if s.relwatch == nil {
		return nil
	}
	var refs []string
	seen := make(map[string]bool, len(statuses))
	for _, st := range statuses {
		for _, si := range st.Running {
			if si.Image != "" && !seen[si.Image] {
				seen[si.Image] = true
				refs = append(refs, si.Image)
			}
		}
	}
	if len(refs) == 0 {
		return nil
	}

	fctx, cancel := context.WithTimeout(ctx, relwatchFetchTimeout)
	defer cancel()
	av, err := s.relwatch.Availability(fctx, refs)
	if err != nil {
		// Degrade to absent (ADR-0013): the status itself is unaffected;
		// the reason goes to the daemon log so a broken serve.relwatch
		// configuration is discoverable, never silent.
		s.logf("relwatch: availability degraded to absent: %v", err)
		return nil
	}

	out := make(map[string]relwatchStack, len(statuses))
	for _, st := range statuses {
		out[st.Stack] = relwatchForStack(st, av)
	}
	return out
}

// relwatchForStack projects one stack's running images against the fetched
// availability map.
func relwatchForStack(st core.StackStatus, av map[string]relwatch.Availability) relwatchStack {
	type entry struct {
		info relwatchRepoJSON
		ref  string // the running ref the info came from (line decisions)
	}
	entries := make(map[string]entry, len(st.Running))
	var notes []string
	for _, si := range st.Running {
		_, repo, _ := relwatch.ParseImageRef(si.Image)
		if repo == "" {
			continue
		}
		if _, dup := entries[repo]; dup {
			continue // first running image of a repo wins; one line per repo
		}
		a, ok := av[si.Image]
		if !ok {
			continue // unmatched repo: no availability
		}
		if a.LatestTag == "" {
			// Ambiguous match (or a RelWatch entry with nothing
			// observed): no availability — visible as a note, never
			// silent, never a guess.
			if a.Note != "" {
				notes = append(notes, "relwatch: "+a.Note)
			}
			continue
		}
		entries[repo] = entry{info: relwatchRepoJSON{LatestTag: a.LatestTag}, ref: si.Image}
	}
	if len(entries) == 0 {
		if len(notes) == 0 {
			return relwatchStack{}
		}
		return relwatchStack{Lines: notes}
	}

	// The IMG_TAG primary var: update_available is computed ONLY here —
	// when IMG_TAG is tracked and some running image carries exactly the
	// configured value (so the running tag IS the configured tag, and the
	// availability entry's comparison is configured-vs-latest).
	primary := ""
	if st.ConfiguredTag != "" {
		if _, tracked := st.VarValues["IMG_TAG"]; tracked {
			for _, si := range st.Running {
				_, repo, tag := relwatch.ParseImageRef(si.Image)
				if tag != st.ConfiguredTag {
					continue
				}
				if e, ok := entries[repo]; ok {
					a := av[e.ref]
					if a.UpdateAvailable != nil {
						e.info.UpdateAvailable = a.UpdateAvailable
					}
					entries[repo] = e
					primary = repo
				}
				break
			}
		}
	}

	// The dashboard's "updates" lines: one per matched repo that carries a
	// claim, in repo order.
	lines := make([]string, 0, len(entries))
	for _, repo := range slices.Sorted(maps.Keys(entries)) {
		e := entries[repo]
		a := av[e.ref]
		switch {
		case a.UpdateAvailable != nil && *a.UpdateAvailable:
			if repo == primary {
				lines = append(lines, "available: "+e.info.LatestTag)
			} else {
				lines = append(lines, "available: "+e.info.LatestTag+" ("+repo+")")
			}
		case a.UpdateAvailable == nil && repo == primary:
			// The primary repo matched but at least one side is not
			// semver-comparable: show the latest seen, without an update
			// claim.
			lines = append(lines, "available: "+e.info.LatestTag+" (not semver-comparable)")
		}
	}
	jsonMap := make(map[string]relwatchRepoJSON, len(entries))
	for repo, e := range entries {
		jsonMap[repo] = e.info
	}
	return relwatchStack{JSON: jsonMap, Lines: append(lines, notes...)}
}
