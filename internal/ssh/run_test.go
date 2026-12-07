package ssh

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"io"
	"net"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

// fakeSession is a controllable session for Run's tests: the test decides
// what Start/Wait/Close return and when Wait unblocks, with no network.
type fakeSession struct {
	onStart   func()        // optional hook, run when Start is called
	startErr  error         // what Start returns
	waitErr   error         // what Wait returns once its gate opens
	waitGate  chan struct{} // non-nil: Wait blocks until this channel is closed
	closeGate bool          // true: Wait blocks until Close is called
	stdoutW   io.Writer     // the writer Run registered
	stderrW   io.Writer     // the writer Run registered
	closed    chan struct{} // closed by Close, exactly once
}

func newFakeSession() *fakeSession {
	return &fakeSession{closed: make(chan struct{})}
}

func (f *fakeSession) Stdout(w io.Writer) { f.stdoutW = w }
func (f *fakeSession) Stderr(w io.Writer) { f.stderrW = w }

func (f *fakeSession) Start(string) error {
	if f.onStart != nil {
		f.onStart()
	}
	return f.startErr
}

func (f *fakeSession) Wait() error {
	switch {
	case f.waitGate != nil:
		<-f.waitGate
	case f.closeGate:
		<-f.closed
	}
	return f.waitErr
}

func (f *fakeSession) Close() error {
	select {
	case <-f.closed:
	default:
		close(f.closed)
	}
	return nil
}

// clientWith builds a Client whose Run uses the fake session instead of the
// x/crypto path.
func clientWith(f *fakeSession) *Client {
	return &Client{newSession: func() (session, error) { return f, nil }}
}

// runOut carries a Run outcome from the goroutine that ran it.
type runOut struct {
	res Result
	err error
}

// settleGoroutines waits until the goroutine count drops back to baseline,
// so late-exiting worker goroutines don't look like leaks.
func settleGoroutines(t *testing.T, before int) {
	t.Helper()
	for i := 0; i < 200; i++ {
		if runtime.NumGoroutine() <= before {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Errorf("goroutines did not settle: before %d, still %d", before, runtime.NumGoroutine())
}

func TestRunMapsExitErrorToExitCode(t *testing.T) {
	// An *ssh.ExitError is a Result (with ExitCode), not a Go error. The
	// fake can only build a zero status — ssh.ExitError embeds ssh.Waitmsg,
	// whose fields are unexported — so the nonzero mapping is covered
	// end-to-end by TestRunMapsRealExitStatus.
	f := newFakeSession()
	f.waitErr = &ssh.ExitError{}

	res, err := clientWith(f).Run(context.Background(), "true")
	if err != nil {
		t.Fatalf("Run = %v, want the ExitError mapped to a Result", err)
	}
	if res.ExitCode != 0 {
		t.Errorf("ExitCode = %d, want 0 (from ee.ExitStatus())", res.ExitCode)
	}
}

func TestWithDefaultTimeoutWrapsBareContext(t *testing.T) {
	// A bare Background context carries no deadline, so Run must wrap it in
	// the default run timeout; an existing deadline must pass through
	// untouched (callers running long remote operations set their own).
	if defaultRunTimeout != 5*time.Minute {
		t.Errorf("defaultRunTimeout = %v, want 5m", defaultRunTimeout)
	}

	ctx, cancel := withDefaultTimeout(context.Background())
	defer cancel()
	dl, ok := ctx.Deadline()
	if !ok {
		t.Fatal("wrapped context has no deadline, want the default run timeout")
	}
	remaining := time.Until(dl)
	if remaining <= 0 || remaining > defaultRunTimeout {
		t.Errorf("deadline in %v, want within (0, %v]", remaining, defaultRunTimeout)
	}

	existing := time.Now().Add(time.Hour)
	own, cancelOwn := context.WithDeadline(context.Background(), existing)
	defer cancelOwn()
	wrapped, cancelWrapped := withDefaultTimeout(own)
	defer cancelWrapped()
	if got, _ := wrapped.Deadline(); !got.Equal(existing) {
		t.Errorf("deadline = %v, want the caller's %v preserved", got, existing)
	}
}

func TestRunTruncatesOversizedOutput(t *testing.T) {
	// Each stream is capped at maxOutput bytes: the excess is dropped from
	// the Result, Truncated says so, and the writer keeps accepting (and
	// therefore draining) the full stream.
	t.Run("stdout beyond the cap", func(t *testing.T) {
		f := newFakeSession()
		gate := make(chan struct{})
		f.waitGate = gate
		started := make(chan struct{})
		f.onStart = func() { close(started) }

		ch := make(chan runOut, 1)
		go func() {
			res, err := clientWith(f).Run(context.Background(), "cat big")
			ch <- runOut{res, err}
		}()
		<-started
		payload := bytes.Repeat([]byte{'x'}, maxOutput+1)
		// Feed two chunks so the cap boundary is crossed mid-write.
		n1, err1 := f.stdoutW.Write(payload[:maxOutput])
		n2, err2 := f.stdoutW.Write(payload[maxOutput:])
		close(gate)

		o := <-ch
		if err1 != nil || err2 != nil {
			t.Fatalf("writes into the capped stdout: %v, %v", err1, err2)
		}
		if n1 != maxOutput || n2 != 1 {
			t.Errorf("writes accepted %d+%d bytes, want full drain (%d+1)", n1, n2, maxOutput)
		}
		if err := o.err; err != nil {
			t.Fatalf("Run = %v, want a successful result", err)
		}
		if !o.res.Truncated {
			t.Error("Truncated = false, want true (stdout clipped)")
		}
		if len(o.res.Stdout) != maxOutput {
			t.Errorf("stdout captured %d bytes, want the %d-byte cap", len(o.res.Stdout), maxOutput)
		}
	})

	t.Run("stderr truncated keeps stdout intact", func(t *testing.T) {
		f := newFakeSession()
		gate := make(chan struct{})
		f.waitGate = gate
		started := make(chan struct{})
		f.onStart = func() { close(started) }

		done := make(chan runOut, 1)
		go func() {
			res, err := clientWith(f).Run(context.Background(), "noisy")
			done <- runOut{res, err}
		}()
		<-started
		_, _ = f.stdoutW.Write([]byte("small"))
		_, _ = f.stderrW.Write(bytes.Repeat([]byte{'e'}, maxOutput+1))
		close(gate)

		o := <-done
		if o.err != nil {
			t.Fatalf("Run = %v, want success", o.err)
		}
		if !o.res.Truncated {
			t.Error("Truncated = false, want true (stderr clipped)")
		}
		if o.res.Stdout != "small" {
			t.Errorf("stdout = %q, want %q", o.res.Stdout, "small")
		}
		if len(o.res.Stderr) != maxOutput {
			t.Errorf("stderr captured %d bytes, want the %d-byte cap", len(o.res.Stderr), maxOutput)
		}
	})

	t.Run("under the cap is not truncated", func(t *testing.T) {
		f := newFakeSession()
		started := make(chan struct{})
		f.onStart = func() { close(started) }

		done := make(chan runOut, 1)
		go func() {
			res, err := clientWith(f).Run(context.Background(), "true")
			done <- runOut{res, err}
		}()
		<-started
		_, _ = f.stdoutW.Write([]byte("ok"))

		o := <-done
		if o.err != nil {
			t.Fatalf("Run = %v, want success", o.err)
		}
		if o.res.Truncated {
			t.Error("Truncated = true, want false under the cap")
		}
	})
}

func TestRunTransportErrorIncludesCommandAndStderr(t *testing.T) {
	f := newFakeSession()
	gate := make(chan struct{})
	f.waitGate = gate
	f.waitErr = errors.New("connection lost")
	started := make(chan struct{})
	f.onStart = func() { close(started) }

	ch := make(chan runOut, 1)
	go func() {
		res, err := clientWith(f).Run(context.Background(), "docker compose ps")
		ch <- runOut{res, err}
	}()
	<-started
	_, _ = io.WriteString(f.stderrW, "boom\n")
	close(gate)

	o := <-ch
	if o.err == nil {
		t.Fatal("Run = nil error, want a transport failure")
	}
	if !strings.Contains(o.err.Error(), `command "docker compose ps"`) || !strings.Contains(o.err.Error(), "connection lost") {
		t.Errorf("error %q lacks the command and the cause", o.err)
	}
	if !strings.Contains(o.err.Error(), "boom") {
		t.Errorf("error %q lacks the stderr tail", o.err)
	}
	if o.res.ExitCode != 0 {
		t.Errorf("ExitCode = %d, want 0 on a transport error", o.res.ExitCode)
	}
}

func TestRunExitMissingError(t *testing.T) {
	f := newFakeSession()
	f.waitErr = &ssh.ExitMissingError{}

	res, err := clientWith(f).Run(context.Background(), "sleep 5")
	if err == nil {
		t.Fatal("Run = nil error, want an exit-missing failure")
	}
	if !strings.Contains(err.Error(), "without an exit status") || !strings.Contains(err.Error(), `"sleep 5"`) {
		t.Errorf("error %q lacks the exit-missing context", err)
	}
	if (res != Result{}) {
		t.Errorf("res = %+v, want a Result with only stdout/stderr fields", res)
	}
}

func TestRunCancelReturnsWrappedContextError(t *testing.T) {
	// Cancel while the command is still running: the Wait goroutine unblocks
	// only via our Close, so Wait's error is an artifact of the abort — the
	// wrapped ctx error must be returned, with an empty Result.
	f := newFakeSession()
	f.closeGate = true
	f.waitErr = errors.New("session aborted by close")
	started := make(chan struct{})
	f.onStart = func() { close(started) }

	ch := make(chan runOut, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		res, err := clientWith(f).Run(ctx, "sleep 60")
		ch <- runOut{res, err}
	}()
	<-started
	cancel()

	o := <-ch
	if !errors.Is(o.err, context.Canceled) {
		t.Fatalf("Run = %v, want an error wrapping context.Canceled", o.err)
	}
	if want := `ssh: "sleep 60": context canceled`; o.err.Error() != want {
		t.Errorf("error = %q, want %q", o.err, want)
	}
	if (o.res != Result{}) {
		t.Errorf("res = %+v, want empty", o.res)
	}
}

func TestRunNoGoroutineLeak(t *testing.T) {
	t.Run("completion", func(t *testing.T) {
		before := runtime.NumGoroutine()
		f := newFakeSession() // Wait returns nil immediately
		if _, err := clientWith(f).Run(context.Background(), "true"); err != nil {
			t.Fatal(err)
		}
		settleGoroutines(t, before)
	})
	t.Run("cancellation", func(t *testing.T) {
		before := runtime.NumGoroutine()
		f := newFakeSession()
		f.closeGate = true
		f.waitErr = errors.New("session aborted by close")
		started := make(chan struct{})
		f.onStart = func() { close(started) }
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan struct{})
		go func() {
			_, _ = clientWith(f).Run(ctx, "sleep 60")
			close(done)
		}()
		<-started
		cancel()
		<-done
		settleGoroutines(t, before)
	})
}

func TestStreamWritesStdoutUnbuffered(t *testing.T) {
	// Stream must write stdout straight to the caller's writer — a tarball is
	// arbitrarily large, so buffering it (or clipping it at maxOutput) would
	// corrupt backups. A stream larger than the capture cap must arrive in
	// full, with Truncated false (only stderr clipping is ever reported).
	f := newFakeSession()
	gate := make(chan struct{})
	f.waitGate = gate
	started := make(chan struct{})
	f.onStart = func() { close(started) }

	ch := make(chan runOut, 1)
	var buf bytes.Buffer
	go func() {
		res, err := clientWith(f).Stream(context.Background(), "cat big.tar.gz", &buf)
		ch <- runOut{res, err}
	}()
	<-started
	payload := bytes.Repeat([]byte{0x1f, 0x8b}, maxOutput) // 2x maxOutput bytes
	n1, err1 := f.stdoutW.Write(payload[:maxOutput])
	n2, err2 := f.stdoutW.Write(payload[maxOutput:])
	close(gate)

	o := <-ch
	if err1 != nil || err2 != nil {
		t.Fatalf("writes into the streamed stdout failed: %v, %v", err1, err2)
	}
	if n1 != maxOutput || n2 != maxOutput {
		t.Errorf("writes accepted %d+%d bytes, want full drain (%d+%d)", n1, n2, maxOutput, maxOutput)
	}
	if o.err != nil {
		t.Fatalf("Stream = %v, want success", o.err)
	}
	if o.res.Truncated {
		t.Error("Truncated = true, want false: large stdout is not truncation on Stream")
	}
	if !bytes.Equal(buf.Bytes(), payload) {
		t.Errorf("streamed %d bytes, want the full %d", buf.Len(), len(payload))
	}
	if o.res.Stdout != "" {
		t.Errorf("Result.Stdout = %d bytes, want empty (never buffered)", len(o.res.Stdout))
	}
}

func TestStreamCapturesStderrAndTruncation(t *testing.T) {
	// stderr is captured into the capped buffer exactly like Run, and a
	// stderr overflow surfaces as Truncated=true — the caller's signal that
	// diagnostic detail was clipped. A non-zero exit stays a Result, not a
	// Go error.
	f := newFakeSession()
	gate := make(chan struct{})
	f.waitGate = gate
	started := make(chan struct{})
	f.onStart = func() { close(started) }

	ch := make(chan runOut, 1)
	var buf bytes.Buffer
	go func() {
		res, err := clientWith(f).Stream(context.Background(), "cat missing.tar.gz", &buf)
		ch <- runOut{res, err}
	}()
	<-started
	_, _ = io.WriteString(f.stdoutW, "some bytes")
	_, _ = f.stderrW.Write(bytes.Repeat([]byte{'e'}, maxOutput+1))
	close(gate)

	o := <-ch
	if o.err != nil {
		t.Fatalf("Stream = %v, want the exit failure as a Result", o.err)
	}
	if o.res.ExitCode != 0 {
		t.Errorf("ExitCode = %d, want 0 (fake Wait returned nil)", o.res.ExitCode)
	}
	if !o.res.Truncated {
		t.Error("Truncated = false, want true (stderr clipped)")
	}
	if o.res.Stdout != "" {
		t.Errorf("Result.Stdout = %q, want empty", o.res.Stdout)
	}
	if len(o.res.Stderr) != maxOutput {
		t.Errorf("stderr captured %d bytes, want the %d-byte cap", len(o.res.Stderr), maxOutput)
	}
}

func TestStreamCancelReturnsWrappedContextError(t *testing.T) {
	// Same cancellation contract as Run: the session is closed, the wrapped
	// ctx error returned, and the Result is empty.
	f := newFakeSession()
	f.closeGate = true
	f.waitErr = errors.New("session aborted by close")
	started := make(chan struct{})
	f.onStart = func() { close(started) }

	ch := make(chan runOut, 1)
	var buf bytes.Buffer
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		res, err := clientWith(f).Stream(ctx, "sleep 60", &buf)
		ch <- runOut{res, err}
	}()
	<-started
	cancel()

	o := <-ch
	if !errors.Is(o.err, context.Canceled) {
		t.Fatalf("Stream = %v, want an error wrapping context.Canceled", o.err)
	}
	if want := `ssh: "sleep 60": context canceled`; o.err.Error() != want {
		t.Errorf("error = %q, want %q", o.err, want)
	}
	if (o.res != Result{}) {
		t.Errorf("res = %+v, want empty", o.res)
	}
}

func TestStreamPrefersCompletedResultOverCancel(t *testing.T) {
	// The streamed command finishes at the instant ctx is canceled: the
	// completed result must win, deterministically, on every run.
	const iterations = 20
	for i := 0; i < iterations; i++ {
		f := newFakeSession()
		gate := make(chan struct{})
		f.waitGate = gate
		started := make(chan struct{})
		f.onStart = func() { close(started) }

		ch := make(chan runOut, 1)
		var buf bytes.Buffer
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			res, err := clientWith(f).Stream(ctx, "cat big", &buf)
			ch <- runOut{res, err}
		}()
		<-started
		cancel()
		_, _ = io.WriteString(f.stdoutW, "all done")
		close(gate)

		o := <-ch
		if o.err != nil {
			t.Fatalf("iteration %d: Stream = %v, want the completed result", i, o.err)
		}
		if buf.String() != "all done" {
			t.Errorf("iteration %d: streamed %q, want %q", i, buf.String(), "all done")
		}
	}
}

func TestStreamNilWriter(t *testing.T) {
	// A nil writer is a caller bug, not a transfer target: refuse up front.
	if _, err := clientWith(newFakeSession()).Stream(context.Background(), "cat", nil); err == nil {
		t.Fatal("Stream with a nil writer = nil error, want an error")
	}
}

// errWriter always fails with its sentinel: the caller-side "disk full".
type errWriter struct{ err error }

func (e *errWriter) Write([]byte) (int, error) { return 0, e.err }

func TestStreamIdleTimeoutDefaults(t *testing.T) {
	// Stream's idle default is 5m (the same bound Run's fixed cap used to
	// impose), and a Client built outside Connect resolves a zero field to
	// that default.
	if defaultStreamIdleTimeout != 5*time.Minute {
		t.Errorf("defaultStreamIdleTimeout = %v, want 5m", defaultStreamIdleTimeout)
	}
	c := &Client{}
	if got := c.effectiveIdleTimeout(); got != defaultStreamIdleTimeout {
		t.Errorf("zero-field Client idle timeout = %v, want the default %v", got, defaultStreamIdleTimeout)
	}
}

func TestStreamIdleTimeoutLetsSlowTransferFinish(t *testing.T) {
	// M5.2 review M3: Stream's liveness signal is progress, not a
	// wall-clock cap. With a 200ms idle timeout, a remote that delivers a
	// byte every 50ms for ~300ms must complete: the gaps never reach the
	// timeout, so the watch never fires — under the old fixed 5-minute cap
	// this shape was fine too, but a SLOW transfer (each byte 10s apart)
	// would have failed forever. The injected interval just makes the
	// point in milliseconds.
	f := newFakeSession()
	gate := make(chan struct{})
	f.waitGate = gate
	started := make(chan struct{})
	f.onStart = func() { close(started) }

	c := clientWith(f)
	c.streamIdleTimeout = 200 * time.Millisecond

	ch := make(chan runOut, 1)
	var buf bytes.Buffer
	go func() {
		res, err := c.Stream(context.Background(), "cat slow.tar.gz", &buf)
		ch <- runOut{res, err}
	}()
	<-started
	for i := 0; i < 6; i++ { // ~300ms total: 6 bytes, one every 50ms
		if _, err := f.stdoutW.Write([]byte{'x'}); err != nil {
			t.Fatalf("write %d: %v", i, err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	close(gate)

	o := <-ch
	if o.err != nil {
		t.Fatalf("Stream = %v, want success (progress keeps the idle watch quiet)", o.err)
	}
	if buf.Len() != 6 {
		t.Errorf("streamed %d bytes, want 6", buf.Len())
	}
	if o.res.Stdout != "" {
		t.Errorf("Result.Stdout = %q, want empty (never buffered)", o.res.Stdout)
	}
}

func TestStreamIdleTimeoutFiresOnStalledStream(t *testing.T) {
	// A stream that goes silent — a few bytes, then nothing, forever — must
	// be cut by the idle watch: the error names the idle timeout and the
	// command, the session is torn down, and no goroutine leaks. Silence is
	// not liveness: the original CWE-400 concern survives the cap's removal.
	before := runtime.NumGoroutine()

	f := newFakeSession()
	f.closeGate = true // Wait unblocks only via Close: a genuinely stuck session
	f.waitErr = errors.New("session aborted by close")
	started := make(chan struct{})
	f.onStart = func() { close(started) }

	c := clientWith(f)
	c.streamIdleTimeout = 200 * time.Millisecond

	ch := make(chan runOut, 1)
	var buf bytes.Buffer
	go func() {
		res, err := c.Stream(context.Background(), "cat stalled.tar.gz", &buf)
		ch <- runOut{res, err}
	}()
	<-started
	if _, err := f.stdoutW.Write([]byte("a few")); err != nil { // then silence
		t.Fatalf("write: %v", err)
	}

	began := time.Now()
	var o runOut
	select {
	case o = <-ch:
	case <-time.After(10 * c.streamIdleTimeout):
		t.Fatal("Stream did not return; the idle watch never fired")
	}
	if elapsed := time.Since(began); elapsed > 10*c.streamIdleTimeout {
		t.Errorf("Stream returned after %v, want within a few idle intervals (200ms)", elapsed)
	}
	if o.err == nil {
		t.Fatal("Stream = nil error, want the idle-timeout error")
	}
	if !strings.Contains(o.err.Error(), `ssh: "cat stalled.tar.gz": no output for 200ms (idle timeout)`) {
		t.Errorf("error = %v, want the idle-timeout error naming the command", o.err)
	}
	if (o.res != Result{}) {
		t.Errorf("res = %+v, want empty on the cancellation path", o.res)
	}
	// The existing cancellation path applied: the session was closed.
	select {
	case <-f.closed:
	default:
		t.Error("session was not closed by the idle timeout")
	}
	settleGoroutines(t, before)
}

func TestStreamCallerDeadlineSkipsIdleWatch(t *testing.T) {
	// A caller-set deadline is the hard limit and wins outright: no idle
	// monitor may fire first. A stalled stream with a 500ms caller deadline
	// and a (would-fire-at-~100ms) idle timeout must return the CALLER's
	// deadline error — proof the idle watch never started.
	f := newFakeSession()
	f.closeGate = true
	f.waitErr = errors.New("session aborted by close")
	started := make(chan struct{})
	f.onStart = func() { close(started) }

	c := clientWith(f)
	c.streamIdleTimeout = 50 * time.Millisecond

	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	ch := make(chan runOut, 1)
	var buf bytes.Buffer
	go func() {
		res, err := c.Stream(ctx, "cat stalled.tar.gz", &buf)
		ch <- runOut{res, err}
	}()
	<-started
	if _, err := f.stdoutW.Write([]byte("a few")); err != nil { // then silence
		t.Fatalf("write: %v", err)
	}

	var o runOut
	select {
	case o = <-ch:
	case <-time.After(5 * time.Second):
		t.Fatal("Stream did not return at the caller's deadline")
	}
	if !errors.Is(o.err, context.DeadlineExceeded) {
		t.Fatalf("Stream = %v, want the caller's deadline error (the idle watch must not fire)", o.err)
	}
	if strings.Contains(o.err.Error(), "idle timeout") {
		t.Errorf("error = %v, want no idle-timeout wording (no monitor on a deadline ctx)", o.err)
	}
}

func TestStreamSurfacesCallerWriteErrors(t *testing.T) {
	// The progress wrapper must be invisible on the error path: a caller
	// writer that fails (disk full) has its error surfaced unchanged — the
	// stream's liveness tracking must never mask a failing disk.
	sentinel := errors.New("disk full")
	f := newFakeSession()
	gate := make(chan struct{})
	f.waitGate = gate
	started := make(chan struct{})
	f.onStart = func() { close(started) }

	c := clientWith(f)
	ch := make(chan runOut, 1)
	go func() {
		res, err := c.Stream(context.Background(), "cat big.tar.gz", &errWriter{err: sentinel})
		ch <- runOut{res, err}
	}()
	<-started
	n, err := f.stdoutW.Write([]byte("some bytes"))
	close(gate)

	if n != 0 || !errors.Is(err, sentinel) {
		t.Errorf("write through the progress wrapper = (%d, %v), want (0, disk full) unchanged", n, err)
	}
	o := <-ch
	if o.err != nil {
		t.Fatalf("Stream = %v, want the session's own outcome (nil) — the write error belongs to the writer", o.err)
	}
}

func TestProgressWriterTracksProgressAtomically(t *testing.T) {
	// A successful write advances the liveness timestamp; a failed one is
	// not progress and must not move it.
	pw := newProgressWriter(io.Discard)
	t0 := pw.last.Load()
	if _, err := pw.Write([]byte("progress")); err != nil {
		t.Fatalf("write: %v", err)
	}
	if pw.last.Load() == t0 {
		t.Error("successful write did not advance the progress timestamp")
	}

	failing := newProgressWriter(&errWriter{err: errors.New("disk full")})
	t1 := failing.last.Load()
	if _, err := failing.Write([]byte("no progress")); err == nil {
		t.Fatal("failing writer returned nil error")
	}
	if failing.last.Load() != t1 {
		t.Error("failed write advanced the progress timestamp; a failed write is not progress")
	}
}

func TestRunPrefersCompletedResultOverCancel(t *testing.T) {
	// The command finishes at the same instant ctx is canceled: the
	// completed result must win, deterministically, on every run.
	const iterations = 20
	for i := 0; i < iterations; i++ {
		f := newFakeSession()
		gate := make(chan struct{})
		f.waitGate = gate // Wait unblocks only when the test releases it
		started := make(chan struct{})
		f.onStart = func() { close(started) }

		ch := make(chan runOut, 1)
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			res, err := clientWith(f).Run(ctx, "true")
			ch <- runOut{res, err}
		}()
		<-started // Run is past Start; the Wait goroutine is blocked
		cancel()
		// The command completes a hair after the cancellation was observed.
		_, _ = io.WriteString(f.stdoutW, "all done")
		close(gate)

		o := <-ch
		if o.err != nil {
			t.Fatalf("iteration %d: Run = %v, want the completed result", i, o.err)
		}
		if o.res.Stdout != "all done" {
			t.Errorf("iteration %d: Stdout = %q, want %q", i, o.res.Stdout, "all done")
		}
	}
}

// ---- buffered in-memory duplex conn (test-only) ----

// bufQueue is one direction of a bufferedPipePair: a mutex-protected queue
// of written chunks. Write appends and never blocks; Read blocks until data
// is available or the queue is closed (then io.EOF).
type bufQueue struct {
	mu     sync.Mutex
	cond   *sync.Cond
	buf    []byte
	closed bool
}

func newBufQueue() *bufQueue {
	q := &bufQueue{}
	q.cond = sync.NewCond(&q.mu)
	return q
}

func (q *bufQueue) write(p []byte) (int, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.closed {
		return 0, errors.New("buffered pipe: write on closed end")
	}
	q.buf = append(q.buf, p...)
	q.cond.Broadcast()
	return len(p), nil
}

func (q *bufQueue) read(p []byte) (int, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for len(q.buf) == 0 && !q.closed {
		q.cond.Wait()
	}
	if len(q.buf) == 0 {
		return 0, io.EOF
	}
	n := copy(p, q.buf)
	q.buf = q.buf[n:]
	return n, nil
}

func (q *bufQueue) closeWriter() {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.closed = true
	q.cond.Broadcast()
}

// bufferedConn is one end of a bufferedPipePair, net.Conn-compatible for
// everything the SSH handshake touches. Deadline methods are no-ops: the
// handshake under test never depends on one firing.
type bufferedConn struct {
	in, out *bufQueue // in: written by the peer; out: read by the peer
}

func (c *bufferedConn) Read(p []byte) (int, error)  { return c.in.read(p) }
func (c *bufferedConn) Write(p []byte) (int, error) { return c.out.write(p) }

func (c *bufferedConn) Close() error {
	// Close our write side: the peer's next Read returns io.EOF, and our own
	// subsequent writes fail (SSH teardown tolerates both).
	c.out.closeWriter()
	return nil
}

func (c *bufferedConn) LocalAddr() net.Addr              { return bufferedAddr{} }
func (c *bufferedConn) RemoteAddr() net.Addr             { return bufferedAddr{} }
func (c *bufferedConn) SetDeadline(time.Time) error      { return nil }
func (c *bufferedConn) SetReadDeadline(time.Time) error  { return nil }
func (c *bufferedConn) SetWriteDeadline(time.Time) error { return nil }

type bufferedAddr struct{}

func (bufferedAddr) Network() string { return "buffered" }
func (bufferedAddr) String() string  { return "buffered" }

// bufferedPipePair returns two net.Conn-compatible ends wired through
// unbounded in-memory buffers. Unlike net.Pipe — whose synchronous
// write-to-read handoff deadlocks when both ends of the SSH version
// exchange write before reading — a Write here never blocks on the peer.
func bufferedPipePair() (client, server net.Conn) {
	c2s := newBufQueue() // client writes, server reads
	s2c := newBufQueue() // server writes, client reads
	return &bufferedConn{in: s2c, out: c2s}, &bufferedConn{in: c2s, out: s2c}
}

// serveExitStatus runs a minimal real x/crypto SSH server over conn: it
// accepts one session, approves exec, sends exit-status 7, and closes the
// channel. Errors before the channel loop are reported via errCh; after
// that, client-side assertions catch any misbehavior.
func serveExitStatus(conn net.Conn, priv ed25519.PrivateKey, errCh chan<- error) {
	defer func() { _ = conn.Close() }()
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		errCh <- err
		return
	}
	scfg := &ssh.ServerConfig{NoClientAuth: true}
	scfg.AddHostKey(signer)
	sconn, chans, reqs, err := ssh.NewServerConn(conn, scfg)
	if err != nil {
		errCh <- err
		return
	}
	defer func() { _ = sconn.Close() }()
	go ssh.DiscardRequests(reqs)
	for newCh := range chans {
		if newCh.ChannelType() != "session" {
			_ = newCh.Reject(ssh.UnknownChannelType, "unsupported")
			continue
		}
		ch, chReqs, err := newCh.Accept()
		if err != nil {
			errCh <- err
			return
		}
		go func() {
			for req := range chReqs {
				if req.Type != "exec" {
					_ = req.Reply(false, nil)
					continue
				}
				_ = req.Reply(true, nil)
				_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{7}))
				_ = ch.Close()
			}
		}()
	}
	errCh <- nil
}

// TestRunMapsRealExitStatus exercises Run against a REAL x/crypto session —
// client and server both in-process over an in-memory buffered pipe, no
// network involved. It
// pins the nonzero exit mapping that fakes cannot reach: ssh.ExitError
// embeds ssh.Waitmsg, whose fields are unexported, so a genuine *ssh.ExitError
// with exit status 7 is the only way to assert Result.ExitCode == 7.
func TestRunMapsRealExitStatus(t *testing.T) {
	_, priv := newKey(t)
	serverConn, clientConn := bufferedPipePair()

	errCh := make(chan error, 1)
	go serveExitStatus(serverConn, priv, errCh)

	cconn, chans, reqs, err := ssh.NewClientConn(clientConn, "127.0.0.1:22", &ssh.ClientConfig{
		User:            "ctmgr",
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
	})
	if err != nil {
		t.Fatalf("client handshake: %v", err)
	}
	c := &Client{client: ssh.NewClient(cconn, chans, reqs)}

	res, err := c.Run(context.Background(), "exit 7")
	if err != nil {
		t.Fatalf("Run = %v, want the exit error mapped to a Result", err)
	}
	if res.ExitCode != 7 {
		t.Errorf("ExitCode = %d, want 7", res.ExitCode)
	}
	if err := c.Close(); err != nil {
		t.Errorf("client Close: %v", err)
	}
	select {
	case err := <-errCh:
		if err != nil {
			t.Errorf("server side: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Error("server did not finish tearing down")
	}
}
