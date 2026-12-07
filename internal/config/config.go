// Package config loads and validates the ctmgr YAML configuration file
// (ADR-0006). Validation errors are actionable: they name the offending
// field, the config file, and the fix.
package config

import (
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// DefaultStacksDir is used when stacks_dir is not set in the config file.
const DefaultStacksDir = "containers"

// HostConfig describes the single remote host ctmgr talks to (v1).
type HostConfig struct {
	// Address is "host" or "host:port" (port 1-65535; default port 22).
	Address string `yaml:"address"`
	// User is the SSH user to connect as. Required.
	User string `yaml:"user"`
	// Key is the path to the unencrypted private SSH key. Required; ~ is expanded.
	Key string `yaml:"key"`
	// KnownHosts is the path to the known_hosts file used for host-key
	// verification. Required; ~ is expanded.
	KnownHosts string `yaml:"known_hosts"`
}

// Config is the full ctmgr configuration (v1: single host).
type Config struct {
	Host      HostConfig `yaml:"host"`
	StacksDir string     `yaml:"stacks_dir"`
}

// warnOut is where warnings are written. A variable (not a direct
// os.Stderr call) so tests can capture warnings.
var warnOut io.Writer = os.Stderr

// DefaultPath returns the default config file path,
// ~/.config/ctmgr/config.yaml, with the home directory resolved.
func DefaultPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("cannot determine home directory: %w", err)
	}
	return filepath.Join(home, ".config", "ctmgr", "config.yaml"), nil
}

// ErrEmptyConfig is wrapped into the error returned when a config file
// decodes to nothing (empty or whitespace-only). Callers that treat an
// unreadable config as "no config yet" (internal/onboard's defaults loader)
// can detect it with errors.Is and fall back.
var ErrEmptyConfig = errors.New("config file is empty; add a host section (see README)")

// Load reads, validates, and normalizes the config file at path.
//
// Decoding is strict: unknown YAML fields are errors carrying file+line
// context. After loading, the CTMGR_SSH_KEY environment variable, if set and
// non-empty, replaces host.key (so secrets never need to live in the file,
// ADR-0006).
func Load(path string) (Config, error) {
	f, err := os.Open(path)
	if err != nil {
		return Config{}, fmt.Errorf("cannot open config file: %w", err)
	}
	defer func() { _ = f.Close() }()

	cfg, err := DecodeStrict(path, f)
	if err != nil {
		return Config{}, err
	}

	if err := cfg.normalizeAndValidate(path); err != nil {
		return Config{}, fmt.Errorf("%s: %w", path, err)
	}
	return cfg, nil
}

// DecodeStrict reads a YAML config from r with the same decoding rules Load
// applies: strict field checking (unknown YAML fields are errors carrying
// file+line context) and multi-document rejection. The CTMGR_SSH_KEY
// environment variable, if set and non-empty, replaces host.key. It performs
// NO validation and NO file-existence checks — that is the caller's job —
// which is why it is exported: internal/onboard loads the config leniently
// to source command defaults before the referenced files exist.
func DecodeStrict(path string, r io.Reader) (Config, error) {
	var cfg Config
	dec := yaml.NewDecoder(r)
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil {
		if errors.Is(err, io.EOF) {
			return Config{}, fmt.Errorf("%s: %w", path, ErrEmptyConfig)
		}
		return Config{}, fmt.Errorf("%s: invalid config: %w", path, err)
	}

	// Reject multi-document YAML: only the first document would ever be used
	// and any rest silently ignored, so a second document is a config error.
	// Per spec, ANY non-EOF outcome of the second decode — including a parse
	// error inside the second document — surfaces as the multi-doc error.
	var extra Config
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return Config{}, fmt.Errorf("config contains multiple YAML documents (%s)", path)
	}

	if v := os.Getenv("CTMGR_SSH_KEY"); v != "" {
		cfg.Host.Key = v
	}
	return cfg, nil
}

// ValidateShape checks the config's format rules only: the address form
// ("host" or "host:port", no "@", no whitespace), that user / key /
// known_hosts are non-empty, and the stacks_dir allowlist (an empty
// stacks_dir is valid here because Load defaults it). It performs NO
// file-existence checks and mutates nothing, so it is safe to run on an
// assembled-but-not-yet-written config (internal/onboard) with paths that do
// not exist yet.
func ValidateShape(cfg Config) error {
	if err := validateAddress(cfg.Host.Address); err != nil {
		return err
	}
	if strings.TrimSpace(cfg.Host.User) == "" {
		return errors.New("host.user is required: the SSH user to connect as (e.g. \"ctmgr\")")
	}
	if strings.TrimSpace(cfg.Host.Key) == "" {
		return errors.New("host.key is required: path to your private SSH key (e.g. \"~/.ssh/id_ed25519\"), or set CTMGR_SSH_KEY")
	}
	if strings.TrimSpace(cfg.Host.KnownHosts) == "" {
		return errors.New("host.known_hosts is required: path to your known_hosts file (e.g. \"~/.ssh/known_hosts\"); fix: create it with ssh-keyscan <host> >> ~/.ssh/known_hosts")
	}
	if cfg.StacksDir != "" {
		return validateStacksDir(cfg.StacksDir)
	}
	return nil
}

// normalizeAndValidate applies defaults and validates every field,
// expanding ~ in paths and checking that key material exists.
func (c *Config) normalizeAndValidate(path string) error {
	// Trim before validation: an accidentally quoted " host.example.com " or
	// a stray trailing space must not turn into a phantom file path or user
	// name. (Address is validated untrimmed: any whitespace in it, leading or
	// trailing included, is rejected outright rather than silently normalized.)
	c.Host.User = strings.TrimSpace(c.Host.User)
	c.Host.Key = strings.TrimSpace(c.Host.Key)
	c.Host.KnownHosts = strings.TrimSpace(c.Host.KnownHosts)
	if err := ValidateShape(*c); err != nil {
		return err
	}
	key, err := ExpandPath(c.Host.Key)
	if err != nil {
		return fmt.Errorf("host.key: %w", err)
	}
	c.Host.Key = key
	if err := requireFile("host.key", key, "point host.key (or CTMGR_SSH_KEY) at your private SSH key"); err != nil {
		return err
	}
	warnIfWorldReadable(key)

	if c.Host.KnownHosts == "" {
		return errors.New("host.known_hosts is required: path to your known_hosts file (e.g. \"~/.ssh/known_hosts\"); fix: create it with ssh-keyscan <host> >> ~/.ssh/known_hosts")
	}
	kh, err := ExpandPath(c.Host.KnownHosts)
	if err != nil {
		return fmt.Errorf("host.known_hosts: %w", err)
	}
	c.Host.KnownHosts = kh
	if err := requireFile("host.known_hosts", kh,
		fmt.Sprintf("create it with: ssh-keyscan %s >> %s", c.Host.Address, kh)); err != nil {
		return err
	}
	warnIfGroupWorldWritable(kh)

	if c.StacksDir == "" {
		c.StacksDir = DefaultStacksDir
	}
	return nil
}

// validateAddress checks that Address is "host" or "host:port" with a valid
// port (1-65535). It also rejects user@host forms (the user belongs in
// host.user) and any whitespace, which would otherwise silently truncate or
// misroute the SSH target.
func validateAddress(addr string) error {
	if strings.TrimSpace(addr) == "" {
		return errors.New("host.address is required: the container host to connect to (e.g. \"host.example.com\" or \"host.example.com:2222\")")
	}
	if strings.Contains(addr, "@") {
		return fmt.Errorf("host.address %q contains \"@\"; put the user in host.user, not in the address", addr)
	}
	if strings.ContainsAny(addr, " \t\r\n\f\v") {
		return fmt.Errorf("host.address %q contains whitespace; use a bare host name or \"host:port\" without spaces", addr)
	}
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		// No colon at all: a bare host name is fine.
		if !strings.Contains(addr, ":") {
			return nil
		}
		return fmt.Errorf("host.address %q is malformed; use \"host\" or \"host:port\" (bracket IPv6 literals: \"[::1]:22\")", addr)
	}
	if host == "" {
		return fmt.Errorf("host.address %q is missing the host name; use \"host\" or \"host:port\"", addr)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		return fmt.Errorf("host.address %q has invalid port %q; port must be a number between 1 and 65535", addr, portStr)
	}
	return nil
}

// stacksDirPolicy is the actionable fix text appended to every stacks_dir
// validation error: it states the allowlist and how relative paths resolve.
const stacksDirPolicy = "stacks_dir may contain only letters, digits, dot, underscore, slash; relative paths resolve against the remote user's home directory"

// validateStacksDir keeps stacks_dir inside a positively allowlisted charset
// ([A-Za-z0-9._/-]+, no leading "-") so it can never smuggle shell syntax
// into the remote [ -d ... ] probe (CWE-78). ssh.QuotePOSIX is the second
// layer; this allowlist is the first — hostile values never get that far.
func validateStacksDir(dir string) error {
	if strings.TrimSpace(dir) == "" {
		return fmt.Errorf("stacks_dir is empty; set the directory that holds the compose stacks (e.g. %q); %s", DefaultStacksDir, stacksDirPolicy)
	}
	if strings.HasPrefix(dir, "-") {
		return fmt.Errorf("stacks_dir %q must not start with \"-\" (a remote shell would read it as an option); %s", dir, stacksDirPolicy)
	}
	for _, r := range dir {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9',
			r == '.', r == '_', r == '/', r == '-':
			continue
		default:
			return fmt.Errorf("stacks_dir %q contains %q; %s", dir, string(r), stacksDirPolicy)
		}
	}
	return nil
}

// ExpandPath expands a leading ~ to the user's home directory. Exported so
// other packages resolve ~ paths the same way config does.
func ExpandPath(p string) (string, error) {
	switch {
	case p == "":
		return "", errors.New("path is empty")
	case p == "~":
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("cannot expand ~: %w", err)
		}
		return home, nil
	case strings.HasPrefix(p, "~/"):
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("cannot expand ~ in %q: %w", p, err)
		}
		return filepath.Join(home, p[2:]), nil
	default:
		return p, nil
	}
}

// requireFile errors unless path exists as a file, with an actionable message
// naming the field, the path, and the fix.
func requireFile(field, path, fix string) error {
	fi, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("%s: cannot read %q: %w; fix: %s", field, path, err, fix)
	}
	if fi.IsDir() {
		return fmt.Errorf("%s: %q is a directory, not a file; fix: %s", field, path, fix)
	}
	return nil
}

// warnIfWorldReadable warns (to stderr, non-fatal) when a key file is
// group- or world-readable.
func warnIfWorldReadable(path string) {
	fi, err := os.Stat(path)
	if err != nil {
		return
	}
	if perm := fi.Mode().Perm(); perm&0o077 != 0 {
		_, _ = fmt.Fprintf(warnOut, "warning: SSH key %s is group/world-readable (mode %04o); fix: chmod 600 %s\n", path, perm, path)
	}
}

// warnIfGroupWorldWritable warns (to stderr, non-fatal) when the known_hosts
// file is group- or world-writable: anything with write access can replace
// host keys, so host-key verification is only as strong as this file.
func warnIfGroupWorldWritable(path string) {
	fi, err := os.Stat(path)
	if err != nil {
		return
	}
	if perm := fi.Mode().Perm(); perm&0o022 != 0 {
		_, _ = fmt.Fprintf(warnOut, "warning: known_hosts %s is group/world-writable (mode %04o); host-key verification is only as strong as this file; fix: chmod 600 %s\n", path, perm, path)
	}
}
