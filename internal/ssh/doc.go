// Package ssh implements remote command execution over SSH for ctmgr.
//
// Every connection carries an always-on keepalive monitor: a
// keepalive@openssh.com probe is sent every keepaliveInterval (30s, fixed in
// v1 — no configuration surface yet, review M2). Because x/crypto's
// SendRequest has no context and can block forever on a silent peer, each
// probe runs in its own goroutine and the monitor enforces a reply timeout
// of three intervals (the OpenSSH ClientAliveCountMax convention). If no
// reply arrives in time, the peer is presumed silently dead and the Client
// closes itself, so in-flight and future operations fail promptly with
// connection errors instead of hanging on a half-open TCP connection.
// Cancellation semantics of those failed operations are unchanged: the
// caller's context still governs, and a command that already completed
// before the connection died still reports its result.
package ssh
