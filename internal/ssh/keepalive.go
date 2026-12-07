package ssh

import "time"

// keepaliveRequest is the OpenSSH-style global request used to probe the
// peer. Every server that either knows it (OpenSSH) or does not (x/crypto,
// which answers unknown global requests with a request-failure reply)
// responds to a wantReply probe, so any reply — success or failure — proves
// the transport is alive. Silence means the peer is (likely) gone.
const keepaliveRequest = "keepalive@openssh.com"

// defaultKeepaliveInterval is how often the connection monitor sends a
// keepalive probe. v1 has no configuration surface (review M2, deferred to
// M5): the interval is always-on and fixed.
const defaultKeepaliveInterval = 30 * time.Second

// keepaliveTimeout is how long the monitor waits for a probe reply before
// declaring the peer dead: three intervals, the OpenSSH convention
// (ClientAliveInterval/ClientAliveCountMax 3).
func keepaliveTimeout(interval time.Duration) time.Duration { return 3 * interval }

// keepaliveLoop is the connection monitor started by Connect after a
// successful handshake. Every keepaliveInterval it sends one
// keepalive@openssh.com probe with wantReply=true, in its own goroutine,
// because x/crypto's SendRequest has no context and a silent peer would
// block it forever. It then waits for the reply up to keepaliveTimeout; on
// a send error, a missing reply, or the Client being closed, it acts:
//
//   - send error or reply timeout: the peer is dead — Close unblocks the
//     still-pending probe goroutine (the mux delivers io.EOF to pending
//     global requests when the connection dies) and self-closes the
//     Client, so in-flight and future Run/Stream operations fail promptly
//     with connection errors instead of hanging on a half-open connection.
//   - done closed: the Client was closed — the loop exits, leaving any
//     in-flight probe to unblock and terminate on its own (it selects on
//     done alongside the reply channel, so it never sends on a channel
//     nobody reads and never leaks).
//
// The monitor never touches session channels, so it cannot interfere with
// concurrent Run/Stream traffic; and it holds at most one probe in flight
// at a time, since it does not return to the tick loop until the previous
// probe resolved one way or the other.
func (c *Client) keepaliveLoop() {
	interval := c.keepaliveInterval
	if interval <= 0 {
		interval = defaultKeepaliveInterval
	}
	replies := make(chan error, 1)
	for {
		select {
		case <-c.done:
			return
		case <-time.After(interval):
		}
		go c.probe(replies)
		select {
		case err := <-replies:
			if err != nil {
				// The send itself failed: the transport is already
				// reporting errors, so the connection is gone. Close
				// (idempotent) surfaces that to every operation.
				_ = c.Close()
				return
			}
		case <-c.done:
			return
		case <-time.After(keepaliveTimeout(interval)):
			// No reply within the timeout: the peer is (likely) silently
			// dead. Closing the underlying connection unblocks the
			// still-pending probe goroutine and makes every current and
			// future operation fail with a connection error.
			_ = c.Close()
			return
		}
	}
}

// probe sends one keepalive request and delivers its transport-level
// outcome to replies. It runs in its own goroutine because SendRequest has
// no context and blocks indefinitely on a silent peer; closing the
// connection (via Close) is the only way to unblock it. The select on done
// guarantees the goroutine exits once the Client is closed even if the
// monitor has already moved on, so a probe never outlives the client.
func (c *Client) probe(replies chan<- error) {
	// ok=false (a request-failure reply) still proves liveness; only a
	// transport-level err means the connection is gone.
	_, _, err := c.client.SendRequest(keepaliveRequest, true, nil)
	select {
	case replies <- err:
	case <-c.done:
	}
}
