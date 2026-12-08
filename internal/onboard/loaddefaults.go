package onboard

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/epiclabs-cc/ctmgr/internal/config"
)

// LoadConfigDefaults reads the config file leniently to source the defaults
// of `ctmgr ssh-keygen`: strict decoding exactly like config.Load, but
// WITHOUT the file-existence checks — the private key (and known_hosts) may
// legitimately not exist yet, which is the whole point of generating one.
//
// The CTMGR_SSH_KEY environment variable is honored; user/key/known_hosts
// are trimmed and ~ paths in key/known_hosts are expanded against the home
// directory; the result must pass config.ValidateShape (format rules only).
// stacks_dir is carried through but not defaulted here — it plays no role
// in key generation. The same goes for the backup policy (M3): config.Load
// applies the backup defaults at normalize time, but this loader leaves
// those fields exactly as written (lenient, shape-only; key generation
// reads none of them).
//
// ADR-0012: a hosts-form config leaves the legacy Host block empty at
// decode (host: and hosts: are mutually exclusive). ssh-keygen reads the
// legacy view, so ONE host is projected into it with the same HostView
// machinery the commands use (same mirror semantics):
//
//   - one hosts: entry → that entry, name taken from the map;
//   - several entries → the "default" entry when the config defines one,
//     else the legacy fields stay EMPTY.
//
// The several-entries-without-"default" choice is deliberate: ssh-keygen
// works per-key, but user/address come from ONE host, and guessing an
// arbitrary entry would print a real-looking ssh-copy-id line for a host
// the user may not mean. Leaving them empty keeps GenerateKey's
// <user>/<host> placeholders (and its explanatory note) — the Detail note
// for this case, telling the user to complete the command by hand.
//
// A missing or empty config file is not fatal: the returned error wraps
// os.ErrNotExist so the cmd layer can fall back to flag-only defaults
// (errors.Is(err, os.ErrNotExist)). Anything else — invalid YAML, unknown
// fields, multiple documents, a failing ValidateShape — is a real config
// error the user should fix, and is returned as-is.
func LoadConfigDefaults(path string) (config.Config, error) {
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return config.Config{}, fmt.Errorf("no config file at %s; using flag/default values: %w", path, os.ErrNotExist)
		}
		return config.Config{}, fmt.Errorf("cannot open config file: %w", err)
	}
	defer func() { _ = f.Close() }()

	cfg, err := config.DecodeStrict(path, f)
	if err != nil {
		if errors.Is(err, config.ErrEmptyConfig) {
			return config.Config{}, fmt.Errorf("config file %s is empty; using flag/default values: %w", path, os.ErrNotExist)
		}
		return config.Config{}, err
	}

	// Hosts-form projection (ADR-0012): populate the same legacy fields a
	// legacy config carries, so runSSHKeygen's printed commands work for
	// hosts-form configs exactly as for legacy ones. DecodeStrict leaves
	// Host empty for the hosts: form, so the zero check is the host-form
	// sniff (the forms are mutually exclusive at decode).
	if len(cfg.Hosts) > 0 && cfg.Host == (config.HostConfig{}) {
		name := ""
		if len(cfg.Hosts) == 1 {
			for only := range cfg.Hosts {
				name = only
			}
		} else if _, ok := cfg.Hosts[config.DefaultHostName]; ok {
			name = config.DefaultHostName
		}
		if name != "" {
			view, err := cfg.HostView(name)
			if err != nil {
				return config.Config{}, fmt.Errorf("%s: %w", path, err)
			}
			cfg.Host = view.Host
			cfg.StacksDir = view.StacksDir
		}
	}

	// Trim noise the way config.Load would (never the address: whitespace in
	// it must be rejected, not normalized).
	cfg.Host.User = strings.TrimSpace(cfg.Host.User)
	cfg.Host.Key = strings.TrimSpace(cfg.Host.Key)
	cfg.Host.KnownHosts = strings.TrimSpace(cfg.Host.KnownHosts)

	// An empty key/known_hosts is left empty so ValidateShape produces its
	// actionable "required" error instead of a bare "path is empty".
	if cfg.Host.Key != "" {
		key, err := expandField("host.key", cfg.Host.Key)
		if err != nil {
			return config.Config{}, err
		}
		cfg.Host.Key = key
	}
	if cfg.Host.KnownHosts != "" {
		kh, err := expandField("host.known_hosts", cfg.Host.KnownHosts)
		if err != nil {
			return config.Config{}, err
		}
		cfg.Host.KnownHosts = kh
	}

	if err := config.ValidateShape(cfg); err != nil {
		return config.Config{}, fmt.Errorf("%s: %w", path, err)
	}
	return cfg, nil
}
