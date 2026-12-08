// availability.go — the matching half of the RelWatch read-integration
// (ADR-0013): image-reference parsing (registry/repo/tag) and the lookup of
// those references against RelWatch's image list.
//
// Matching semantics (documented honestly, v0.3.0):
//
//   - An image reference parses into (registry, repo, tag): the registry is
//     the component before the FIRST slash when it looks like a hostname
//     (contains "." or ":" or is exactly "localhost"), defaulting to
//     docker.io otherwise; everything after it is the repo; the tag is the
//     last-colon component AFTER the last slash (so a registry port never
//     masquerades as a tag — the same rule core.imageRepoTag applies).
//     Digest-pinned references ("repo@sha256:...") parse with an empty tag:
//     a digest pins an exact image, so "is an update available?" is not
//     answerable by tag comparison.
//   - Registry aliases are normalized for matching (index.docker.io and
//     registry-1.docker.io both mean docker.io; registries are compared
//     case-insensitively — they are hostnames).
//   - A reference matches a RelWatch image iff repo is EXACTLY equal (the
//     docker.io "library/" namespace of official images is NOT special-
//     cased: a stack running "nginx" matches the repo RelWatch recorded,
//     byte for byte) and the normalized registries agree.
//   - Exactly one match → full availability. More than one match is
//     AMBIGUOUS (two RelWatch entries for the same repo could mean
//     different credential scopes) → no availability for that reference,
//     with a Note saying so. Zero matches → the reference is absent from
//     the result map (no availability — not an error).

package relwatch

import (
	"context"
	"fmt"
	"strconv"
	"strings"
)

// dockerRegistry is the canonical Docker Hub registry name (what a ref
// without an explicit registry means, and what the aliases normalize to).
const dockerRegistry = "docker.io"

// ParseImageRef splits a container image reference into registry, repo,
// and tag (tag empty when the reference has none or is digest-pinned).
// The rules are in this file's package-comment block; core.imageRepoTag is
// the display-side sibling (last-colon rule) — the registry split lives
// here because only RelWatch matching needs the registry.
func ParseImageRef(ref string) (registry, repo, tag string) {
	ref = strings.TrimSpace(ref)
	// Digest-pinned: the name part carries registry/repo (and maybe a tag);
	// the digest is ignored for matching.
	if i := strings.Index(ref, "@"); i >= 0 {
		ref = ref[:i]
	}
	name := ref
	// Tag split: last colon AFTER the last slash ("registry:5000/team/web"
	// has no tag; "registry:5000/team/web:1.2" has one; "web:1.2" has one).
	if i := strings.LastIndex(ref, ":"); i > strings.LastIndex(ref, "/") {
		name, tag = ref[:i], ref[i+1:]
	}
	// Registry: only a component BEFORE a slash can be one; a bare
	// "web:1.2" (no slash) is repo+tag on the default registry.
	if i := strings.Index(name, "/"); i >= 0 {
		first := name[:i]
		if strings.ContainsAny(first, ".:") || first == "localhost" {
			return normalizeRegistry(first), name[i+1:], tag
		}
	}
	return dockerRegistry, name, tag
}

// normalizeRegistry maps the Docker Hub registry aliases to the canonical
// name and lowercases (registries are hostnames: case-insensitive).
func normalizeRegistry(reg string) string {
	switch strings.ToLower(strings.TrimSpace(reg)) {
	case "index.docker.io", "registry-1.docker.io":
		return dockerRegistry
	default:
		return strings.ToLower(strings.TrimSpace(reg))
	}
}

// Availability resolves imageRefs (full references WITH the tag a stack
// runs or is configured to run — e.g. "ghcr.io/team/web:1.0.0") against one
// fetch of RelWatch's image list. The result is keyed by the ORIGINAL ref
// string; refs that match nothing are absent (no availability — never an
// error).
//
// UpdateAvailable is non-nil ONLY when the ref's tag and the matched
// image's latest_tag BOTH parse as numeric MAJOR.MINOR[.PATCH] semver (a
// single leading `v` allowed — the same grammar selfupdate compares release
// tags with, extended here to accept a two-component MAJOR.MINOR tag with
// the patch component padded to zero: container image tags commonly omit
// the patch, and refusing them would silently strip the update claim from
// tags like "1.0" that the AVAILABLE column must still compare):
// the pointer is then true iff the ref's tag
// is strictly older than latest_tag. Anything else (non-semver tags, a
// latest_tag RelWatch has not observed, an ambiguous multi-match) leaves
// the pointer nil; Note explains why when there is something to explain.
func (c *Client) Availability(ctx context.Context, imageRefs []string) (map[string]Availability, error) {
	imgs, err := c.Images(ctx)
	if err != nil {
		return nil, err
	}
	out := make(map[string]Availability, len(imageRefs))
	for _, ref := range imageRefs {
		reg, repo, tag := ParseImageRef(ref)
		if repo == "" {
			continue // an empty reference names nothing; skip silently
		}
		var matches []RelImage
		for _, im := range imgs {
			if im.Repo == repo && normalizeRegistry(im.Registry) == reg {
				matches = append(matches, im)
			}
		}
		switch len(matches) {
		case 1:
			m := matches[0]
			a := Availability{
				LatestTag:    m.LatestTag,
				LatestDigest: m.LatestDigest,
				ObservedAt:   m.LatestObservedAt,
			}
			if m.LatestTag != "" {
				if cur, ok := parseSemver(tag); ok {
					if lat, ok := parseSemver(m.LatestTag); ok {
						up := cmpSemver(cur, lat) < 0
						a.UpdateAvailable = &up
					}
				}
				if a.UpdateAvailable == nil {
					// Either side is not numeric MAJOR.MINOR[.PATCH]
					// (an untagged/digest ref, "latest", a pre-release):
					// availability is still informational, but no update
					// claim is made either way.
					a.Note = "latest seen: " + m.LatestTag + " (not semver-comparable)"
				}
			}
			out[ref] = a
		default:
			// Zero matches: absent from the map (the caller renders
			// "no availability"). More than one: ambiguous — say so
			// rather than guess which entry is the right one.
			if len(matches) > 1 {
				out[ref] = Availability{Note: fmt.Sprintf(
					"%d RelWatch images match repo %q (registry %q); no availability reported", len(matches), repo, reg)}
			}
		}
	}
	return out, nil
}

// parseSemver parses a numeric MAJOR.MINOR[.PATCH] version (a single
// leading `v` allowed; the PATCH component is optional and padded to zero,
// so "1.0" == "1.0.0"). This deliberately EXTENDS selfupdate.parseSemver
// (unexported there, strict MAJOR.MINOR.PATCH): release tags always carry
// the patch component, container image tags often do not — a strict copy
// would drop the update claim for the common "1.0" form. The comparison
// itself stays in sync semantically with selfupdate (numeric, not
// lexicographic); importing the self-update package for a 15-line helper
// would couple the RelWatch client to the release-install machinery —
// ADR-0001's small-package posture.
func parseSemver(v string) ([3]int, bool) {
	v = strings.TrimPrefix(v, "v")
	parts := strings.Split(v, ".")
	if len(parts) != 3 && len(parts) != 2 {
		return [3]int{}, false
	}
	var out [3]int
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return [3]int{}, false
		}
		out[i] = n
	}
	return out, true
}

// cmpSemver returns -1, 0, or 1 as a sorts before, equal to, or after b.
// Numeric component comparison (parseSemver guarantees three ints), so
// "1.0" < "1.1" < "2.0" — never a lexicographic string compare.
func cmpSemver(a, b [3]int) int {
	for i := range a {
		switch {
		case a[i] < b[i]:
			return -1
		case a[i] > b[i]:
			return 1
		}
	}
	return 0
}
