// Package config loads and validates the ctmgr YAML configuration file
// (ADR-0006). Validation errors are actionable: they name the offending
// field, the config file, and the fix.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"
)

// DefaultStacksDir is used when stacks_dir is not set in the config file.
const DefaultStacksDir = "containers"

// DefaultHostName is the host name `ctmgr init` scaffolds when none is given
// (ADR-0012): the single entry of the written hosts: map. It matches the
// legacy implicit name, so a freshly scaffolded single-host config keeps
// behaving like the v0.1 default host.
const DefaultHostName = "default"

// Backup default values, applied in normalizeAndValidate (ADR-0004, M3).
const (
	DefaultBackupDir       = "~/backups/ctmgr"
	DefaultBackupRemoteDir = "~/backups/ctmgr"
	DefaultBackupMode      = "live"
	DefaultBackupKeep      = 7
	DefaultBackupTimezone  = "local"
)

// Serve defaults (ADR-0013): where the daemon's SQLite database lives (a
// LOCAL path, ~ expanded at load) and what address it listens on (loopback:
// exposing the dashboard beyond localhost is a reverse-proxy decision,
// documented loudly in the deployment guide).
const (
	DefaultServeDB     = "~/.local/share/ctmgr/ctmgr.db"
	DefaultServeListen = "127.0.0.1:8080"
)

// RelWatchConfig is the optional RelWatch read-integration (ADR-0013):
// when URL is set, the dashboard/API gain an AVAILABLE column fed by
// RelWatch's JSON API (ctmgr consumes, never duplicates). Token is the
// optional bearer token for the RelWatch endpoint. An unreachable or
// unconfigured RelWatch degrades the AVAILABLE field to ABSENT — never an
// error, never a blocker.
type RelWatchConfig struct {
	URL   string `yaml:"url,omitempty"`
	Token string `yaml:"token,omitempty"`
}

// ServeConfig is the optional daemon configuration (ADR-0013). Zero values
// mean "unset" — DB and Listen defaults are applied by Load's
// normalizeAndValidate (and by LoadServe, the lenient loader). DB is a
// LOCAL path with a leading ~ expanded locally; Listen is "host:port" with
// port 1–65535 and a non-empty host.
type ServeConfig struct {
	// DB is the SQLite database file the daemon (and the user-management
	// CLI commands) open. Defaults to DefaultServeDB.
	DB string `yaml:"db,omitempty"`
	// Listen is the address the daemon binds. Defaults to DefaultServeListen
	// (loopback — TLS is the reverse proxy's job, ADR-0013).
	Listen string `yaml:"listen,omitempty"`
	// AllowedHosts is the optional Host-header allowlist beyond the
	// defaults (the loopback names and the configured listen host — see
	// server.allowedHost). Each entry is a host name (optionally with a
	// ":port", charset [A-Za-z0-9._:-]+ — no scheme, no path) or a CIDR
	// prefix ("192.168.1.0/24", v4 or v6). A CIDR entry matches
	// IP-literal Host headers only — the direct, browse-by-IP posture; a
	// domain Host needs the domain itself as an entry (the guard does no
	// DNS resolution: that is the DNS-rebinding defense, review H1).
	// Empty list = the default set. When the daemon is deliberately
	// exposed via a reverse proxy, the proxy must FORWARD the original
	// Host header, or the operator must add the proxied host name here —
	// otherwise every request whose Host does not match is answered 421
	// (the DNS-rebinding guard, review H1).
	AllowedHosts []string `yaml:"allowed_hosts,omitempty"`
	// RelWatch is the optional RelWatch read-integration (ADR-0013); nil
	// means "no RelWatch integration".
	RelWatch *RelWatchConfig `yaml:"relwatch,omitempty"`
}

// normalizeServe applies the serve defaults and normalizes the section on
// the receiving config: empty DB/Listen get their defaults and the DB path
// is ~ expanded LOCALLY (it is a control-host file). Validation of the
// non-empty values runs through validateServeFields, so both this and
// ValidateShape enforce the same rules (one home for them).
func (c *Config) normalizeServe() error {
	if c.Serve.DB == "" {
		c.Serve.DB = DefaultServeDB
	}
	if c.Serve.Listen == "" {
		c.Serve.Listen = DefaultServeListen
	}
	db, err := ExpandPath(c.Serve.DB)
	if err != nil {
		return &FieldError{Field: "serve.db", Err: fmt.Errorf("serve.db: %w", err)}
	}
	c.Serve.DB = db
	return validateServeFields(c.Serve)
}

// validateServeFields checks the serve section's format rules: the listen
// form ("host:port", port 1–65535, non-empty host), the allowed_hosts
// entries (review H1's Host-header allowlist), and the RelWatch URL (an
// http(s) URL with a host, when non-empty). Empty DB/Listen are valid here
// because the defaults are applied at normalize time — same rule as the
// backup fields (unset fields are defaulted, not validated).
func validateServeFields(s ServeConfig) error {
	if s.Listen != "" {
		if err := ValidateListen(s.Listen); err != nil {
			return &FieldError{Field: "serve.listen", Err: fmt.Errorf("serve.listen: %w", err)}
		}
	}
	for _, h := range s.AllowedHosts {
		if err := ValidateAllowedHost(h); err != nil {
			return &FieldError{Field: "serve.allowed_hosts", Err: fmt.Errorf("serve.allowed_hosts: %w", err)}
		}
	}
	if s.RelWatch != nil && s.RelWatch.URL != "" {
		if err := validateRelWatchURL(s.RelWatch.URL); err != nil {
			return &FieldError{Field: "serve.relwatch.url", Err: fmt.Errorf("serve.relwatch.url: %w", err)}
		}
	}
	return nil
}

// allowedHostRe is the charset a non-CIDR allowed_hosts entry may use:
// host names (letters, digits, dot, underscore, dash) plus an optional
// ":port". A scheme ("http://…") and a path ("example.com/foo") are
// therefore both outside the charset — an allowlist entry is a HOST (or a
// CIDR prefix, which carries its own "/" and is validated by netip), never
// a URL.
var allowedHostRe = regexp.MustCompile(`^[A-Za-z0-9._:-]+$`)

// ValidateAllowedHost checks one serve.allowed_hosts entry: non-empty, and
// either a CIDR prefix ("192.168.1.0/24" — an entry containing "/" is
// validated by netip.ParsePrefix, which accepts v4 and v6 and rejects
// prefix bits exceeding the address bits, e.g. "10.0.0.0/33") or a host
// name with the charset [A-Za-z0-9._:-]+ and no "/" (which already excludes
// the "/" of a scheme or path). Exported so the load error is actionable at
// the single home for the rule.
func ValidateAllowedHost(entry string) error {
	if entry == "" {
		return errors.New("an allowed_hosts entry is empty; name a host, e.g. \"dash.example.com\" (or remove the entry — an empty list keeps the loopback default)")
	}
	if strings.Contains(entry, "/") {
		if _, err := netip.ParsePrefix(entry); err != nil {
			return fmt.Errorf("allowed_hosts entry %q is not a valid host or CIDR; write a CIDR prefix like \"192.168.1.0/24\" (or a bare host name like \"dash.example.com\")", entry)
		}
		return nil
	}
	if !allowedHostRe.MatchString(entry) {
		return fmt.Errorf("allowed_hosts entry %q is not a valid host or CIDR; entries may contain only letters, digits, dot, underscore, dash, and an optional \":port\" — no scheme (\"https://\") and no path (\"/\")", entry)
	}
	return nil
}

// ValidateListen checks a listen address: "host:port" with a non-empty host
// and a port 1–65535. Whitespace and user@host forms are rejected (same
// reasoning as the SSH address validator). Binding every interface is an
// explicit choice: write "0.0.0.0:8080" (or an IPv6 "[::]:8080") rather
// than an empty host, so nothing is exposed by a typo or an omission.
func ValidateListen(listen string) error {
	if strings.Contains(listen, "@") {
		return fmt.Errorf("%q contains \"@\"; a listen address is host:port, e.g. %q or %q", listen, DefaultServeListen, "0.0.0.0:8080")
	}
	if strings.ContainsAny(listen, " \t\r\n\f\v") {
		return fmt.Errorf("%q contains whitespace; use \"host:port\" without spaces (e.g. %q)", listen, DefaultServeListen)
	}
	host, portStr, err := net.SplitHostPort(listen)
	if err != nil {
		return fmt.Errorf("%q is malformed; use \"host:port\" (e.g. %q; bracket IPv6 literals: \"[::1]:8080\")", listen, DefaultServeListen)
	}
	if host == "" {
		return fmt.Errorf("%q has an empty host; name the interface to bind (e.g. %q for loopback, %q for every interface)", listen, DefaultServeListen, "0.0.0.0:8080")
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		return fmt.Errorf("%q has invalid port %q; port must be a number between 1 and 65535", listen, portStr)
	}
	return nil
}

// validateRelWatchURL checks a RelWatch endpoint URL (ADR-0013): it must be
// an absolute http(s) URL with a host — anything else would silently
// produce a fetch that can never succeed.
func validateRelWatchURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("%q is not a valid URL: %w", raw, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("%q must be an http:// or https:// URL", raw)
	}
	if u.Host == "" {
		return fmt.Errorf("%q is missing the host; use a full URL like %q", raw, "http://relwatch.example.com")
	}
	return nil
}

// LoadServe resolves the daemon configuration from the config file at
// path, LENIENTLY (ADR-0013): a missing or empty file yields pure
// defaults, and none of the host/SSH file-existence validation runs — the
// user-management CLI (`ctmgr user add`) and `serve` need the DB path
// before the hosts are fully configured, and `serve` itself must be able
// to bootstrap against a freshly scaffolded config. Decoding is still
// strict (unknown fields are errors), the serve defaults are applied, the
// DB path is ~ expanded locally, and the non-empty serve values are
// validated through the same validateServeFields ValidateShape uses.
func LoadServe(path string) (ServeConfig, error) {
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return defaultServeConfig()
		}
		return ServeConfig{}, fmt.Errorf("cannot open config file: %w", err)
	}
	defer func() { _ = f.Close() }()

	cfg, err := DecodeStrict(path, f)
	if err != nil {
		if errors.Is(err, ErrEmptyConfig) {
			return defaultServeConfig()
		}
		return ServeConfig{}, err
	}
	if err := cfg.normalizeServe(); err != nil {
		return ServeConfig{}, fmt.Errorf("%s: %w", path, err)
	}
	return cfg.Serve, nil
}

// defaultServeConfig returns the serve section with its defaults applied
// and the DB path ~ expanded (the shape LoadServe returns for a missing or
// empty config file).
func defaultServeConfig() (ServeConfig, error) {
	cfg := Config{Serve: ServeConfig{DB: DefaultServeDB, Listen: DefaultServeListen}}
	if err := cfg.normalizeServe(); err != nil {
		return ServeConfig{}, err
	}
	return cfg.Serve, nil
}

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
	// KeepLocal is how many PULLED copies per stack the control host keeps
	// in backup.dir (retention on <dir>/<hostname>/<stack>/; the newest
	// wins). The default is 0 = UNLIMITED: the v0.1.x posture (everything
	// pulled is kept, ADR-0004), so turning on local pruning is always an
	// explicit opt-in — upgrading must never start deleting backups on its
	// own. Unlike keep_remote there is no default to fall back to: an
	// explicit keep_local: 0 IS the default (unlimited), and a per-stack
	// override of 0 inherits the top-level value (unlimited unless that was
	// set too). Non-negative.
	KeepLocal int `yaml:"keep_local,omitempty"`
}

// StackConfig is one stack's per-stack overrides; a nil Backup means "no
// override, inherit the top-level backup policy".
type StackConfig struct {
	Backup *BackupConfig `yaml:"backup,omitempty"`
}

// HostConfig describes one remote host ctmgr talks to: the singular legacy
// `host:` block (v1) or one entry of the `hosts:` map (ADR-0012).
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
	// StacksDir optionally overrides the global stacks_dir for this host
	// (ADR-0012); empty means "inherit the global stacks_dir". It is only
	// meaningful in hosts: entries — the legacy host: block has no
	// stacks_dir of its own (a top-level stacks_dir serves there), and
	// setting host.stacks_dir is rejected at load. After Load, StacksDir on
	// every normalized Hosts entry is RESOLVED: the override if set, else
	// the global stacks_dir.
	StacksDir string `yaml:"stacks_dir,omitempty"`
}

// Config is the full ctmgr configuration. v0.2.0 (ADR-0012) adds multi-host:
// a `hosts:` map of named hosts replaces the singular `host:` block, and
// per-stack overrides become nested (stacks.<host>.<stack>); the legacy
// singular forms keep working unchanged and are normalized into the same
// model (the legacy block becomes one implicit host named "default").
//
// After Load, Hosts is ALWAYS populated (legacy configs get the
// {"default": …} view) and every host has its StacksByHost key. Host and
// Stacks are the LEGACY MIRRORS: still populated for legacy configs so the
// not-yet-migrated consumers (backup/upgrade/core/cmd — pass 2 migrates
// them) keep working unchanged; for hosts: configs they are left empty.
type Config struct {
	Host      HostConfig `yaml:"host"`
	StacksDir string     `yaml:"stacks_dir"`
	// Backup is the top-level backup policy (ADR-0004); defaults are applied
	// at load time.
	Backup BackupConfig `yaml:"backup,omitempty"`
	// Serve is the optional daemon configuration (ADR-0013); defaults are
	// applied at load time (and by config.LoadServe for lenient readers).
	Serve ServeConfig `yaml:"serve,omitempty"`
	// Hosts is the multi-host map (ADR-0012): host name → connection config.
	// Mutually exclusive with the legacy host: block. Names must match
	// ^[A-Za-z0-9_-]+$ (see ValidateHostName).
	Hosts map[string]HostConfig `yaml:"hosts,omitempty"`
	// Stacks is the LEGACY MIRROR of the flat stacks.<stack> overrides. It
	// carries no decode role anymore — the polymorphic `stacks:` key is
	// decoded through the form shadows (see configFlatStacks) and populated
	// here for legacy configs; hosts: configs leave it nil. Tagged "-" so
	// the mirror never shadows the user-facing key in either direction.
	Stacks map[string]StackConfig `yaml:"-"`
	// StacksByHost is the normalized per-host stacks map (ADR-0012):
	// host name → stack name → per-stack overrides. Populated for BOTH
	// forms after Load (legacy flat stacks land under "default").
	StacksByHost map[string]map[string]StackConfig `yaml:"-"`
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

// The `stacks:` key is shape-polymorphic (ADR-0012): flat —
// `stacks.<stack>` — under the legacy host: block, or nested —
// `stacks.<host>.<stack>` — under hosts:. Both shapes cannot live on Config
// under one yaml key, so the document is decoded through the
// form-appropriate shadow below and the result copied into Config's fields.
// The legacy flat form is accepted ONLY with the legacy host: block (mapped
// to "default"); under hosts: it is rejected as ambiguous (a stack named
// like a host would silently change meaning). Keep the shared fields in
// sync with Config — these shadows exist only to give the one yaml key a
// concrete type per form.
type configFlatStacks struct {
	Host      HostConfig             `yaml:"host"`
	StacksDir string                 `yaml:"stacks_dir"`
	Backup    BackupConfig           `yaml:"backup,omitempty"`
	Serve     ServeConfig            `yaml:"serve,omitempty"`
	Hosts     map[string]HostConfig  `yaml:"hosts,omitempty"`
	Stacks    map[string]StackConfig `yaml:"stacks,omitempty"`
}

type configNestedStacks struct {
	Host      HostConfig                        `yaml:"host"`
	StacksDir string                            `yaml:"stacks_dir"`
	Backup    BackupConfig                      `yaml:"backup,omitempty"`
	Serve     ServeConfig                       `yaml:"serve,omitempty"`
	Hosts     map[string]HostConfig             `yaml:"hosts,omitempty"`
	Stacks    map[string]map[string]StackConfig `yaml:"stacks,omitempty"`
}

// DecodeStrict reads a YAML config from r with the same decoding rules Load
// applies: strict field checking (unknown YAML fields are errors carrying
// file+line context) and multi-document rejection. The CTMGR_SSH_KEY
// environment variable, if set and non-empty, replaces the legacy host
// block's key. It performs
// NO validation and NO file-existence checks — that is the caller's job —
// which is why it is exported: internal/onboard loads the config leniently
// to source command defaults before the referenced files exist.
//
// The polymorphic stacks: key is resolved here (not at validate time)
// because the legacy mirror contract is decode-level: after DecodeStrict,
// legacy configs already carry the flat Stacks mirror.
func DecodeStrict(path string, r io.Reader) (Config, error) {
	// The reader is not re-readable, but the stacks disambiguation may need
	// a second strict pass over the same document — buffer it.
	data, err := io.ReadAll(r)
	if err != nil {
		return Config{}, fmt.Errorf("%s: cannot read config: %w", path, err)
	}

	cfg, err := decodeStacksPolymorphic(data)
	if err != nil {
		if errors.Is(err, io.EOF) {
			return Config{}, fmt.Errorf("%s: %w", path, ErrEmptyConfig)
		}
		return Config{}, fmt.Errorf("%s: invalid config: %w", path, err)
	}

	// Reject multi-document YAML: only the first document would ever be used
	// and any rest silently ignored, so a second document is a config error.
	// Per spec, ANY non-EOF outcome of the second decode — including a parse
	// error inside the second document — surfaces as the multi-doc error.
	// The first document is decoded into a sink to advance past it (it
	// already decoded cleanly above, via the shadows).
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	var sink configFlatStacks
	var extra Config
	_ = dec.Decode(&sink)
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return Config{}, fmt.Errorf("config contains multiple YAML documents (%s)", path)
	}

	if v := os.Getenv("CTMGR_SSH_KEY"); v != "" && len(cfg.Hosts) == 0 {
		// Legacy form only: one environment key cannot stand in for several
		// hosts' keys, and hosts: configs keep their per-entry keys.
		cfg.Host.Key = v
	}
	return cfg, nil
}

// decodeStacksPolymorphic decodes the first document into a Config,
// resolving the polymorphic stacks: key by the config's host form
// (configFlatStacks / configNestedStacks docs carry the details). The
// returned errors are the yaml decode errors themselves (file+line context
// intact) plus the structural-ambiguity errors: host:+hosts: mutual
// exclusion and the flat-stacks-under-hosts: rejection. Field validation is
// NOT done here. io.EOF propagates for an empty input (caller maps it to
// ErrEmptyConfig).
func decodeStacksPolymorphic(data []byte) (Config, error) {
	// Pass 1 — the flat shadow. Doubles as the host-form sniff: Hosts fills
	// even when the stacks subtree type-errors (yaml.v3 accumulates
	// unmarshal errors and keeps decoding sibling fields).
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	var flat configFlatStacks
	flatErr := dec.Decode(&flat)
	if errors.Is(flatErr, io.EOF) {
		return Config{}, flatErr
	}
	if flatErr == nil && len(flat.Hosts) == 0 {
		// Legacy form (no hosts: map): flat stacks are THE interpretation.
		return Config{
			Host:      flat.Host,
			StacksDir: flat.StacksDir,
			Backup:    flat.Backup,
			Serve:     flat.Serve,
			Stacks:    flat.Stacks,
		}, nil
	}

	// Pass 2 — the nested shadow, over a fresh decoder (pass 1's stream
	// moved past the first document).
	var nested configNestedStacks
	nestedErr := strictDecode(data, &nested)
	if nestedErr == nil {
		if len(nested.Hosts) == 0 {
			// The stacks block only makes sense as nested, but there is no
			// hosts map to give the host names meaning — whether the doc
			// carries a legacy host: block or no host form at all.
			return Config{}, errors.New("stacks: this stacks block is keyed per host (stacks.<host>.<stack>), which requires the hosts: form; either add hosts: or — for a single host — key stacks directly: stacks.<stack>")
		}
		if nested.Host != (HostConfig{}) {
			return Config{}, errHostAndHosts
		}
		return Config{
			Host:         nested.Host,
			StacksDir:    nested.StacksDir,
			Backup:       nested.Backup,
			Serve:        nested.Serve,
			Hosts:        nested.Hosts,
			StacksByHost: nested.Stacks,
		}, nil
	}

	// Both interpretations failed — or the ambiguous flat+hosts case.
	if flatErr == nil {
		// The flat decode "succeeded" only because every stacks entry
		// happened to also fit StackConfig (e.g. empty overrides); with
		// hosts: present, flat stacks are ambiguous — rejected.
		if flat.Host != (HostConfig{}) {
			return Config{}, errHostAndHosts
		}
		return Config{}, errors.New("stacks: with multiple hosts, stacks are keyed per host: stacks.<host>.<stack> (the flat stacks.<stack> form is only valid with the legacy host: block)")
	}
	// Pick the error that matches the host form (the other pass failed on
	// the shape mismatch, not on what the user wrote).
	if len(flat.Hosts) > 0 {
		return Config{}, nestedErr
	}
	return Config{}, flatErr
}

// strictDecode decodes the first YAML document from data into target with
// strict field checking.
func strictDecode(data []byte, target any) error {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	return dec.Decode(target)
}

// errHostAndHosts is the mutual-exclusion error for a config carrying both
// the legacy host: block and the hosts: map (ADR-0012).
var errHostAndHosts = errors.New("host: and hosts: are mutually exclusive: the config defines both; a legacy host: block keeps working unchanged on its own (one implicit host named \"default\") — to define multiple hosts, move its fields under hosts: and drop host")

// FieldError is a validation error tagged with the config field it belongs
// to, so callers can route on the FIELD (e.g. `ctmgr init` re-prompting the
// one offending field) instead of substring-matching the message text. Field
// is the field's YAML path exactly as the message spells it — "host.address"
// for the legacy block, "hosts.<name>.address" for a hosts: entry,
// "stacks_dir" for the global directory — and Err carries the original
// message untouched: Error() renders Err's text BYTE-IDENTICALLY, so every
// message assertion and user-facing string is unchanged by the tagging.
type FieldError struct {
	Field string
	Err   error
}

func (e *FieldError) Error() string { return e.Err.Error() }
func (e *FieldError) Unwrap() error { return e.Err }

// ValidateShape checks the config's format rules only: the address form
// ("host" or "host:port", no "@", no whitespace), that user / key /
// known_hosts are non-empty, and the stacks_dir allowlist (an empty
// stacks_dir is valid here because Load defaults it). It also checks the
// backup/stacks schema fields (M3): backup mode, keep_remote, timezone,
// remote_dir allowlist, and per-stack override keys. Empty/zero backup
// fields are valid here because Load defaults them — this is what lets
// internal/onboard validate an assembled-but-not-yet-written config. It
// performs NO file-existence checks and mutates nothing.
//
// ADR-0012: the same rules are applied to every hosts: entry (name charset,
// address/user/key/known_hosts required, per-host stacks_dir allowlist) and
// to the nested stacks map (stacks.<host>.<stack>) — including that every
// stacks.<host> names a host defined in hosts:.
func ValidateShape(cfg Config) error {
	// The legacy block's field rules apply to the legacy form only — and to
	// a config with no host form at all, where they produce the familiar
	// "host.address is required". A hosts: config carries the same rules per
	// entry under its hosts.<name>.* paths (below). The host:+hosts: mutual
	// exclusion is enforced at decode time (decodeStacksPolymorphic).
	if len(cfg.Hosts) == 0 {
		if err := validateAddress(cfg.Host.Address); err != nil {
			return err // already a FieldError (Field "host.address")
		}
		if strings.TrimSpace(cfg.Host.User) == "" {
			return &FieldError{Field: "host.user", Err: errors.New("host.user is required: the SSH user to connect as (e.g. \"ctmgr\")")}
		}
		if strings.TrimSpace(cfg.Host.Key) == "" {
			return &FieldError{Field: "host.key", Err: errors.New("host.key is required: path to your private SSH key (e.g. \"~/.ssh/id_ed25519\"), or set CTMGR_SSH_KEY")}
		}
		if strings.TrimSpace(cfg.Host.KnownHosts) == "" {
			return &FieldError{Field: "host.known_hosts", Err: errors.New("host.known_hosts is required: path to your known_hosts file (e.g. \"~/.ssh/known_hosts\"); fix: create it with ssh-keyscan <host> >> ~/.ssh/known_hosts")}
		}
	}
	if cfg.StacksDir != "" {
		if err := validateStacksDir(cfg.StacksDir); err != nil {
			return &FieldError{Field: "stacks_dir", Err: err}
		}
	}
	if err := validateBackupFields("backup", cfg.Backup); err != nil {
		return err
	}
	if err := validateServeFields(cfg.Serve); err != nil {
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
	// Multi-host (ADR-0012): every hosts: entry follows the same field rules
	// as the legacy block, under its hosts.<name>.* path. Sorted for
	// deterministic errors (map iteration order is randomized).
	for _, name := range sortedHostNames(cfg.Hosts) {
		hc := cfg.Hosts[name]
		if err := ValidateHostName(name); err != nil {
			return &FieldError{Field: "hosts", Err: err}
		}
		if err := validateAddressField("hosts."+name+".address", "hosts."+name+".user", hc.Address); err != nil {
			return err // already a FieldError (Field "hosts.<name>.address")
		}
		if strings.TrimSpace(hc.User) == "" {
			return &FieldError{Field: "hosts." + name + ".user", Err: fmt.Errorf("hosts.%s.user is required: the SSH user to connect as (e.g. \"ctmgr\")", name)}
		}
		if strings.TrimSpace(hc.Key) == "" {
			return &FieldError{Field: "hosts." + name + ".key", Err: fmt.Errorf("hosts.%s.key is required: path to your private SSH key (e.g. \"~/.ssh/id_ed25519\")", name)}
		}
		if strings.TrimSpace(hc.KnownHosts) == "" {
			return &FieldError{Field: "hosts." + name + ".known_hosts", Err: fmt.Errorf("hosts.%s.known_hosts is required: path to your known_hosts file (e.g. \"~/.ssh/known_hosts\"); fix: create it with ssh-keyscan <host> >> ~/.ssh/known_hosts", name)}
		}
		if hc.StacksDir != "" {
			if err := validateStacksDir(hc.StacksDir); err != nil {
				return &FieldError{Field: "hosts." + name + ".stacks_dir", Err: fmt.Errorf("hosts.%s.stacks_dir: %w", name, err)}
			}
		}
	}
	// Nested stacks (ADR-0012): stacks.<host>.<stack> — the host level must
	// name a host defined in hosts:, the stack level follows the same rules
	// as the legacy flat form. StacksByHost is populated by DecodeStrict for
	// hosts: configs (and by Load's normalization for legacy ones); a
	// hand-built config fills it directly.
	for _, host := range slices.Sorted(maps.Keys(cfg.StacksByHost)) {
		stacks := cfg.StacksByHost[host]
		if len(cfg.Hosts) > 0 {
			if _, ok := cfg.Hosts[host]; !ok {
				return fmt.Errorf("stacks.%s: unknown host; hosts: defines: %s", host, strings.Join(sortedHostNames(cfg.Hosts), ", "))
			}
		}
		for _, stack := range slices.Sorted(maps.Keys(stacks)) {
			sc := stacks[stack]
			if err := validateStackKey(stack); err != nil {
				return fmt.Errorf("stacks.%s: %w", host, err)
			}
			if sc.Backup == nil {
				continue
			}
			if err := validateBackupFields("stacks."+host+"."+stack+".backup", *sc.Backup); err != nil {
				return err
			}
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
	if b.KeepLocal < 0 {
		return fmt.Errorf("%s.keep_local %d is negative; backups to keep must be 0 or more (0 = keep everything locally)", prefix, b.KeepLocal)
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
// expanding ~ in paths and checking that key material exists. It also builds
// the normalized multi-host model (ADR-0012): Hosts is always populated
// afterwards (legacy configs become one implicit host named "default") and
// every host's StacksDir is resolved (override or global).
func (c *Config) normalizeAndValidate(path string) error {
	// Trim before validation: an accidentally quoted " host.example.com " or
	// a stray trailing space must not turn into a phantom file path or user
	// name. (Address is validated untrimmed: any whitespace in it, leading or
	// trailing included, is rejected outright rather than silently normalized.)
	c.Host.User = strings.TrimSpace(c.Host.User)
	c.Host.Key = strings.TrimSpace(c.Host.Key)
	c.Host.KnownHosts = strings.TrimSpace(c.Host.KnownHosts)
	// hosts: entries get the same treatment (sorted: deterministic errors).
	for _, name := range sortedHostNames(c.Hosts) {
		h := c.Hosts[name]
		h.User = strings.TrimSpace(h.User)
		h.Key = strings.TrimSpace(h.Key)
		h.KnownHosts = strings.TrimSpace(h.KnownHosts)
		c.Hosts[name] = h
	}
	if err := ValidateShape(*c); err != nil {
		return err
	}

	if c.StacksDir == "" {
		c.StacksDir = DefaultStacksDir
	}

	if len(c.Hosts) == 0 {
		// Legacy single-host block (the only form v0.1 knew). The mutual
		// exclusion and the host.stacks_dir rejection live in the decode
		// step; here the block is expanded, existence-checked, and then
		// mirrored into the normalized multi-host model as "default".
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

		// Normalized multi-host view (ADR-0012): the legacy block IS one host
		// named "default". It cannot set its own stacks_dir (that field
		// belongs to hosts: entries), so it resolves to the global one. The
		// legacy mirrors (c.Host, c.Stacks) stay populated — pass 2 migrates
		// their consumers.
		legacy := c.Host
		legacy.StacksDir = c.StacksDir
		c.Hosts = map[string]HostConfig{"default": legacy}
		if c.StacksByHost == nil {
			c.StacksByHost = map[string]map[string]StackConfig{}
		}
		if _, ok := c.StacksByHost["default"]; !ok {
			c.StacksByHost["default"] = c.Stacks
		}
	} else {
		// Multi-host (ADR-0012): every entry is expanded and
		// existence-checked under its hosts.<name>.* path, and its stacks
		// dir resolved (per-host override, else the global stacks_dir).
		for _, name := range sortedHostNames(c.Hosts) {
			h := c.Hosts[name]
			key, err := ExpandPath(h.Key)
			if err != nil {
				return fmt.Errorf("hosts.%s.key: %w", name, err)
			}
			h.Key = key
			if err := requireFile("hosts."+name+".key", key, "point it at this host's private SSH key"); err != nil {
				return err
			}
			warnIfWorldReadable(key)

			kh, err := ExpandPath(h.KnownHosts)
			if err != nil {
				return fmt.Errorf("hosts.%s.known_hosts: %w", name, err)
			}
			h.KnownHosts = kh
			if err := requireFile("hosts."+name+".known_hosts", kh,
				fmt.Sprintf("create it with: ssh-keyscan %s >> %s", h.Address, kh)); err != nil {
				return err
			}
			warnIfGroupWorldWritable(kh)

			if h.StacksDir == "" {
				h.StacksDir = c.StacksDir
			}
			c.Hosts[name] = h
		}
		// The legacy mirrors stay EMPTY for multi-host configs: they are
		// new, no legacy consumer reads them, and pass 2 migrates consumers
		// to Hosts/StacksByHost.
	}
	// Every host gets its StacksByHost key (nil inner map when there are no
	// overrides for it — "hosts not present in nested stacks are fine").
	if c.StacksByHost == nil {
		c.StacksByHost = map[string]map[string]StackConfig{}
	}
	for name := range c.Hosts {
		if _, ok := c.StacksByHost[name]; !ok {
			c.StacksByHost[name] = nil
		}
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

	// Serve defaults (ADR-0013): DB/Listen defaults, ~ expansion of the DB
	// path, and validation of the non-empty values.
	return c.normalizeServe()
}

// validateAddress checks that Address is "host" or "host:port" with a valid
// port (1-65535). It also rejects user@host forms (the user belongs in
// host.user) and any whitespace, which would otherwise silently truncate or
// misroute the SSH target.
func validateAddress(addr string) error {
	return validateAddressField("host.address", "host.user", addr)
}

// validateAddressField is validateAddress parameterized over the YAML paths:
// field is the address field's path ("host.address" for the legacy block,
// "hosts.<name>.address" for a hosts: entry) and userField the sibling user
// field the @-form fix points at, so hosts: entries get actionable errors
// under their own path. Every failure is returned as a FieldError tagged
// with the address field's path, so callers can route on the field; the
// rendered text is unchanged (FieldError.Error() is byte-identical).
func validateAddressField(field, userField, addr string) error {
	if strings.TrimSpace(addr) == "" {
		return &FieldError{Field: field, Err: fmt.Errorf("%s is required: the container host to connect to (e.g. \"host.example.com\" or \"host.example.com:2222\")", field)}
	}
	if strings.Contains(addr, "@") {
		return &FieldError{Field: field, Err: fmt.Errorf("%s %q contains \"@\"; put the user in %s, not in the address", field, addr, userField)}
	}
	if strings.ContainsAny(addr, " \t\r\n\f\v") {
		return &FieldError{Field: field, Err: fmt.Errorf("%s %q contains whitespace; use a bare host name or \"host:port\" without spaces", field, addr)}
	}
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		// No colon at all: a bare host name is fine.
		if !strings.Contains(addr, ":") {
			return nil
		}
		return &FieldError{Field: field, Err: fmt.Errorf("%s %q is malformed; use \"host\" or \"host:port\" (bracket IPv6 literals: \"[::1]:22\")", field, addr)}
	}
	if host == "" {
		return &FieldError{Field: field, Err: fmt.Errorf("%s %q is missing the host name; use \"host\" or \"host:port\"", field, addr)}
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		return &FieldError{Field: field, Err: fmt.Errorf("%s %q has invalid port %q; port must be a number between 1 and 65535", field, addr, portStr)}
	}
	return nil
}

// hostNameRe is the allowlist for hosts map keys (ADR-0012): host names must
// be file-name-safe (they appear in keys, error messages, and local backup
// paths) and addressable as stacks.<host>. The charset deliberately excludes
// "." and "/", so path-shaped values — including "." and ".." — cannot form
// at all; there is no need to special-case them.
var hostNameRe = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// ValidateHostName checks a hosts map key against the host-name allowlist.
// Exported so `ctmgr init` applies the exact same rule to the host name it
// scaffolds (one home for the rule, ADR-0012).
func ValidateHostName(name string) error {
	if !hostNameRe.MatchString(name) {
		return fmt.Errorf("hosts: invalid host name %q; host names may contain only letters, digits, underscore, dash (they must be file-name-safe and are used in stacks.<host> keys)", name)
	}
	return nil
}

// sortedHostNames returns the hosts map's keys in sorted order — map
// iteration order is randomized, and both error messages and validation
// order must be deterministic.
func sortedHostNames(m map[string]HostConfig) []string {
	return slices.Sorted(maps.Keys(m))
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
//
// This is the LEGACY flat form: it reads the legacy Stacks mirror and keeps
// working for legacy (host:) configs unchanged. Multi-host callers use
// EffectiveBackupFor (ADR-0012).
func (c Config) EffectiveBackup(stack string) BackupConfig {
	merged := c.Backup
	if sc, ok := c.Stacks[stack]; ok && sc.Backup != nil {
		mergeBackupOverride(&merged, *sc.Backup)
	}
	return merged
}

// EffectiveBackupFor returns the backup policy for one stack on one host
// (ADR-0012): the global top-level policy with the per-stack override from
// the nested stacks.<host>.<stack> map merged over it. Unset override fields
// ("" / 0) inherit, exactly like the legacy form; unknown host or stack (or
// no override) yields the global policy unchanged; the result is a merged
// copy — mutating it never touches the config.
//
// Merge chain v0.2.0 pass 1: global backup defaults ←
// stacks[host][stack].backup. Per-host backup.* blocks are not in this
// pass's schema (follow-up); when they arrive they slot in between.
func (c Config) EffectiveBackupFor(hostName, stack string) BackupConfig {
	merged := c.Backup
	if stacks, ok := c.StacksByHost[hostName]; ok {
		if sc, ok := stacks[stack]; ok && sc.Backup != nil {
			mergeBackupOverride(&merged, *sc.Backup)
		}
	}
	return merged
}

// mergeBackupOverride copies o's non-zero fields over merged (unset fields
// inherit — see BackupConfig for the explicit-zero caveat).
func mergeBackupOverride(merged *BackupConfig, o BackupConfig) {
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
	if o.KeepLocal != 0 {
		merged.KeepLocal = o.KeepLocal
	}
}

// ErrAmbiguousHost is returned by SelectHost when no host name is given and
// the config defines two or more hosts: implicit selection is impossible
// because "the one host" is undefined. Callers detect it with errors.Is and
// surface the actionable --host hint (the CLI flag arrives in pass 2 of the
// ADR-0012 work).
var ErrAmbiguousHost = errors.New("config defines multiple hosts")

// SelectHost resolves the host to operate on (ADR-0012). name == "" means
// implicit selection: the only host in the map, or the legacy default host.
// Two or more hosts with an empty name is an actionable error (wrapped
// ErrAmbiguousHost — distinguishable with errors.Is); an unknown name names
// the hosts the config actually defines.
//
// The returned stacksDir is the host's RESOLVED stacks directory: the
// per-host stacks_dir override if set, else the global stacks_dir. On a
// config that went through Load, Hosts is always populated and every entry's
// StacksDir already resolved; hand-built (un-normalized) configs fall back
// to treating a populated legacy Host block as the implicit "default".
func (c Config) SelectHost(name string) (hostName string, hc HostConfig, stacksDir string, err error) {
	hosts := c.Hosts
	if len(hosts) == 0 && c.Host != (HostConfig{}) {
		// Not normalized through Load (hand-built): treat the legacy block
		// as the implicit default host.
		hosts = map[string]HostConfig{"default": c.Host}
	}
	if name == "" {
		switch len(hosts) {
		case 0:
			return "", HostConfig{}, "", errors.New("no host configured: add a host: block (single host) or a hosts: map (multiple hosts) to the config")
		case 1:
			for only, h := range hosts {
				return only, h, c.resolveStacksDir(h), nil
			}
		default:
			return "", HostConfig{}, "", fmt.Errorf("%w (%s): select a host explicitly with --host", ErrAmbiguousHost, strings.Join(sortedHostNames(hosts), ", "))
		}
	}
	hc, ok := hosts[name]
	if !ok {
		return "", HostConfig{}, "", fmt.Errorf("unknown host %q; this config defines: %s", name, strings.Join(sortedHostNames(hosts), ", "))
	}
	return name, hc, c.resolveStacksDir(hc), nil
}

// HostView projects cfg down to ONE host (ADR-0012 pass 2): the
// single-host-shaped Config the pre-multi-host consumers — ssh.Connect,
// core.*, backup.Run, upgrade.Upgrade/Rollback — read. It resolves the host
// by name via SelectHost (same checks, same error texts), then builds:
//
//   - Host = Hosts[name], with its stacks_dir resolved (per-host override,
//     else the global stacks_dir) — the mirror semantics are exactly the
//     projected host's;
//   - Stacks = StacksByHost[name] flattened into the legacy flat mirror, so
//     EffectiveBackup(stack) works unchanged on the view;
//   - StacksDir = the resolved per-host stacks dir;
//   - Backup = the global policy (per-host backup blocks are not in the
//     v0.2.0 schema);
//   - Hosts / StacksByHost = empty — the projection IS a single-host
//     config; carrying the map along would re-introduce the ambiguity it
//     exists to remove.
//
// hostName == "" means implicit selection: fine on a one-host (or legacy
// "default") config, an error wrapping ErrAmbiguousHost on a multi-host
// one. Unknown names error naming the hosts the config defines. On a legacy
// config, HostView("") and HostView("default") both yield the legacy
// projection (Host/Stacks as normalized).
func (c Config) HostView(hostName string) (Config, error) {
	name, hc, stacksDir, err := c.SelectHost(hostName)
	if err != nil {
		return Config{}, err
	}
	hc.StacksDir = stacksDir
	stacks := c.StacksByHost[name]
	if stacks == nil {
		// A hand-built (never Load-normalized) legacy config may carry only
		// the flat mirror; prefer it over a silently-empty view. On a
		// normalized config the host always has its StacksByHost key, and
		// the legacy mirror is empty for hosts: configs, so this fallback
		// never fires there.
		stacks = c.Stacks
	}
	return Config{
		Host:      hc,
		StacksDir: stacksDir,
		Backup:    c.Backup,
		Stacks:    stacks,
	}, nil
}

// resolveStacksDir resolves one host's stacks directory: the per-host
// override if set, else the global stacks_dir.
func (c Config) resolveStacksDir(hc HostConfig) string {
	if hc.StacksDir != "" {
		return hc.StacksDir
	}
	return c.StacksDir
}

// OverrideBackupMode forces mode as the effective backup mode for EVERY
// stack in the config: the top-level backup.mode is set and every
// stacks.<name>.backup.mode override is cleared (both the legacy flat mirror
// and the nested per-host map, ADR-0012). A CLI --mode flag wins over
// any config choice, including a per-stack one. Exported so cmd applies the
// flag through the same rule the config layer owns (one home for it).
func (c *Config) OverrideBackupMode(mode string) {
	c.Backup.Mode = mode
	clearStackModes := func(stacks map[string]StackConfig) {
		for name, sc := range stacks {
			if sc.Backup == nil {
				continue
			}
			o := *sc.Backup
			o.Mode = ""
			sc.Backup = &o
			stacks[name] = sc
		}
	}
	clearStackModes(c.Stacks)
	for host, stacks := range c.StacksByHost {
		clearStackModes(stacks)
		c.StacksByHost[host] = stacks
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
