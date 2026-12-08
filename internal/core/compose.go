package core

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/epiclabs-cc/ctmgr/internal/ssh"
)

// ComposeCommand returns a remote shell command that runs `docker compose <subcommand>`
// from INSIDE the stack directory. cd matters: docker compose resolves -f relative to
// the process working directory, not --project-directory; project-dir and .env both
// then resolve to the compose file's directory.
func ComposeCommand(stackDir, composeFile, subcommand string) string {
	return fmt.Sprintf("cd %s && docker compose -f %s %s",
		ssh.QuotePOSIX(stackDir), ssh.QuotePOSIX(composeFile), subcommand)
}

// ServiceImage is one running container as compose reports it: the compose
// service name and the image reference it runs (e.g. "nginx:1.2.3",
// "registry:5000/app@sha256:...").
type ServiceImage struct {
	Service string
	Image   string
}

// RunningImages asks the remote compose for the stack's running containers
// and parses the result into ServiceImages. The output format differs across
// compose v2 releases: --format json may emit a JSON array of objects or
// NDJSON (one object per line) — both shapes are accepted here (ADR-0002).
// Objects lacking an Image field are included with an empty Image; drift
// handling decides what that means. Empty output (or a literal `[]`) means
// nothing is running and is a valid result, not an error.
//
// The parsed image references are remote output: they are only ever parsed
// (imageRepoTag), compared, and displayed — never re-interpolated into a
// remote command.
func RunningImages(ctx context.Context, r ssh.Runner, stackDir, composeFile string) ([]ServiceImage, error) {
	cmd := ComposeCommand(stackDir, composeFile, "ps --format json")
	res, err := r.Run(ctx, cmd)
	if err != nil {
		return nil, fmt.Errorf("docker compose ps in %s: %w", stackDir, err)
	}
	if res.Truncated {
		return nil, truncatedErr("docker compose ps in " + stackDir)
	}
	if res.ExitCode != 0 {
		return nil, fmt.Errorf("docker compose ps in %s failed with exit code %d (stderr: %s)",
			stackDir, res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	imgs, err := parseComposePS(res.Stdout)
	if err != nil {
		return nil, fmt.Errorf("docker compose ps in %s: %w", stackDir, err)
	}
	return imgs, nil
}

// ProjectImages asks the remote compose for ALL of the stack's containers —
// running or exited — via `docker compose ps -a --format json`, and parses
// the result into ContainerStates. This is the status probe: a deliberately
// stopped stack must be visible as its own state, not as drift. The output
// format differs across compose v2 releases: --format json may emit a JSON
// array of objects or NDJSON (one object per line) — both shapes are
// accepted here (ADR-0002). Objects lacking a State field report State ""
// (unknown); objects lacking an Image field report an empty Image. Empty
// output (or a literal `[]`) means the project has no containers and is a
// valid result, not an error.
//
// The parsed image references are remote output: they are only ever parsed
// (imageRepoTag), compared, and displayed — never re-interpolated into a
// remote command.
func ProjectImages(ctx context.Context, r ssh.Runner, stackDir, composeFile string) ([]ContainerState, error) {
	cmd := ComposeCommand(stackDir, composeFile, "ps -a --format json")
	res, err := r.Run(ctx, cmd)
	if err != nil {
		return nil, fmt.Errorf("docker compose ps -a in %s: %w", stackDir, err)
	}
	if res.Truncated {
		return nil, truncatedErr("docker compose ps -a in " + stackDir)
	}
	if res.ExitCode != 0 {
		return nil, fmt.Errorf("docker compose ps -a in %s failed with exit code %d (stderr: %s)",
			stackDir, res.ExitCode, strings.TrimSpace(res.Stderr))
	}
	objs, err := parseComposePSObjects(res.Stdout)
	if err != nil {
		return nil, fmt.Errorf("docker compose ps -a in %s: %w", stackDir, err)
	}
	states := make([]ContainerState, 0, len(objs))
	for _, o := range objs {
		states = append(states, o.containerState())
	}
	return states, nil
}

// UsedVars asks the remote host which variables the stack's compose file
// interpolates: one `grep -oE '\$\{[A-Za-z_][A-Za-z0-9_]*\}' <composefile>`
// over the quoted file path (no cd, no compose invocation — the compose file
// is plain text). The result is the status layer's "referenced variables"
// set: intersected with what .env defines, it is what drift is computed
// over (ADR-0003, amended: drift is per tracked variable, so a service
// pinned to a literal image — no ${VAR} at all — is never flagged).
//
// Untrusted output, strictly gated: every token grep emits is stripped of
// its ${...} wrapper and must fully match ^[A-Za-z0-9_]+$ (the same
// variable-name contract the .env editor enforces); anything else is
// DISCARDED, never returned, so remote output can never become anything but
// a compared-and-displayed name. Duplicates are removed and the result is
// sorted (deterministic order for the callers' iteration).
//
// Failure modes mirror the other compose probes: a transport error,
// truncation, or a non-zero exit (other than grep's own "no matches")
// is an error — the caller decides the fallback. Exit code 1 (or any exit
// with empty output) means the file references no variables: zero vars, not
// an error. Exit code 2 (grep's "error", e.g. a missing file) and up is a
// real error surfacing with the remote's stderr.
func UsedVars(ctx context.Context, r ssh.Runner, stackDir, composeFile string) ([]string, error) {
	res, err := r.Run(ctx, usedVarsCommand(stackDir, composeFile))
	if err != nil {
		return nil, fmt.Errorf("scan compose variables in %s: %w", stackDir, err)
	}
	if res.Truncated {
		return nil, truncatedErr("compose-variable scan in " + stackDir)
	}
	switch res.ExitCode {
	case 0, 1: // 0: matches printed; 1: no matches (both mean "parse stdout")
		return extractUsedVars(res.Stdout), nil
	default:
		return nil, fmt.Errorf("grep the compose variables in %s failed with exit code %d (stderr: %s)",
			stackDir, res.ExitCode, strings.TrimSpace(res.Stderr))
	}
}

// usedVarGrepPattern is the ERE UsedVars greps the compose file with: exactly
// the ${NAME} references a compose interpolation can carry, NAME starting
// with a letter or underscore. Single-quoted into the remote command, the
// pattern's $, {, } and backslashes arrive inert.
const usedVarGrepPattern = `\$\{[A-Za-z_][A-Za-z0-9_]*\}`

// usedVarsCommand builds the exact remote command UsedVars runs. It is a
// plain grep over the quoted compose-file path: the file is text, no compose
// invocation is needed, and the stack directory does not have to be cd'd
// into (unlike the docker compose probes, which resolve -f against the
// process working directory).
func usedVarsCommand(stackDir, composeFile string) string {
	return "grep -oE " + ssh.QuotePOSIX(usedVarGrepPattern) + " " + ssh.QuotePOSIX(stackDir+"/"+composeFile)
}

// usedVarExtractRe finds ${NAME} tokens in the (untrusted) grep output.
var usedVarExtractRe = regexp.MustCompile(`\$\{[A-Za-z_][A-Za-z0-9_]*\}`)

// usedVarTokenRe is the charset gate every extracted token must fully match
// before it is returned: the same ^[A-Za-z0-9_]+$ contract the .env editor
// enforces on variable names. Defense in depth on top of the grep pattern —
// the tokens are remote output, and the gate is what keeps a doctored
// compose file from smuggling anything past the parser.
var usedVarTokenRe = regexp.MustCompile(`^[A-Za-z0-9_]+$`)

// extractUsedVars parses grep -oE output (untrusted input) into the sorted,
// deduplicated variable names: every ${NAME} match is stripped of its
// wrapper, re-validated against usedVarTokenRe, and DISCARDED when it does
// not fully match (a hostile or malformed token never reaches a caller).
// Empty output yields an empty (nil) list.
func extractUsedVars(out string) []string {
	var vars []string
	seen := map[string]bool{}
	for _, m := range usedVarExtractRe.FindAllString(out, -1) {
		name := strings.TrimSuffix(strings.TrimPrefix(m, "${"), "}")
		if seen[name] || !usedVarTokenRe.MatchString(name) {
			continue // duplicate, or a token the gate rejects: discarded
		}
		seen[name] = true
		vars = append(vars, name)
	}
	sort.Strings(vars)
	return vars
}

// ContainerState is one container of the compose project as `ps -a` reports
// it: the compose service name, the image reference, and compose's
// per-container state string (e.g. "running", "exited"). A container whose
// output carries no State field reports State "" (unknown).
type ContainerState struct {
	Service string
	Image   string
	State   string
}

// composePSObject mirrors the fields compose v2's --format json emits that
// we care about; unknown fields are ignored on decode so a format addition
// cannot break parsing.
type composePSObject struct {
	Service string `json:"Service"`
	Name    string `json:"Name"`
	Image   string `json:"Image"`
	State   string `json:"State"`
}

// parseComposePS accepts both output shapes: a JSON array of objects, or
// NDJSON (one object per line). Malformed input errors with a snippet of the
// offending line; empty or `[]` input yields an empty (nil) list.
func parseComposePS(out string) ([]ServiceImage, error) {
	objs, err := parseComposePSObjects(out)
	if err != nil {
		return nil, err
	}
	if len(objs) == 0 {
		return nil, nil // nothing running: preserve the nil-on-empty contract
	}
	imgs := make([]ServiceImage, 0, len(objs))
	for _, o := range objs {
		imgs = append(imgs, o.serviceImage())
	}
	return imgs, nil
}

// parseComposePSObjects is the shared parser behind RunningImages and
// ProjectImages: it accepts a JSON array of objects or NDJSON (one object
// per line, blank lines ignored). Malformed input errors with a snippet of
// the offending line; empty or `[]` input yields an empty (nil) list.
func parseComposePSObjects(out string) ([]composePSObject, error) {
	out = strings.TrimSpace(out)
	if out == "" || out == "[]" {
		return nil, nil // nothing running: compose may print nothing or []
	}

	// Shape 1: a JSON array.
	var objs []composePSObject
	if err := json.Unmarshal([]byte(out), &objs); err == nil {
		return objs, nil
	}

	// Shape 2: NDJSON — one object per line, blank lines ignored.
	var objs2 []composePSObject
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var o composePSObject
		if err := json.Unmarshal([]byte(line), &o); err != nil {
			return nil, fmt.Errorf("malformed JSON line %q: %w", snippet(line), err)
		}
		objs2 = append(objs2, o)
	}
	return objs2, nil
}

// serviceImage extracts Service/Image from one compose object. Service falls
// back to Name-derived value (compose emits "Service" on current releases;
// "Name" is the container name, whose trailing "-<index>" is stripped) — the
// explicit Service field always wins.
func (o composePSObject) serviceImage() ServiceImage {
	return ServiceImage{Service: o.serviceName(), Image: o.Image}
}

// containerState extracts Service/Image/State from one compose object, with
// the same Service fallback as serviceImage. A missing State field reports
// State "" (unknown) — the drift computation treats unknown as NOT running.
func (o composePSObject) containerState() ContainerState {
	return ContainerState{Service: o.serviceName(), Image: o.Image, State: o.State}
}

// serviceName resolves the compose service name: the explicit Service field
// always wins, else it is derived from the container Name.
func (o composePSObject) serviceName() string {
	if o.Service != "" {
		return o.Service
	}
	return serviceFromName(o.Name)
}

// serviceFromName strips the container index suffix ("project-web-1" →
// "project-web") from a container name; names without a numeric suffix pass
// through unchanged.
func serviceFromName(name string) string {
	i := strings.LastIndex(name, "-")
	if i < 0 {
		return name
	}
	for _, c := range name[i+1:] {
		if c < '0' || c > '9' {
			return name
		}
	}
	return name[:i]
}

// imageRepoTag splits an image reference into repo and tag using the last
// colon rule, so a registry port does not masquerade as a tag:
// "registry:5000/name:1.2.3" → ("registry:5000/name", "1.2.3").
//
// Digest-pinned references ("name@sha256:...") report the digest as the tag
// ("sha256:..."), which is how status displays it — and which can never
// equal a plain configured tag, so digest-pinned stacks always show drift.
// A reference with no tag at all reports the Docker default "latest"
// (e.g. "nginx" → ("nginx", "latest")).
func imageRepoTag(image string) (repo, tag string) {
	if i := strings.Index(image, "@"); i >= 0 {
		return image[:i], image[i+1:]
	}
	i := strings.LastIndex(image, ":")
	if i < 0 || strings.Contains(image[i+1:], "/") {
		return image, "latest"
	}
	return image[:i], image[i+1:]
}

// snippet shortens a malformed line for an error message: enough to identify
// it, never the whole payload.
func snippet(s string) string {
	const max = 80
	if len(s) > max {
		return s[:max] + "..."
	}
	return s
}
