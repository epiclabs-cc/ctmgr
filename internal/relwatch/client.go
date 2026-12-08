// Package relwatch implements the RelWatch read-integration (ADR-0013):
// ctmgr CONSUMES RelWatch's existing JSON API to answer "is there a newer
// image than the one this stack runs?" — it never tracks registry tags
// itself. The HTTP contract below is grounded against RelWatch's source
// (internal/api/routes.go): GET <url>/api/v1/images (with an optional
// `Authorization: Bearer <token>`) returns a JSON array of imageSummary
// objects.
//
// Failure posture (ADR-0013): an unreachable, misconfigured, or malformed
// RelWatch degrades availability to ABSENT — callers (the serve daemon)
// treat every error from this package as "no availability data", never as
// a reason to fail the surrounding request. Every error this package
// returns is still actionable: it names the URL, the status, and (for
// non-200s) a body snippet.
//
// Security posture: the token is sent ONLY to the base URL this client was
// built with (redirects to a different host never carry it), every
// response body is size-capped (CWE-770), and no third-party dependencies
// are introduced (ADR-0001): net/http + encoding/json only.
package relwatch

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	// httpTimeout caps every RelWatch request; a hung RelWatch must not
	// hang the daemon's dashboard request for minutes (the daemon bounds
	// the surrounding context too — 3s per status request).
	httpTimeout = 30 * time.Second
	// bodyLimit caps every RelWatch response body (CWE-770): a broken or
	// compromised endpoint cannot balloon memory. 1 MiB is generous for an
	// image list and matches the API-response cap selfupdate uses.
	bodyLimit = 1 << 20
	// imagesPath is the grounded endpoint: GET <base>/api/v1/images.
	imagesPath = "/api/v1/images"
	// snippetLen is how much of a non-200 body an error message carries —
	// enough to identify the failure, never the whole payload.
	snippetLen = 200
)

// RelImage is one entry of GET <base>/api/v1/images — the GROUNDED shape:
// {id, name, registry, repo, created_at, latest_tag (omitempty),
// latest_digest (omitempty), latest_observed_at (omitempty)}. The latest_*
// fields are optional (a tracked image RelWatch has not observed yet omits
// them); unknown fields are ignored by the tolerant parse. Only registry,
// repo, and the latest_* fields are consumed; the rest round-trip for
// debugging.
type RelImage struct {
	ID               string `json:"id"`
	Name             string `json:"name"`
	Registry         string `json:"registry"`
	Repo             string `json:"repo"`
	CreatedAt        string `json:"created_at"`
	LatestTag        string `json:"latest_tag"`
	LatestDigest     string `json:"latest_digest"`
	LatestObservedAt string `json:"latest_observed_at"`
}

// Availability is what RelWatch knows about ONE image reference (see
// Client.Availability). UpdateAvailable is a pointer on purpose: non-nil
// ONLY when both the reference's tag and RelWatch's latest_tag parse as
// numeric MAJOR.MINOR[.PATCH] semver (a single leading `v` allowed; the
// PATCH component is optional and padded to zero — a deliberate extension
// of the selfupdate comparison pattern, because container image tags
// commonly omit the patch) — nil means "cannot claim an update either
// way" (non-semver tags, no latest_tag observed, or an ambiguous match).
// Note carries the why when the pointer is nil or the match was ambiguous.
type Availability struct {
	LatestTag       string
	LatestDigest    string
	ObservedAt      string
	UpdateAvailable *bool
	Note            string
}

// Client is one RelWatch endpoint: the base URL it talks to (and the ONLY
// host its token is ever sent to), the optional bearer token, and the HTTP
// client. Build with New.
type Client struct {
	baseURL string
	// host is the parsed base URL's host[:port]; auth() compares against
	// it so a redirect to another host can never leak the token.
	host  string
	token string
	httpc *http.Client
}

// New builds a RelWatch client. rawURL must be an absolute http(s) URL with
// a host — anything else would silently produce a fetch that can never
// succeed (the same rule config's serve.relwatch.url validation enforces;
// New re-checks because the client is also usable standalone). token may
// be empty (unauthenticated RelWatch).
func New(rawURL, token string) (*Client, error) {
	rawURL = strings.TrimSpace(rawURL)
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("relwatch: %q is not a valid URL: %w", rawURL, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("relwatch: %q must be an http:// or https:// URL", rawURL)
	}
	if u.Host == "" {
		return nil, fmt.Errorf("relwatch: %q is missing the host; use a full URL like %q", rawURL, "http://relwatch.example.com")
	}
	return &Client{
		baseURL: strings.TrimRight(rawURL, "/"),
		host:    u.Host,
		token:   token,
		httpc:   &http.Client{Timeout: httpTimeout},
	}, nil
}

// Images fetches and parses the grounded image list. Errors are actionable:
// a non-200 names the status and carries a body snippet; a malformed body
// says so; the body is capped at bodyLimit.
func (c *Client) Images(ctx context.Context) ([]RelImage, error) {
	full := c.baseURL + imagesPath
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, full, nil)
	if err != nil {
		return nil, fmt.Errorf("relwatch: build request for %s: %w", full, err)
	}
	req.Header.Set("Accept", "application/json")
	c.auth(req)

	resp, err := c.httpc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("relwatch: fetching %s failed: %v; check serve.relwatch.url and RelWatch's reachability", full, err)
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := readCapped(resp.Body, bodyLimit)
	if err != nil {
		return nil, fmt.Errorf("relwatch: response from %s: %w", full, err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("relwatch: GET %s returned HTTP %s (body: %s); check serve.relwatch.url and the token",
			full, resp.Status, snippet(string(body)))
	}
	var imgs []RelImage
	if err := json.Unmarshal(body, &imgs); err != nil {
		return nil, fmt.Errorf("relwatch: unexpected response from %s (expected the image list): %v (body starts: %s)",
			full, err, snippet(string(body)))
	}
	return imgs, nil
}

// auth attaches the bearer token — and ONLY to this client's own base-URL
// host. A redirect to a different host (the classic token-leak vector)
// arrives without it. The client never builds requests for any other URL,
// so this is defense in depth, not the primary scoping.
func (c *Client) auth(req *http.Request) {
	if c.token == "" || req.URL.Host != c.host {
		return
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
}

// readCapped reads at most limit bytes and errors when the source is
// larger (CWE-770): truncation is detected, never silently accepted.
// Duplicate of selfupdate.readCapped's pattern (unexported there; a
// 12-line stdlib helper does not justify coupling the RelWatch client to
// the release-install machinery — ADR-0001's small-package posture).
func readCapped(r io.Reader, limit int64) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > limit {
		return nil, fmt.Errorf("response exceeds the %d MB cap", limit>>20)
	}
	return body, nil
}

// snippet shortens a response body for an error message: enough to
// identify the failure (a login page, an HTML error, JSON), never the
// whole payload. Control characters are left as-is — this is a diagnostic,
// not user-facing prose.
func snippet(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > snippetLen {
		return s[:snippetLen] + "..."
	}
	return s
}
