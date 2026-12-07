package ssh

import (
	"context"
	"crypto/ed25519"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"

	"github.com/epiclabs-cc/ctmgr/internal/config"
)

// The keepalive tests below build the Client directly (mirroring Connect's
// construction: done channel + injected interval + started monitor loop) so
// the interval can be overridden race-free — the field is written before the
// monitor goroutine starts, never after. Connect's own wiring of the
// monitor (with the default interval) is covered structurally by
// TestConnectStartsAndStopsKeepaliveMonitor, which uses the real dial path
// over loopback TCP only — no external network — and the monitor's runtime
// start/stop behavior by TestKeepaliveMonitorStartsAndStops.

// probesChan returns a buffered channel that records keepalive probes
// non-blockingly: a test reads the count with len after the fact.
func probesChan() chan struct{} { return make(chan struct{}, 64) }

// countProbes records one probe without ever blocking the server.
func countProbes(probes chan<- struct{}) {
	select {
	case probes <- struct{}{}:
	default:
	}
}

// serveHeldSession runs a minimal real x/crypto SSH server over conn that
// behaves like a healthy OpenSSH peer for the keepalive monitor: it replies
// request-failure to every global request (counting keepalive@openssh.com
// probes via probes), accepts one session channel, approves exec, holds the
// session open for hold, then sends exit-status 0 and closes the channel.
// Handshake failures are reported via errCh.
func serveHeldSession(conn net.Conn, priv ed25519.PrivateKey, probes chan<- struct{}, hold time.Duration, errCh chan<- error) {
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
	go func() {
		for req := range reqs {
			if req.Type == keepaliveRequest {
				countProbes(probes)
			}
			if req.WantReply {
				// request-failure: exactly what OpenSSH answers for an
				// unknown global request — liveness, not success.
				_ = req.Reply(false, nil)
			}
		}
	}()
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
				// Hold the command open across several keepalive intervals.
				time.Sleep(hold)
				_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{0}))
				_ = ch.Close()
			}
		}()
	}
	errCh <- nil
}

// serveSilent runs a minimal real x/crypto SSH server over conn that
// simulates a silently dead peer: after the handshake it consumes global
// requests WITHOUT replying (so a wantReply probe blocks forever) — counting
// keepalive@openssh.com probes via probes — and rejects every channel.
// x/crypto's ServerConn does NOT auto-reply to global requests (the caller
// services the reqs channel; ssh.DiscardRequests is what replies), so this
// variant is the "sealed server" knob and needs no surgery on
// bufferedPipePair: client-side writes still succeed, only the replies
// never come — exactly like a peer whose TCP stack vanished. Errors are
// reported via errCh.
func serveSilent(conn net.Conn, priv ed25519.PrivateKey, probes chan<- struct{}, errCh chan<- error) {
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
	go func() {
		for req := range reqs {
			if req.Type == keepaliveRequest {
				countProbes(probes)
			}
			// No reply: a wantReply probe now blocks forever, which is the
			// point — the monitor must recover via its timeout path.
		}
	}()
	for newCh := range chans {
		_ = newCh.Reject(ssh.UnknownChannelType, "dead peer simulation")
	}
	errCh <- nil
}

// monitoredClient mirrors Connect's tail over an in-memory connection: a
// real Client whose keepalive interval the test controls, with the monitor
// started exactly like Connect does (field written before the goroutine
// starts, so the override is race-free).
func monitoredClient(t *testing.T, cconn ssh.Conn, chans <-chan ssh.NewChannel, reqs <-chan *ssh.Request, interval time.Duration) *Client {
	t.Helper()
	c := &Client{
		client:            ssh.NewClient(cconn, chans, reqs),
		keepaliveInterval: interval,
		done:              make(chan struct{}),
	}
	go c.keepaliveLoop()
	return c
}

func TestKeepaliveTimeoutIsThreeIntervals(t *testing.T) {
	if got := keepaliveTimeout(30 * time.Second); got != 90*time.Second {
		t.Errorf("keepaliveTimeout(30s) = %v, want 90s (3x, OpenSSH convention)", got)
	}
	if defaultKeepaliveInterval != 30*time.Second {
		t.Errorf("defaultKeepaliveInterval = %v, want 30s", defaultKeepaliveInterval)
	}
}

// TestKeepaliveDoesNotKillHealthyConnections is the regression for the
// always-on monitor: with a short injected interval, a command held open
// across several intervals still completes successfully — a request-failure
// reply proves liveness exactly like a success would, and the monitor must
// not mistake it for a dead peer.
func TestKeepaliveDoesNotKillHealthyConnections(t *testing.T) {
	before := runtime.NumGoroutine()
	_, priv := newKey(t)
	serverConn, clientConn := bufferedPipePair()
	probes := probesChan()
	errCh := make(chan error, 1)

	const hold = 150 * time.Millisecond
	const interval = 20 * time.Millisecond
	go serveHeldSession(serverConn, priv, probes, hold, errCh)

	cconn, chans, reqs, err := ssh.NewClientConn(clientConn, "127.0.0.1:22", &ssh.ClientConfig{
		User:            "ctmgr",
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
	})
	if err != nil {
		t.Fatalf("client handshake: %v", err)
	}
	c := monitoredClient(t, cconn, chans, reqs, interval)

	start := time.Now()
	res, err := c.Run(context.Background(), "held command")
	if err != nil {
		t.Fatalf("Run = %v, want success: a healthy connection must survive the monitor", err)
	}
	if res.ExitCode != 0 {
		t.Errorf("ExitCode = %d, want 0", res.ExitCode)
	}
	if elapsed := time.Since(start); elapsed < hold {
		t.Errorf("Run returned after %v, want >= the %v hold (command kept open)", elapsed, hold)
	}
	if n := len(probes); n < 2 {
		t.Errorf("counted %d keepalive probes during the hold, want >= 2 (interval %v)", n, interval)
	}
	if err := c.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
	select {
	case err := <-errCh:
		if err != nil {
			t.Errorf("server side: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Error("server did not finish tearing down")
	}
	settleGoroutines(t, before)
}

// TestConnectStartsAndStopsKeepaliveMonitor exercises the real Connect path
// (dial + handshake + monitor startup) over loopback TCP — no external
// network. The monitor's wiring is asserted structurally: the interval
// field is set (deterministically) to the default before Connect returns.
// Its runtime behavior — probes flowing while open, ceasing once closed —
// is asserted behaviorally in TestKeepaliveMonitorStartsAndStops, which can
// shorten the interval race-free via monitoredClient (the interval is
// written before the monitor goroutine starts; overriding it after Connect
// would race the loop's read). Here the default interval applies (nothing
// needs a probe within a cycle's lifetime) and settleGoroutines verifies
// Close fully stops the monitor, with no goroutine leak across several
// Connect/Close cycles.
func TestConnectStartsAndStopsKeepaliveMonitor(t *testing.T) {
	pk, priv := newKey(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	serverDone := make(chan struct{})
	t.Cleanup(func() { _ = ln.Close(); <-serverDone })
	go func() {
		defer close(serverDone)
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go serveDiscardAll(conn, priv)
		}
	}()

	// known_hosts must carry the server's key, else Connect's strict host
	// verification refuses the connection. knownhosts.Line normalizes the
	// non-default port into the [host]:port form.
	kh := filepath.Join(t.TempDir(), "known_hosts")
	if err := os.WriteFile(kh, []byte(knownhosts.Line([]string{ln.Addr().String()}, pk)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	hc := config.HostConfig{
		Address:    ln.Addr().String(),
		User:       "ctmgr",
		Key:        plaintextKey(t),
		KnownHosts: kh,
	}

	const cycles = 4
	for i := 0; i < cycles; i++ {
		before := runtime.NumGoroutine()
		c, err := Connect(context.Background(), hc)
		if err != nil {
			t.Fatalf("cycle %d: Connect = %v", i, err)
		}
		// Structural: Connect wired the monitor with the fixed default
		// interval.
		if c.keepaliveInterval != defaultKeepaliveInterval {
			t.Errorf("cycle %d: keepaliveInterval = %v, want the default %v", i, c.keepaliveInterval, defaultKeepaliveInterval)
		}
		if err := c.Close(); err != nil {
			t.Fatalf("cycle %d: Close = %v", i, err)
		}
		settleGoroutines(t, before)
	}
}

// TestKeepaliveMonitorStartsAndStops pins the monitor's start/stop behavior
// in observable effects rather than goroutine-stack contents: with a short
// race-free interval (written before the monitor goroutine starts, via
// monitoredClient), probes reach the server within a generous wait, and
// after Close the probe flow ceases for good. Stack dumps were tried and
// abandoned: a freshly `go`-created loop goroutine that has not been
// scheduled yet shows only its wrapper frame, so "the loop's name appears
// in the stacks" races its first scheduling — behavior does not.
func TestKeepaliveMonitorStartsAndStops(t *testing.T) {
	before := runtime.NumGoroutine()
	_, priv := newKey(t)
	serverConn, clientConn := bufferedPipePair()
	probes := probesChan()
	errCh := make(chan error, 1)

	go serveHeldSession(serverConn, priv, probes, 0, errCh)

	cconn, chans, reqs, err := ssh.NewClientConn(clientConn, "127.0.0.1:22", &ssh.ClientConfig{
		User:            "ctmgr",
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
	})
	if err != nil {
		t.Fatalf("client handshake: %v", err)
	}
	c := monitoredClient(t, cconn, chans, reqs, 10*time.Millisecond)

	// Started: at least one probe reaches the server within a generous
	// wait — scheduling delays, not stack contents, decide when.
	deadline := time.Now().Add(2 * time.Second)
	for len(probes) == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if len(probes) == 0 {
		t.Fatal("no keepalive probe reached the server within 2s, want the monitor running")
	}

	if err := c.Close(); err != nil {
		t.Fatalf("Close = %v", err)
	}
	settleGoroutines(t, before) // monitor and probe goroutines are gone
	// The server may still be draining a probe that was in flight when
	// Close hit; give it a moment, then freeze the count.
	time.Sleep(50 * time.Millisecond)
	stopped := len(probes)
	time.Sleep(60 * time.Millisecond) // six more intervals' worth of opportunity
	if got := len(probes); got != stopped {
		t.Errorf("probe count went from %d to %d after Close, want no further probes", stopped, got)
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

// serveDiscardAll is a healthy one-shot server for the Connect smoke test:
// it accepts no channels and replies request-failure to every global
// request (so keepalive probes are answered) until the client goes away.
func serveDiscardAll(conn net.Conn, priv ed25519.PrivateKey) {
	defer func() { _ = conn.Close() }()
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		return
	}
	scfg := &ssh.ServerConfig{NoClientAuth: true}
	scfg.AddHostKey(signer)
	sconn, chans, reqs, err := ssh.NewServerConn(conn, scfg)
	if err != nil {
		return
	}
	defer func() { _ = sconn.Close() }()
	go ssh.DiscardRequests(reqs)
	for newCh := range chans {
		_ = newCh.Reject(ssh.UnknownChannelType, "unsupported")
	}
}

// TestKeepaliveDeadPeerSelfClose covers the timeout path end-to-end over the
// in-memory buffered pipe: the sealed server never replies to the wantReply
// probe, so the monitor's timeout fires, the Client self-closes, and a
// subsequent Run returns promptly with a connection error instead of
// hanging on the half-open connection.
func TestKeepaliveDeadPeerSelfClose(t *testing.T) {
	before := runtime.NumGoroutine()
	_, priv := newKey(t)
	serverConn, clientConn := bufferedPipePair()
	probes := probesChan()
	errCh := make(chan error, 1)

	const interval = 10 * time.Millisecond
	go serveSilent(serverConn, priv, probes, errCh)

	cconn, chans, reqs, err := ssh.NewClientConn(clientConn, "127.0.0.1:22", &ssh.ClientConfig{
		User:            "ctmgr",
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
	})
	if err != nil {
		t.Fatalf("client handshake: %v", err)
	}
	c := monitoredClient(t, cconn, chans, reqs, interval)

	// Deterministic wait: the server saw a probe, so one is definitely
	// outstanding (never answered).
	select {
	case <-probes:
	case <-time.After(5 * time.Second):
		t.Fatal("no keepalive probe reached the server")
	}

	// The self-close must happen at ~3x interval; allow generous slack for
	// scheduling, but require it well under a hang.
	deadline := time.Now().Add(3 * time.Second)
	var runErr error
	for time.Now().Before(deadline) {
		if _, runErr = c.Run(context.Background(), "true"); runErr != nil {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if runErr == nil {
		t.Fatal("Run kept succeeding after the peer went silent, want the self-closed connection error")
	}
	if !strings.Contains(runErr.Error(), "open session") {
		t.Errorf("error %q is not the prompt connection failure on a self-closed client", runErr)
	}
	// Close after the self-close is a harmless no-op (idempotent).
	if err := c.Close(); err != nil {
		t.Errorf("second Close after self-close = %v, want nil", err)
	}
	select {
	case err := <-errCh:
		if err != nil {
			t.Errorf("server side: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Error("server did not finish tearing down")
	}
	settleGoroutines(t, before)
}

// TestKeepaliveCloseDuringInFlightProbe covers the select-on-done guard: a
// probe is outstanding (blocked in SendRequest against the silent server)
// when the caller calls Close. Close must close done, which stops the
// monitor and lets the probe goroutine unblock and exit — no panic, no
// leak.
func TestKeepaliveCloseDuringInFlightProbe(t *testing.T) {
	before := runtime.NumGoroutine()
	_, priv := newKey(t)
	serverConn, clientConn := bufferedPipePair()
	probes := probesChan()
	errCh := make(chan error, 1)

	go serveSilent(serverConn, priv, probes, errCh)

	cconn, chans, reqs, err := ssh.NewClientConn(clientConn, "127.0.0.1:22", &ssh.ClientConfig{
		User:            "ctmgr",
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
	})
	if err != nil {
		t.Fatalf("client handshake: %v", err)
	}
	c := monitoredClient(t, cconn, chans, reqs, 10*time.Millisecond)

	// The server saw the probe: it is in flight (blocked in SendRequest).
	select {
	case <-probes:
	case <-time.After(5 * time.Second):
		t.Fatal("no keepalive probe reached the server")
	}

	if err := c.Close(); err != nil {
		t.Errorf("Close during an in-flight probe = %v, want nil", err)
	}
	// Second Close must be an idempotent no-op, not a double-close panic.
	if err := c.Close(); err != nil {
		t.Errorf("second Close = %v, want nil", err)
	}
	select {
	case err := <-errCh:
		if err != nil {
			t.Errorf("server side: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Error("server did not finish tearing down")
	}
	settleGoroutines(t, before)
}

// TestKeepaliveSendErrorClosesClient pins the send-error path: when
// SendRequest fails outright (transport already broken), the monitor must
// self-close so operations fail promptly, without waiting for the reply
// timeout.
func TestKeepaliveSendErrorClosesClient(t *testing.T) {
	before := runtime.NumGoroutine()
	_, priv := newKey(t)
	serverConn, clientConn := bufferedPipePair()
	probes := probesChan()
	errCh := make(chan error, 1)

	go serveSilent(serverConn, priv, probes, errCh)

	cconn, chans, reqs, err := ssh.NewClientConn(clientConn, "127.0.0.1:22", &ssh.ClientConfig{
		User:            "ctmgr",
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
	})
	if err != nil {
		t.Fatalf("client handshake: %v", err)
	}
	c := monitoredClient(t, cconn, chans, reqs, 10*time.Millisecond)

	// Break the transport beneath the client: the next probe's send fails
	// outright (or the pending one already failed).
	if err := cconn.Close(); err != nil {
		t.Fatalf("breaking the transport: %v", err)
	}

	deadline := time.Now().Add(3 * time.Second)
	var runErr error
	for time.Now().Before(deadline) {
		if _, runErr = c.Run(context.Background(), "true"); runErr != nil {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if runErr == nil {
		t.Fatal("Run kept succeeding after a failed probe send, want the self-closed connection error")
	}
	if err := c.Close(); err != nil {
		t.Errorf("Close after self-close = %v, want nil", err)
	}
	select {
	case err := <-errCh:
		if err != nil {
			t.Errorf("server side: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Error("server did not finish tearing down")
	}
	settleGoroutines(t, before)
}

// TestCloseIdempotentMinimalClient pins Close's once-semantics on a bare
// test-constructed Client: no client, no monitor — double close is a
// harmless no-op that never panics.
func TestCloseIdempotentMinimalClient(t *testing.T) {
	c := &Client{done: make(chan struct{})}
	if err := c.Close(); err != nil {
		t.Errorf("first Close = %v, want nil", err)
	}
	if err := c.Close(); err != nil {
		t.Errorf("second Close = %v, want nil (idempotent)", err)
	}
	select {
	case <-c.done:
	default:
		t.Error("done not closed by Close")
	}
}
