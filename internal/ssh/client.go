package ssh

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"

	"github.com/epiclabs-cc/ctmgr/internal/config"
)

// connectTimeout is used when the context carries no deadline.
const connectTimeout = 10 * time.Second

// defaultRunTimeout bounds Run when the caller's context carries no deadline,
// so a hung remote command invoked with a bare Background context cannot
// block forever. It applies to Run only (quick commands): Stream is exempt —
// a long transfer is legitimate, and its liveness signal is progress, not a
// wall-clock cap (see defaultStreamIdleTimeout). Callers running long remote
// operations (M2/M3 backups) must set their own ctx deadline, which then
// takes precedence.
const defaultRunTimeout = 5 * time.Minute

// defaultStreamIdleTimeout is Stream's liveness bound: when no stdout byte
// arrives for this long, the remote is presumed stalled and the stream is
// canceled — a silent remote still cannot hang the caller forever (the
// CWE-400 concern Run's fixed timeout answers), while a slow-but-alive
// transfer runs as long as it keeps making progress. Connect sets it on
// every Client; tests may override the field to inject a tiny interval.
// Callers wanting a hard total limit set their own ctx deadline.
const defaultStreamIdleTimeout = 5 * time.Minute

// maxOutput caps each captured stream at 8 MiB (CWE-770): beyond the cap the
// bytes are discarded from the Result, but the stream is always drained so a
// voluminous remote command is never backpressured by a stalled reader.
const maxOutput = 8 << 20

// withDefaultTimeout returns ctx unchanged (with a no-op cancel) if it
// already carries a deadline; otherwise it wraps it in a defaultRunTimeout
// deadline so a hung command invoked with a bare Background context cannot
// block forever. The returned cancel must be called (defer) by the caller in
// either case.
func withDefaultTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	if _, ok := ctx.Deadline(); ok {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, defaultRunTimeout)
}

// Client is the real Runner: a single SSH connection (one per Connect; each
// command invocation chain dials once) over which commands are executed.
type Client struct {
	client *ssh.Client
	// newSession opens a session for Run. Nil selects the real x/crypto
	// path; tests inject a fake here so Run's concurrency-sensitive logic
	// can be exercised offline (ADR-0008).
	newSession func() (session, error)

	// keepaliveInterval is how often the connection monitor probes the
	// peer. Connect sets defaultKeepaliveInterval; tests may override it
	// before the monitor goroutine starts. Always-on, no config surface
	// in v1 (review M2).
	keepaliveInterval time.Duration
	// streamIdleTimeout is Stream's idle timeout: the stream is canceled
	// when no stdout byte has arrived for this long. Connect sets
	// defaultStreamIdleTimeout; tests may override it before the stream
	// starts. A zero value (Clients built outside Connect) resolves to the
	// default (see effectiveIdleTimeout).
	streamIdleTimeout time.Duration
	// done is closed exactly once, by Close, to stop the keepalive monitor
	// and any in-flight probe goroutine. Tests that build a Client directly
	// without Connect leave it nil; such a Client has no monitor.
	done chan struct{}
	// closeOnce makes Close idempotent and safe to call from both the
	// caller and the keepalive monitor's dead-peer path.
	closeOnce sync.Once
	closeErr  error
}

// session is the slice of *ssh.Session that Run needs, expressed as methods
// so unit tests can fake the remote side without a network. Stdout and
// Stderr are setters because *ssh.Session exposes them as fields; the
// adapter below bridges the two.
type session interface {
	Stdout(w io.Writer)
	Stderr(w io.Writer)
	Start(cmd string) error
	Wait() error
	Close() error
}

// sshSession adapts a real *ssh.Session to the session seam.
type sshSession struct{ s *ssh.Session }

func (a sshSession) Stdout(w io.Writer)     { a.s.Stdout = w }
func (a sshSession) Stderr(w io.Writer)     { a.s.Stderr = w }
func (a sshSession) Start(cmd string) error { return a.s.Start(cmd) }
func (a sshSession) Wait() error            { return a.s.Wait() }
func (a sshSession) Close() error           { return a.s.Close() }

// compile-time check that Client satisfies Runner.
var _ Runner = (*Client)(nil)

// Connect dials the configured host with public-key auth and strict
// known_hosts host-key verification (no blind trust-on-first-use). The
// connect timeout comes from ctx's deadline, defaulting to 10s. After a
// successful handshake it starts the always-on keepalive monitor, which
// probes the peer every keepaliveInterval (30s, fixed in v1) and
// self-closes the Client if the peer goes silently dead (see
// keepaliveLoop); until then the only signal was a hung half-open TCP
// connection.
func Connect(ctx context.Context, hc config.HostConfig) (*Client, error) {
	keyBytes, err := os.ReadFile(hc.Key)
	if err != nil {
		return nil, fmt.Errorf("ssh: cannot read private key %s: %w", hc.Key, err)
	}
	signer, err := ssh.ParsePrivateKey(keyBytes)
	if err != nil {
		var perr *ssh.PassphraseMissingError
		if errors.As(err, &perr) {
			return nil, fmt.Errorf("ssh: key %s is passphrase-protected; ctmgr v1 cannot prompt for passphrases; fix: decrypt the key once with `ssh-keygen -p -f %s` (press enter for an empty new passphrase) or point host.key / CTMGR_SSH_KEY at an unencrypted key", hc.Key, hc.Key)
		}
		return nil, fmt.Errorf("ssh: cannot parse private key %s: %w", hc.Key, err)
	}

	cb, err := hostKeyCallback(hc)
	if err != nil {
		return nil, err
	}

	host, port := hostPort(hc.Address)
	addr := net.JoinHostPort(host, port)

	// Fail fast on an already-expired context: handing the dialer an expired
	// deadline would surface as a negative (i.e. unlimited) timeout instead
	// of the immediate cancellation the caller asked for (CWE-400).
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("ssh: connect to %s: %w", hc.Address, err)
	}

	// Dial with DialContext so cancellation mid-dial aborts immediately, and
	// bound the whole SSH handshake (KEX + auth) by the context deadline:
	// ssh.Dial's Timeout only bounds the TCP dial, so a stalled handshake
	// would otherwise hang forever.
	d := &net.Dialer{Timeout: connectTimeout}
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("ssh: cannot connect to %s@%s:%s: %w", hc.User, host, port, err)
	}
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}
	cconn, chans, reqs, err := ssh.NewClientConn(conn, addr, &ssh.ClientConfig{
		User:            hc.User,
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(signer)},
		HostKeyCallback: cb,
	})
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("ssh: cannot connect to %s@%s:%s: %w", hc.User, host, port, err)
	}
	// Handshake done: clear the deadline so normal command traffic is not
	// cut off by it.
	_ = conn.SetDeadline(time.Time{})
	c := &Client{
		client:            ssh.NewClient(cconn, chans, reqs),
		keepaliveInterval: defaultKeepaliveInterval,
		streamIdleTimeout: defaultStreamIdleTimeout,
		done:              make(chan struct{}),
	}
	go c.keepaliveLoop()
	return c, nil
}

// Run executes cmd on the remote host, capturing stdout, stderr, and the
// exit code. A non-zero exit code is a Result (with the ExitError mapped to
// ExitCode), not a Go error; transport/session failures return errors that
// include the failing command and stderr output (ADR-0002). If ctx is
// canceled, the session is closed and the ctx error returned — unless the
// command already finished at cancel time, whose result then wins.
//
// When ctx carries no deadline, Run applies a default 5-minute timeout so a
// hung command invoked with a bare Background context cannot block forever;
// callers running long remote operations must set their own ctx deadline,
// which takes precedence. Stream is exempt from this fixed cap: its
// liveness signal is progress, not total duration (see Stream). Each
// captured stream is capped at 8 MiB (see Result.Truncated); file transfers
// must use Stream (Runner's doc comment, ADR-0004), never Run.
func (c *Client) Run(ctx context.Context, cmd string) (Result, error) {
	ctx, cancelRun := withDefaultTimeout(ctx)
	defer cancelRun()
	var stdout, stderr cappedBuffer
	return c.exec(ctx, cmd, &stdout, &stderr)
}

// Stream runs cmd remotely with stdout written incrementally to w: stdout is
// never buffered in memory (it may be arbitrarily large — a backup tarball,
// ADR-0004), while stderr is captured into the usual capped buffer and
// Result.Truncated reports stderr clipping. The semantics otherwise mirror
// Run: a non-zero exit code is a Result, transport failures carry the
// command and stderr, and cancellation closes the session and returns the
// wrapped ctx error — unless the command already finished, whose result then
// wins. The returned Result's Stdout is always empty: the bytes went to w.
//
// Stream is exempt from Run's fixed 5-minute default: a transfer's total
// duration is unbounded, and progress — bytes flowing to w — is the
// liveness signal. When ctx carries no deadline, Stream watches for
// progress instead: if no stdout byte arrives for streamIdleTimeout (5m,
// fixed in v1), the stream is canceled and the error names the idle
// timeout, so a silent remote cannot hang the caller forever (CWE-400)
// while a slow-but-alive transfer runs as long as it keeps making progress.
// Callers wanting a hard total limit set their own ctx deadline, which then
// wins outright and disables the idle watch.
func (c *Client) Stream(ctx context.Context, cmd string, stdout io.Writer) (Result, error) {
	if stdout == nil {
		return Result{}, fmt.Errorf("ssh: stream %q: nil stdout writer", cmd)
	}
	var stderr cappedBuffer
	if _, ok := ctx.Deadline(); ok {
		// The caller set a deadline: their choice is the hard limit and
		// wins outright — an idle watch could only ever fire second, so
		// none is started.
		return c.exec(ctx, cmd, stdout, &stderr)
	}
	return c.streamIdleWatched(ctx, cmd, stdout, &stderr)
}

// progressWriter tracks the time of the last successful Write, so the idle
// monitor can tell a slow stream from a stalled one. x/crypto's stdout copy
// goroutine writes sequentially (one Write at a time), so the write path
// needs no lock; the monitor reads the timestamp atomically (sync/atomic).
// The wrapped writer's errors surface unchanged — progress tracking must
// never mask a failing disk.
type progressWriter struct {
	w    io.Writer
	last atomic.Int64 // unix nanos of the last successful Write
}

func newProgressWriter(w io.Writer) *progressWriter {
	p := &progressWriter{w: w}
	p.last.Store(time.Now().UnixNano())
	return p
}

func (p *progressWriter) Write(b []byte) (int, error) {
	n, err := p.w.Write(b)
	if err == nil {
		p.last.Store(time.Now().UnixNano())
	}
	return n, err
}

// effectiveIdleTimeout resolves the stream idle timeout for Clients built
// outside Connect (tests): a zero field means the default.
func (c *Client) effectiveIdleTimeout() time.Duration {
	if c.streamIdleTimeout <= 0 {
		return defaultStreamIdleTimeout
	}
	return c.streamIdleTimeout
}

// streamIdleWatched is Stream's deadline-less path: stdout is wrapped in a
// progress writer and a monitor goroutine — started with the stream,
// joined before Stream returns — cancels the derived context when no byte
// has arrived for the idle timeout. The cancel goes through the usual
// cancellation path (session closed, Wait goroutine reaped, completed
// result still preferred), and the returned error names the real cause
// instead of a bare "context canceled". A stream that never delivers a
// byte is caught by the first idle check too: silence is not liveness.
func (c *Client) streamIdleWatched(ctx context.Context, cmd string, stdout io.Writer, stderr *cappedBuffer) (Result, error) {
	idle := c.effectiveIdleTimeout()
	pw := newProgressWriter(stdout)
	runCtx, cancel := context.WithCancel(ctx)
	fired := make(chan struct{}) // closed iff the monitor canceled for idleness
	monitorDone := make(chan struct{})
	go func() {
		defer close(monitorDone)
		tick := idle / 2
		if tick <= 0 {
			tick = time.Millisecond
		}
		t := time.NewTicker(tick)
		defer t.Stop()
		for {
			select {
			case <-runCtx.Done():
				return
			case <-t.C:
				if time.Since(time.Unix(0, pw.last.Load())) > idle {
					close(fired)
					cancel()
					return
				}
			}
		}
	}()

	res, err := c.exec(runCtx, cmd, pw, stderr)
	cancel()
	<-monitorDone
	select {
	case <-fired:
		// The idle watch canceled the stream and the command did not
		// complete on its own (the completed-result-preferred rule leaves
		// err nil there): name the situation. A concurrently canceled
		// caller ctx keeps the caller's own error instead.
		if err != nil && ctx.Err() == nil {
			err = fmt.Errorf("ssh: %q: no output for %s (idle timeout)", cmd, idle)
		}
	default:
	}
	return res, err
}

// exec is the shared execution path of Run and Stream: it starts cmd with
// stdout written to stdoutW and stderr captured into stderrCap, then awaits
// completion with the shared cancellation/reaping semantics. Callers pass
// their own capture choice AND their own context discipline: Run wraps a
// deadline-less ctx in defaultRunTimeout, Stream passes either the caller's
// deadline or its idle-watched derived context (see streamIdleWatched).
func (c *Client) exec(ctx context.Context, cmd string, stdoutW io.Writer, stderrCap *cappedBuffer) (Result, error) {
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	newSession := c.newSession
	if newSession == nil {
		newSession = func() (session, error) {
			s, err := c.client.NewSession()
			if err != nil {
				return nil, err
			}
			return sshSession{s}, nil
		}
	}
	sess, err := newSession()
	if err != nil {
		return Result{}, fmt.Errorf("ssh: open session for %q: %w", cmd, err)
	}

	sess.Stdout(stdoutW)
	sess.Stderr(stderrCap)
	if err := sess.Start(cmd); err != nil {
		_ = sess.Close()
		return Result{}, fmt.Errorf("ssh: start %q: %w", cmd, err)
	}

	// Buffered: the Wait goroutine always completes its send (even on the
	// cancellation path, once the session is closed), so it never leaks.
	done := make(chan error, 1)
	go func() { done <- sess.Wait() }()

	waitErr, canceled := awaitSession(ctx, sess, done)
	if canceled {
		return Result{}, fmt.Errorf("ssh: %q: %w", cmd, ctx.Err())
	}
	return commandResult(cmd, stdoutAsBuffer(stdoutW), stderrCap, waitErr)
}

// stdoutAsBuffer returns stdoutW as the *cappedBuffer it was registered with,
// or nil when it is not a cappedBuffer (Stream's caller-provided writer):
// commandResult only harvests captured stdout when there is one.
func stdoutAsBuffer(w io.Writer) *cappedBuffer {
	if buf, ok := w.(*cappedBuffer); ok {
		return buf
	}
	return nil
}

// awaitSession drives the completion/cancellation select shared by every
// execution path (Run, Stream). It waits for the session's Wait goroutine or
// for ctx cancellation, applying the completed-result-preferred-over-cancel
// rule (review L2): a command that already finished at cancel time wins. On
// genuine cancellation it closes the session — which unblocks the Wait
// goroutine — reaps it, and reports canceled=true so the caller returns the
// wrapped ctx error; a Wait that had already delivered an exit status (or
// nil) counts as completed, not canceled.
func awaitSession(ctx context.Context, sess session, done <-chan error) (waitErr error, canceled bool) {
	select {
	case waitErr = <-done:
		return waitErr, false
	case <-ctx.Done():
		// Prefer a result that already finished over the cancellation: at
		// cancel time the command may have completed a hair earlier, and its
		// outcome beats "context canceled" (review L2).
		select {
		case waitErr = <-done:
			return waitErr, false
		default:
		}
		_ = sess.Close()
		// Reap the Wait goroutine: after Close it always returns.
		waitErr = <-done
		// Second chance: the command may genuinely have finished between the
		// cancellation and the close — that is, Wait returned nil (exit 0) or
		// an exit status it had already received. Anything else (typically the
		// *ssh.ExitMissingError caused by our own Close) means the command
		// did NOT finish, so the cancellation stands.
		if waitErr == nil || isExitStatus(waitErr) {
			return waitErr, false
		}
		return waitErr, true
	}
}

// isExitStatus reports whether err is (or wraps) an *ssh.ExitError — i.e.
// the remote command ran to completion and its exit status was delivered.
// It decides, on the cancellation path, whether a completed result should
// win over the cancellation.
func isExitStatus(err error) bool {
	var ee *ssh.ExitError
	return errors.As(err, &ee)
}

// cappedBuffer captures an output stream up to maxOutput bytes. Bytes beyond
// the cap are discarded (CWE-770), but Write always accepts the full slice —
// claiming success and dropping the excess keeps the SSH channel draining, so
// the remote command is never backpressured by a stalled reader. Truncated
// records whether anything was dropped.
type cappedBuffer struct {
	buf       bytes.Buffer
	Truncated bool
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	if room := maxOutput - c.buf.Len(); room > 0 {
		if room >= len(p) {
			c.buf.Write(p)
			return len(p), nil
		}
		c.buf.Write(p[:room])
	}
	c.Truncated = true
	return len(p), nil
}

// String returns the captured bytes (up to the 8 MiB cap).
func (c *cappedBuffer) String() string { return c.buf.String() }

// commandResult maps a finished Wait error to a Result (ADR-0002): nil is
// success; *ssh.ExitError maps to ExitCode (a non-zero exit is a Result, not
// a Go error); anything else is a failure whose error carries the command
// and the remote stderr. stdout may be nil (Stream does not capture stdout;
// the bytes went to the caller's writer) and is then left out of the Result.
func commandResult(cmd string, stdout, stderr *cappedBuffer, err error) (Result, error) {
	res := Result{Stderr: stderr.String()}
	if stdout != nil {
		res.Stdout = stdout.String()
	}
	if stdout != nil && stdout.Truncated {
		res.Truncated = true
	}
	if stderr.Truncated {
		res.Truncated = true
	}
	if err == nil {
		return res, nil
	}
	var ee *ssh.ExitError
	if errors.As(err, &ee) {
		res.ExitCode = ee.ExitStatus()
		return res, nil
	}
	var eme *ssh.ExitMissingError
	if errors.As(err, &eme) {
		return res, fmt.Errorf("ssh: command %q terminated without an exit status: %w", cmd, err)
	}
	return res, fmt.Errorf("ssh: command %q failed: %w; stderr: %s", cmd, err, strings.TrimSpace(res.Stderr))
}

// Close closes the underlying SSH connection and stops the keepalive
// monitor. It is idempotent (safe to call more than once) and safe to call
// from the monitor itself on the dead-peer path: the first call closes the
// done channel — unblocking the monitor and any in-flight probe goroutine —
// and closes the connection, so in-flight Run/Stream operations return
// promptly with connection errors; later calls return the first result.
func (c *Client) Close() error {
	c.closeOnce.Do(func() {
		if c.done != nil {
			close(c.done)
		}
		if c.client != nil {
			c.closeErr = c.client.Close()
		}
	})
	return c.closeErr
}

// hostPort splits "host" or "host:port" into its parts, defaulting the port
// to 22.
func hostPort(addr string) (string, string) {
	if h, p, err := net.SplitHostPort(addr); err == nil {
		return h, p
	}
	return addr, "22"
}

// hostOnly returns the host part of an "host[:port]" address, for use in
// hints and error messages.
func hostOnly(addr string) string {
	h, _ := hostPort(addr)
	return h
}

// hostKeyCallback returns an ssh.HostKeyCallback that verifies strictly
// against the configured known_hosts file. Unknown and mismatched hosts are
// hard errors whose message prints the offending key line and the
// ssh-keyscan fix — never silent trust-on-first-use.
func hostKeyCallback(hc config.HostConfig) (ssh.HostKeyCallback, error) {
	kh, err := knownhosts.New(hc.KnownHosts)
	if err != nil {
		return nil, fmt.Errorf("ssh: cannot read known_hosts file %s: %w; fix: create it with `%s`",
			hc.KnownHosts, err, config.KeyscanHint(hc.Address, hc.KnownHosts))
	}
	return func(host string, remote net.Addr, key ssh.PublicKey) error {
		err := kh(host, remote, key)
		if err == nil {
			return nil
		}
		var kerr *knownhosts.KeyError
		if errors.As(err, &kerr) {
			keyLine := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key)))
			switch {
			case len(kerr.Want) == 0:
				return fmt.Errorf("ssh: host %q is not in %s; refusing to trust an unknown host\noffending key:\n  %s %s\nfix: verify the host key out-of-band, then run:\n  %s",
					host, hc.KnownHosts, hostOnly(hc.Address), keyLine, config.KeyscanHint(hc.Address, hc.KnownHosts))
			default:
				return fmt.Errorf("ssh: host key for %q does NOT match the key in %s (possible man-in-the-middle)\noffending key:\n  %s %s\nfix: if the remote host was genuinely re-keyed, remove its stale line from %s and run:\n  %s",
					host, hc.KnownHosts, hostOnly(hc.Address), keyLine, hc.KnownHosts, config.KeyscanHint(hc.Address, hc.KnownHosts))
			}
		}
		return fmt.Errorf("ssh: host key verification failed for %q: %w", host, err)
	}, nil
}
