// Package ssh implements remote command execution over SSH for ctmgr
// (ADR-0002). The Runner interface is the mockable seam used by core logic
// and unit tests (ADR-0008); Client is the real implementation.
package ssh

import (
	"context"
	"io"
)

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

// Runner executes commands on the remote host. It is the architectural seam
// (ADR-0008) that keeps business logic testable without SSH; *Client
// implements it.
//
// Run is for commands whose output is small and bounded by design (status
// probes, engine CLI output). For file transfers — such as backup tarballs
// (ADR-0004) — use Stream instead: Run/Result cap each output stream at 8 MiB
// and buffer it in memory, so a large transfer would be silently truncated
// (a Truncated Result is an error, never partial data) or exhaust memory.
// Stream writes stdout incrementally to a caller-provided writer and never
// buffers it, which is the tarball path: create the archive on the remote
// host, then `cat` it through Stream to the local file.
type Runner interface {
	Run(ctx context.Context, cmd string) (Result, error)

	// Stream runs cmd remotely with stdout written incrementally to w.
	// stdout is never buffered in memory; stderr is captured (capped like
	// Run). Result.Truncated reports stderr clipping; large stdout is
	// expected here and never reported as truncation. Stream has no fixed
	// total-duration cap: progress (bytes flowing) is the liveness signal,
	// so on a deadline-less ctx a silent remote is cut by an idle timeout
	// instead — a slow-but-alive transfer runs as long as it needs.
	Stream(ctx context.Context, cmd string, stdout io.Writer) (Result, error)
}
