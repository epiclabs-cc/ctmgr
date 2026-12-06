package config

import (
	"fmt"
	"net"
)

// KeyscanHint returns the exact ssh-keyscan command that will record the
// host key for address (host or host:port) into knownHostsPath. A port other
// than 22 needs `-p`, and matches the `[host]:port` form knownhosts uses to
// normalize non-default ports — so the hint actually works for a `host:2222`
// config, where a bare `ssh-keyscan <host> >> <file>` would record a key that
// never verifies. internal/config owns this helper because internal/ssh
// already imports config, and the reverse dependency would cycle.
func KeyscanHint(address, knownHostsPath string) string {
	host, port, err := net.SplitHostPort(address)
	if err != nil {
		host, port = address, "22"
	}
	if port == "22" {
		return fmt.Sprintf("ssh-keyscan %s >> %s", host, knownHostsPath)
	}
	return fmt.Sprintf("ssh-keyscan -p %s %s >> %s", port, host, knownHostsPath)
}
