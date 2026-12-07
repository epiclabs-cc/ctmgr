package onboard

import (
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strings"

	"github.com/epiclabs-cc/ctmgr/internal/config"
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
	args := []string{"-t", "ed25519", "-f", resolved, "-N", "", "-C", fmt.Sprintf("ctmgr %s@%s", user, address)}
	if err := runKeygen(args); err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			return "", errors.New("ssh-keygen not found; install the OpenSSH client tools (e.g. apt install openssh-client) and re-run ctmgr ssh-keygen")
		}
		return "", fmt.Errorf("ssh-keygen: %w", err)
	}

	host, port := splitHostPort(address)
	install := fmt.Sprintf("ssh-copy-id -i %s.pub %s@%s", resolved, user, address)
	keyscan := fmt.Sprintf("ssh-keyscan %s >> ~/.ssh/known_hosts", host)
	if port != 22 {
		// ssh-copy-id and ssh-keyscan take -p, not host:port.
		install = fmt.Sprintf("ssh-copy-id -i %s.pub -p %d %s@%s", resolved, port, user, host)
		keyscan = fmt.Sprintf("ssh-keyscan -p %d %s >> ~/.ssh/known_hosts", port, host)
	}

	var b strings.Builder
	fmt.Fprintf(&b, "generated ed25519 keypair:\n")
	fmt.Fprintf(&b, "  private key: %s\n", resolved)
	fmt.Fprintf(&b, "  public key:  %s.pub\n", resolved)
	fmt.Fprintf(&b, "\nnext steps:\n")
	fmt.Fprintf(&b, "  1. install the public key on the remote host:\n       %s\n", install)
	fmt.Fprintf(&b, "  2. ctmgr verifies host keys strictly — record the host key in your\n"+
		"     known_hosts before the first ctmgr run (ctmgr refuses unknown hosts\n"+
		"     by design; verify the host key out-of-band first):\n       %s\n", keyscan)
	return b.String(), nil
}

// runLocalKeygen shells out to the local ssh-keygen binary. Its output goes
// to stderr so ctmgr's stdout stays parseable; the binary prompts for
// nothing because -N "" fixes an empty passphrase.
func runLocalKeygen(args []string) error {
	cmd := exec.Command("ssh-keygen", args...)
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
