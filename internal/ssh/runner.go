// Package ssh implements remote command execution over SSH for ctmgr
// (ADR-0002). The Runner interface is the mockable seam used by core logic
// and unit tests (ADR-0008); Client is the real implementation.
package ssh

import "context"

// Result captures everything a remote command produces: stdout, stderr, and
// the exit code (ADR-0002 requires all three).
type Result struct {
	Stdout   string
	Stderr   string
	ExitCode int
}

// Runner executes a single command on the remote host. It is the
// architectural seam (ADR-0008) that keeps business logic testable without
// SSH; *Client implements it.
type Runner interface {
	Run(ctx context.Context, cmd string) (Result, error)
}
