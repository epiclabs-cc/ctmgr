package core

import (
	"context"
	"encoding/json"
	"fmt"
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

// composePSObject mirrors the fields compose v2's --format json emits that
// we care about; unknown fields are ignored on decode so a format addition
// cannot break parsing.
type composePSObject struct {
	Service string `json:"Service"`
	Name    string `json:"Name"`
	Image   string `json:"Image"`
}

// parseComposePS accepts both output shapes: a JSON array of objects, or
// NDJSON (one object per line). Malformed input errors with a snippet of the
// offending line; empty or `[]` input yields an empty (nil) list.
func parseComposePS(out string) ([]ServiceImage, error) {
	out = strings.TrimSpace(out)
	if out == "" || out == "[]" {
		return nil, nil // nothing running: compose may print nothing or []
	}

	// Shape 1: a JSON array.
	var objs []composePSObject
	if err := json.Unmarshal([]byte(out), &objs); err == nil {
		imgs := make([]ServiceImage, 0, len(objs))
		for _, o := range objs {
			imgs = append(imgs, o.serviceImage())
		}
		return imgs, nil
	}

	// Shape 2: NDJSON — one object per line, blank lines ignored.
	var imgs []ServiceImage
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var o composePSObject
		if err := json.Unmarshal([]byte(line), &o); err != nil {
			return nil, fmt.Errorf("malformed JSON line %q: %w", snippet(line), err)
		}
		imgs = append(imgs, o.serviceImage())
	}
	return imgs, nil
}

// serviceImage extracts Service/Image from one compose object. Service falls
// back to Name-derived value (compose emits "Service" on current releases;
// "Name" is the container name, whose trailing "-<index>" is stripped) — the
// explicit Service field always wins.
func (o composePSObject) serviceImage() ServiceImage {
	svc := o.Service
	if svc == "" {
		svc = serviceFromName(o.Name)
	}
	return ServiceImage{Service: svc, Image: o.Image}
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
