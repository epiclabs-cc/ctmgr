package ssh

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"

	"github.com/epiclabs-cc/ctmgr/internal/config"
)

// connectTimeout is used when the context carries no deadline.
const connectTimeout = 10 * time.Second

// Client is the real Runner: a single SSH connection (one per Connect; each
// command invocation chain dials once) over which commands are executed.
type Client struct {
	client *ssh.Client
}

// compile-time check that Client satisfies Runner.
var _ Runner = (*Client)(nil)

// Connect dials the configured host with public-key auth and strict
// known_hosts host-key verification (no blind trust-on-first-use). The
// connect timeout comes from ctx's deadline, defaulting to 10s.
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
	return &Client{client: ssh.NewClient(cconn, chans, reqs)}, nil
}

// Run executes cmd on the remote host, capturing stdout, stderr, and the
// exit code. A non-zero exit code is a Result (with the ExitError mapped to
// ExitCode), not a Go error; transport/session failures return errors that
// include the failing command and stderr output (ADR-0002). If ctx is
// canceled, the session is closed and the ctx error returned.
func (c *Client) Run(ctx context.Context, cmd string) (Result, error) {
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	sess, err := c.client.NewSession()
	if err != nil {
		return Result{}, fmt.Errorf("ssh: open session for %q: %w", cmd, err)
	}

	var stdout, stderr bytes.Buffer
	sess.Stdout = &stdout
	sess.Stderr = &stderr

	done := make(chan struct{})
	waitErr := make(chan error, 1)
	go func() { waitErr <- sess.Run(cmd); close(done) }()

	select {
	case err := <-waitErr:
		if err == nil {
			return Result{Stdout: stdout.String(), Stderr: stderr.String()}, nil
		}
		var ee *ssh.ExitError
		if errors.As(err, &ee) {
			return Result{Stdout: stdout.String(), Stderr: stderr.String(), ExitCode: ee.ExitStatus()}, nil
		}
		var eme *ssh.ExitMissingError
		if errors.As(err, &eme) {
			return Result{Stdout: stdout.String(), Stderr: stderr.String()},
				fmt.Errorf("ssh: command %q terminated without an exit status: %w", cmd, err)
		}
		return Result{Stdout: stdout.String(), Stderr: stderr.String()},
			fmt.Errorf("ssh: command %q failed: %w; stderr: %s", cmd, err, strings.TrimSpace(stderr.String()))
	case <-ctx.Done():
		_ = sess.Close()
		<-done // reap the Wait goroutine
		return Result{}, ctx.Err()
	}
}

// Close closes the underlying SSH connection.
func (c *Client) Close() error {
	if c.client == nil {
		return nil
	}
	return c.client.Close()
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
		return nil, fmt.Errorf("ssh: cannot read known_hosts file %s: %w; fix: create it with `ssh-keyscan %s >> %s`",
			hc.KnownHosts, err, hostOnly(hc.Address), hc.KnownHosts)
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
				return fmt.Errorf("ssh: host %q is not in %s; refusing to trust an unknown host\noffending key:\n  %s %s\nfix: verify the host key out-of-band, then run:\n  ssh-keyscan %s >> %s",
					host, hc.KnownHosts, hostOnly(hc.Address), keyLine, hostOnly(hc.Address), hc.KnownHosts)
			default:
				return fmt.Errorf("ssh: host key for %q does NOT match the key in %s (possible man-in-the-middle)\noffending key:\n  %s %s\nfix: if the remote host was genuinely re-keyed, remove its stale line from %s and run:\n  ssh-keyscan %s >> %s",
					host, hc.KnownHosts, hostOnly(hc.Address), keyLine, hc.KnownHosts, hostOnly(hc.Address), hc.KnownHosts)
			}
		}
		return fmt.Errorf("ssh: host key verification failed for %q: %w", host, err)
	}, nil
}
