package onboard

import (
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strings"

	"github.com/epiclabs-cc/ctmgr/internal/config"
	"github.com/epiclabs-cc/ctmgr/internal/ssh"
)

// GenerateKey generates a dedicated ed25519 keypair by shelling out to the
// local ssh-keygen binary (no passphrase — ctmgr v1 cannot prompt for one),
// and returns the human-readable next-steps message for the cmd layer to
// print (the ssh-copy-id install command, port-aware when the address has a
// non-default port, plus the keyscan hint, matching README wording). It
// refuses to overwrite an existing private key or .pub file.
//
// runKeygen is the injection seam for tests; nil shells out to the local
// `ssh-keygen` binary. The key comment is "ctmgr <user>@<address>" using the
// raw address as given — port included when non-standard (documented choice:
// simpler than splitting host/port, and still unique per target host).
//
// user and address may be empty (the cmd layer passes them through when no
// config exists yet): their parts are omitted from the comment, and the
// ssh-copy-id/keyscan commands carry <user>/<host> placeholders plus a note
// telling the user to complete them.
func GenerateKey(keyPath, user, address string, runKeygen func(args []string) error) (string, error) {
	resolved, err := config.ExpandPath(keyPath)
	if err != nil {
		return "", fmt.Errorf("--key path: %w", err)
	}
	for _, p := range []string{resolved, resolved + ".pub"} {
		if _, err := os.Stat(p); err == nil {
			return "", fmt.Errorf("%s already exists; refusing to overwrite; remove it first", p)
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("cannot check %s: %w", p, err)
		}
	}

	if runKeygen == nil {
		runKeygen = runLocalKeygen
	}
	args := []string{"-t", "ed25519", "-f", resolved, "-N", "", "-C", keyComment(user, address), "-q"}
	if err := runKeygen(args); err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			return "", errors.New("ssh-keygen not found; install the OpenSSH client tools (e.g. apt install openssh-client) and re-run ctmgr ssh-keygen")
		}
		return "", fmt.Errorf("ssh-keygen: %w", err)
	}

	_, port := splitHostPort(address)
	target := sshCopyIDTarget(user, address)
	// Printed paths are single-quoted (internal/ssh.QuotePOSIX) so a key
	// directory containing spaces or shell metacharacters stays copy-paste
	// safe: the printed command must do exactly what the user pastes (CWE-78
	// hygiene applied to our own output, same helper the remote side uses).
	pubQuoted := ssh.QuotePOSIX(resolved + ".pub")
	install := fmt.Sprintf("ssh-copy-id -i %s %s", pubQuoted, target)
	// config.KeyscanHint is the canonical port-aware ssh-keyscan formatter
	// (internal/ssh uses the same one): a single implementation of this
	// security-adjacent hint cannot drift between packages. An empty address
	// keeps the <host> placeholder so the config-less fallback prints a
	// complete-the-command line instead of a broken empty host.
	keyscanAddress := address
	if keyscanAddress == "" {
		keyscanAddress = "<host>"
	}
	keyscan := config.KeyscanHint(keyscanAddress, "~/.ssh/known_hosts")
	if port != 22 {
		// ssh-copy-id and ssh-keyscan take -p, not host:port.
		install = fmt.Sprintf("ssh-copy-id -i %s -p %d %s", pubQuoted, port, target)
	}

	var b strings.Builder
	fmt.Fprintf(&b, "generated ed25519 keypair:\n")
	fmt.Fprintf(&b, "  private key: %s\n", ssh.QuotePOSIX(resolved))
	fmt.Fprintf(&b, "  public key:  %s\n", pubQuoted)
	fmt.Fprintf(&b, "\nnext steps:\n")
	fmt.Fprintf(&b, "  1. install the public key on the remote host:\n       %s\n", install)
	if address == "" {
		fmt.Fprintf(&b, "     (no address is configured yet — replace the <user>/<host> placeholders,\n"+
			"     or write the config with ctmgr init and re-run ctmgr ssh-keygen)\n")
	}
	fmt.Fprintf(&b, "  2. ctmgr verifies host keys strictly — record the host key in your\n"+
		"     known_hosts before the first ctmgr run (ctmgr refuses unknown hosts\n"+
		"     by design; verify the host key out-of-band first):\n       %s\n", keyscan)
	return b.String(), nil
}

// keyComment is the ssh-keygen -C comment: "ctmgr <user>@<address>" using the
// raw address as given — port included when non-standard (documented choice:
// simpler than splitting host/port, and still unique per target host).
// Missing user/address parts are omitted (the config-less fallback).
func keyComment(user, address string) string {
	switch {
	case user != "" && address != "":
		return "ctmgr " + user + "@" + address
	case address != "":
		return "ctmgr " + address
	case user != "":
		return "ctmgr " + user
	default:
		return "ctmgr"
	}
}

// sshCopyIDTarget builds the [user@]host argument of the ssh-copy-id command.
// Missing user/address parts become <...> placeholders: when no config exists
// yet, ctmgr cannot know them, and a broken-looking command beats a silently
// wrong one.
func sshCopyIDTarget(user, address string) string {
	switch {
	case address != "" && user != "":
		return user + "@" + address
	case address != "":
		return address
	case user != "":
		return user + "@<host>"
	default:
		return "<user>@<host>"
	}
}

// runLocalKeygen shells out to the local ssh-keygen binary. Its output goes
// to stderr so ctmgr's stdout stays parseable, and -q (kept in the args
// contract) silences the ASCII-key banner. Stdin is left detached so any
// ssh-keygen prompt reads EOF and aborts instead of hanging ctmgr: -N ""
// fixes an empty passphrase and the pre-check in GenerateKey already refuses
// existing keys, so a prompt should never be reachable.
func runLocalKeygen(args []string) error {
	cmd := exec.Command("ssh-keygen", args...)
	cmd.Stdin = nil // prompts read EOF → abort, never hang waiting on the user
	cmd.Stdout = os.Stderr
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

// splitHostPort splits "host:port" into its parts; an address without a
// port (or an unbracketed oddity) is treated as a bare host on port 22.
func splitHostPort(address string) (host string, port int) {
	host, portStr, err := net.SplitHostPort(address)
	if err != nil || host == "" {
		return address, 22
	}
	var p int
	if _, err := fmt.Sscanf(portStr, "%d", &p); err != nil || p < 1 || p > 65535 {
		return address, 22
	}
	return host, p
}
