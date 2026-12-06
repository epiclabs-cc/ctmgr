// Package ssh implements remote command execution over SSH for ctmgr
// (ADR-0002). The Runner interface is the mockable seam used by core logic
// and unit tests (ADR-0008); Client is the real implementation.
package ssh

import "context"

// Result captures everything a remote command produces: stdout, stderr, and
// the exit code (ADR-0002 requires all three). Each output stream is capped
// at 8 MiB: bytes beyond the cap are discarded from the Result (Truncated
// reports that clipping) but the stream itself is always drained, so the
// remote command is never backpressured by a stalled reader (CWE-770).
type Result struct {
	Stdout    string
	Stderr    string
	ExitCode  int
	Truncated bool
}

// Runner executes a single command on the remote host. It is the
// architectural seam (ADR-0008) that keeps business logic testable without
// SSH; *Client implements it.
//
// Run is for commands whose output is small and bounded by design (status
// probes, engine CLI output). File transfers — such as backup tarballs —
// must NEVER be streamed through Run/Result: outputs are capped at 8 MiB and
// buffered in memory, so a large transfer would be silently truncated or
// exhaust memory. M3 adds a dedicated streaming/SCP path per ADR-0004.
type Runner interface {
	Run(ctx context.Context, cmd string) (Result, error)
}
