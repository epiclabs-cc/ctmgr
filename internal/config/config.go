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
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"
)

// DefaultStacksDir is used when stacks_dir is not set in the config file.
const DefaultStacksDir = "containers"

// Backup default values, applied in normalizeAndValidate (ADR-0004, M3).
const (
	DefaultBackupDir       = "~/backups/ctmgr"
	DefaultBackupRemoteDir = "~/backups/ctmgr"
	DefaultBackupMode      = "live"
	DefaultBackupKeep      = 7
	DefaultBackupTimezone  = "local"
)

// Backup modes. ModeLive tars the stack while it keeps running; ModeStopStart
// stops the stack (docker compose stop), tars it, and brings it back up with
// verification (ADR-0004).
const (
	ModeLive      = "live"
	ModeStopStart = "stop-start"
)

// BackupConfig is the backup policy (ADR-0004): where tarballs land, the
// mode, retention on the container host, and the timezone used for tarball
// names. Zero values mean "unset" — defaults are applied by Load's
// normalizeAndValidate, and EffectiveBackup merges non-zero per-stack
// overrides over the base.
//
// Note on explicit values: a YAML `keep_remote: 0` is indistinguishable from
// an unset field (both are the zero value), so an explicit 0 is treated as
// unset and normalizes to the default 7. Per-stack overrides follow the same
// rule: 0 inherits. `mode: ""` / `timezone: ""` inherit the same way.
type BackupConfig struct {
	// Dir is the LOCAL backup directory on the control host; a leading ~ is
	// expanded locally (unlike RemoteDir, whose ~ is expanded remotely at
	// runtime — never at load time, because it must reach the remote shell
	// unexpanded).
	Dir string `yaml:"dir,omitempty"`
	// RemoteDir is the backup directory on the container host. Validated
	// against the remote-path allowlist (see ValidateRemoteDir) so it can be
	// embedded unquoted into remote commands with its leading ~ intact —
	// quoting would defeat tilde expansion (CWE-78, defense by allowlist).
	RemoteDir string `yaml:"remote_dir,omitempty"`
	// Mode is "live" (default) or "stop-start" (ADR-0004).
	Mode string `yaml:"mode,omitempty"`
	// Timezone is "local" (case-insensitive), "UTC", or an IANA zone name
	// (e.g. "Europe/Berlin"); used for the tarball name's timestamp.
	Timezone string `yaml:"timezone,omitempty"`
	// KeepRemote is how many backups per stack the container host keeps
	// (retention; the newest wins). Non-negative.
	KeepRemote int `yaml:"keep_remote,omitempty"`
}

// StackConfig is one stack's per-stack overrides; a nil Backup means "no
// override, inherit the top-level backup policy".
type StackConfig struct {
	Backup *BackupConfig `yaml:"backup,omitempty"`
}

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
	// Backup is the top-level backup policy (ADR-0004); defaults are applied
	// at load time.
	Backup BackupConfig `yaml:"backup,omitempty"`
	// Stacks maps stack names (directory names under stacks_dir) to
	// per-stack overrides. A nil map means no overrides.
	Stacks map[string]StackConfig `yaml:"stacks,omitempty"`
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
// stacks_dir is valid here because Load defaults it). It also checks the
// backup/stacks schema fields (M3): backup mode, keep_remote, timezone,
// remote_dir allowlist, and per-stack override keys. Empty/zero backup
// fields are valid here because Load defaults them — this is what lets
// internal/onboard validate an assembled-but-not-yet-written config. It
// performs NO file-existence checks and mutates nothing.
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
		if err := validateStacksDir(cfg.StacksDir); err != nil {
			return err
		}
	}
	if err := validateBackupFields("backup", cfg.Backup); err != nil {
		return err
	}
	for name, sc := range cfg.Stacks {
		if err := validateStackKey(name); err != nil {
			return err
		}
		if sc.Backup == nil {
			continue
		}
		if err := validateBackupFields("stacks."+name+".backup", *sc.Backup); err != nil {
			return err
		}
	}
	return nil
}

// validateBackupFields checks one BackupConfig's format rules. prefix is the
// YAML path of the struct ("backup" or "stacks.<name>.backup") used in error
// messages. Unset fields ("" / 0) are valid: Load defaults them, and
// EffectiveBackup treats them as "inherit".
func validateBackupFields(prefix string, b BackupConfig) error {
	if b.Mode != "" && b.Mode != ModeLive && b.Mode != ModeStopStart {
		return fmt.Errorf("%s.mode %q is invalid; use \"live\" or \"stop-start\"", prefix, b.Mode)
	}
	if b.KeepRemote < 0 {
		return fmt.Errorf("%s.keep_remote %d is negative; backups to keep must be 0 or more", prefix, b.KeepRemote)
	}
	if b.RemoteDir != "" {
		if err := ValidateRemoteDir(b.RemoteDir); err != nil {
			return fmt.Errorf("%s.remote_dir: %w", prefix, err)
		}
	}
	if b.Timezone != "" {
		if _, err := ResolveTimezone(b.Timezone); err != nil {
			return fmt.Errorf("%s.timezone: %w", prefix, err)
		}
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

	// Backup defaults (ADR-0004/M3). Zero values mean unset; note that an
	// explicit keep_remote: 0 is indistinguishable and inherits the default
	// (documented on BackupConfig).
	if c.Backup.Dir == "" {
		c.Backup.Dir = DefaultBackupDir
	}
	if c.Backup.RemoteDir == "" {
		c.Backup.RemoteDir = DefaultBackupRemoteDir
	}
	if c.Backup.Mode == "" {
		c.Backup.Mode = DefaultBackupMode
	}
	if c.Backup.KeepRemote == 0 {
		c.Backup.KeepRemote = DefaultBackupKeep
	}
	if c.Backup.Timezone == "" {
		c.Backup.Timezone = DefaultBackupTimezone
	}

	// backup.dir is a LOCAL path: expand ~ against the control host's home
	// now, so consumers get a concrete path. backup.remote_dir is a REMOTE
	// path — it must never be expanded here; the remote shell expands its ~
	// at runtime (and the allowlist keeps it shell-safe unquoted).
	dir, err := ExpandPath(c.Backup.Dir)
	if err != nil {
		return fmt.Errorf("backup.dir: %w", err)
	}
	c.Backup.Dir = dir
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
// "." and ".." segments are rejected on top: they pass the charset but
// resolve outside the intended directory tree.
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
	if rejectDotSegments(dir) {
		return fmt.Errorf("stacks_dir %q: path segments '.' and '..' are not allowed; %s", dir, stacksDirPolicy)
	}
	return nil
}

// rejectDotSegments reports whether any "/"-separated non-empty segment of
// path is "." or "..". Those segments pass the charset allowlists (dots and
// slashes are legal characters) but resolve outside the intended tree —
// "containers/../x" escapes stacks_dir, "~/../y" escapes the home directory
// — so both remote-path validators call this after the charset gate.
func rejectDotSegments(path string) bool {
	for _, seg := range strings.Split(path, "/") {
		if seg == "." || seg == ".." {
			return true
		}
	}
	return false
}

// remoteDirPolicy is the actionable fix text appended to every
// backup.remote_dir validation error. The allowlist ([A-Za-z0-9._/-]+, with
// an optional leading ~) is what makes embedding the path UNQUOTED into
// remote commands safe: quoting would defeat tilde expansion, so instead the
// charset is restricted until no shell metacharacter can exist (CWE-78,
// defense by construction — see internal/backup for the usage).
const remoteDirPolicy = "backup.remote_dir may contain only letters, digits, dot, underscore, slash, and an optional leading ~ (the container-host user's home); relative paths resolve against the remote user's home directory"

// ValidateRemoteDir keeps backup.remote_dir inside a positively allowlisted
// charset — an optional leading ~ (alone or followed by /), then
// [A-Za-z0-9._/-]+, never starting with "-" — so it can be embedded unquoted
// into remote commands with tilde expansion intact (see remoteDirPolicy).
// "." and ".." segments are rejected on top: they pass the charset but
// resolve outside the intended directory tree (e.g. "~/../y" escapes the
// home directory).
// Exported because internal/backup re-checks it before every embed: config
// validation is trusted, but the backup package must not rely on its caller
// having loaded the config through config.Load (defense in depth).
func ValidateRemoteDir(dir string) error {
	rest, hasTilde := strings.CutPrefix(dir, "~")
	if hasTilde {
		// Allow "~" alone and "~/..." but not "~user": a user-home expansion
		// is a feature we deliberately do not allowlist (who knows whose
		// home ends up holding plaintext secrets).
		if rest != "" && !strings.HasPrefix(rest, "/") {
			return fmt.Errorf("remote_dir %q: a leading ~ must stand alone or be followed by / (no ~user paths); %s", dir, remoteDirPolicy)
		}
	} else if strings.HasPrefix(dir, "-") {
		return fmt.Errorf("remote_dir %q must not start with \"-\" (a remote shell would read it as an option); %s", dir, remoteDirPolicy)
	}
	for _, r := range rest {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9',
			r == '.', r == '_', r == '/', r == '-':
			continue
		default:
			return fmt.Errorf("remote_dir %q contains %q; %s", dir, string(r), remoteDirPolicy)
		}
	}
	if rejectDotSegments(rest) {
		return fmt.Errorf("remote_dir %q: path segments '.' and '..' are not allowed; %s", dir, remoteDirPolicy)
	}
	return nil
}

// stackKeyRe is the allowlist for stacks map keys: they name a stack's
// directory under stacks_dir and are compared against (or displayed next to)
// remote-derived names, so anything outside [A-Za-z0-9._-]+ can never match
// a real stack and is rejected at load time.
var stackKeyRe = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

// validateStackKey checks a stacks map key against the stack-name allowlist.
func validateStackKey(name string) error {
	if !stackKeyRe.MatchString(name) {
		return fmt.Errorf("stacks: invalid stack name %q; stack names may contain only letters, digits, dot, underscore, dash (they must match a directory under stacks_dir)", name)
	}
	return nil
}

// tzCache caches time.LoadLocation results (and errors) per zone name, so
// repeated EffectiveBackup/ResolveTimezone calls do not re-parse the zone
// files. time.LoadLocation is stdlib — no new dependency (ADR-0001).
var tzCache sync.Map

// ResolveTimezone maps a backup.timezone value to a *time.Location:
// "local" (case-insensitive) → time.Local, "UTC" (case-insensitive) →
// time.UTC, anything else → time.LoadLocation (IANA name, e.g.
// "Europe/Berlin"). Lookups are cached. The error names the value and says
// what to use instead. Exported because internal/backup resolves the same
// value for tarball naming — one home for the rule.
func ResolveTimezone(tz string) (*time.Location, error) {
	switch strings.ToLower(tz) {
	case "local":
		return time.Local, nil
	case "utc":
		return time.UTC, nil
	case "":
		return nil, errors.New("timezone is empty; use 'local', 'UTC', or an IANA zone name")
	}
	if loc, ok := tzCache.Load(tz); ok {
		return loc.(*time.Location), nil
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return nil, fmt.Errorf("timezone %q is not a known zone; use 'local', 'UTC', or an IANA zone name (e.g. \"Europe/Berlin\")", tz)
	}
	tzCache.Store(tz, loc)
	return loc, nil
}

// EffectiveBackup returns the backup policy for stack: the top-level
// BackupConfig with any per-stack override merged over it. Unset override
// fields ("" / 0) inherit the top-level value; the result is a merged copy —
// mutating it never touches the config. The receiver is a value, so this is
// safe to call on a decoded config (call it on one that went through Load to
// also inherit the applied defaults).
func (c Config) EffectiveBackup(stack string) BackupConfig {
	merged := c.Backup
	if sc, ok := c.Stacks[stack]; ok && sc.Backup != nil {
		o := sc.Backup
		if o.Dir != "" {
			merged.Dir = o.Dir
		}
		if o.RemoteDir != "" {
			merged.RemoteDir = o.RemoteDir
		}
		if o.Mode != "" {
			merged.Mode = o.Mode
		}
		if o.Timezone != "" {
			merged.Timezone = o.Timezone
		}
		if o.KeepRemote != 0 {
			merged.KeepRemote = o.KeepRemote
		}
	}
	return merged
}

// OverrideBackupMode forces mode as the effective backup mode for EVERY
// stack in the config: the top-level backup.mode is set and every
// stacks.<name>.backup.mode override is cleared. A CLI --mode flag wins over
// any config choice, including a per-stack one. Exported so cmd applies the
// flag through the same rule the config layer owns (one home for it).
func (c *Config) OverrideBackupMode(mode string) {
	c.Backup.Mode = mode
	for name, sc := range c.Stacks {
		if sc.Backup == nil {
			continue
		}
		o := *sc.Backup
		o.Mode = ""
		sc.Backup = &o
		c.Stacks[name] = sc
	}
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
