// Package onboard implements the logic behind the onboarding commands
// (`ctmgr init` scaffolds the config file, `ctmgr ssh-keygen` generates a
// dedicated keypair) so the cmd layer stays thin (ADR-0001).
package onboard

import (
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/epiclabs-cc/ctmgr/internal/config"
)

// InitConfig scaffolds the config file at path and returns the written
// (expanded) path. It never overwrites: an existing file is an error.
//
// cfg carries caller-provided values (flags). For every empty field and when
// prompt != nil, the field is prompted for with prompt(label, def); the
// defaults are: user = current OS user, key = ~/.ssh/ctmgr_ed25519,
// known_hosts = ~/.ssh/known_hosts, stacks_dir = "containers". Address has no
// default — it is required. The prompt contract: return the entered value;
// an empty return selects def (so the cmd layer can pass raw input through).
// With prompt == nil (non-interactive), empty address/user fail validation.
//
// The assembled config is checked with config.ValidateShape (format rules
// only — no file-existence checks, paths may not exist yet). A failure is
// re-prompted for (bounded) when interactive, else returned. key and
// known_hosts are ~-expanded via config.ExpandPath before writing; the
// config's parent directory is created (0700) and the file written with mode
// 0600. Load reads the result back unchanged (config.Load expands ~ again,
// a no-op on absolute paths).
//
// Prompted input is trimmed; flag-provided values are only trimmed for
// user/key/known_hosts/stacks_dir. Address is never trimmed — any whitespace
// in it is rejected, exactly like config.Load does.
func InitConfig(path string, cfg config.Config, prompt func(label, def string) (string, error)) (written string, err error) {
	resolved, err := config.ExpandPath(path)
	if err != nil {
		return "", fmt.Errorf("--config path: %w", err)
	}
	if _, err := os.Stat(resolved); err == nil {
		return "", fmt.Errorf("%s already exists; remove it or point --config elsewhere; init never overwrites", resolved)
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("cannot check %s: %w", resolved, err)
	}

	// Trim noise the way config.Load would (never the address: whitespace in
	// it must be rejected, not normalized).
	cfg.Host.User = strings.TrimSpace(cfg.Host.User)
	cfg.Host.Key = strings.TrimSpace(cfg.Host.Key)
	cfg.Host.KnownHosts = strings.TrimSpace(cfg.Host.KnownHosts)
	cfg.StacksDir = strings.TrimSpace(cfg.StacksDir)

	// maxPromptRounds bounds the re-prompt loop so a scripted (or stubborn)
	// prompt can never spin forever.
	const maxPromptRounds = 3
	for round := 0; ; round++ {
		if prompt != nil {
			if err := fillEmptyFields(&cfg, prompt); err != nil {
				return "", err
			}
		}
		err := config.ValidateShape(cfg)
		if err == nil {
			break
		}
		if prompt == nil {
			return "", fmt.Errorf("refusing to write an invalid config: %w", err)
		}
		if round+1 >= maxPromptRounds {
			return "", fmt.Errorf("still invalid after %d rounds of prompting: %w", maxPromptRounds, err)
		}
		if err := repromptOffendingField(&cfg, err, prompt); err != nil {
			return "", err
		}
	}

	key, err := expandField("host.key", cfg.Host.Key)
	if err != nil {
		return "", err
	}
	cfg.Host.Key = key
	kh, err := expandField("host.known_hosts", cfg.Host.KnownHosts)
	if err != nil {
		return "", err
	}
	cfg.Host.KnownHosts = kh

	// stacks_dir is a remote path — a leading ~ means the remote user's home
	// directory, so it must never be expanded locally here.

	data, err := yaml.Marshal(cfg)
	if err != nil {
		return "", fmt.Errorf("marshal config: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(resolved), 0o700); err != nil {
		return "", fmt.Errorf("create config directory: %w", err)
	}
	// O_EXCL makes the no-overwrite promise atomic: the Stat pre-check above
	// is advisory (a concurrent writer could slip in between the check and
	// the open), while O_EXCL fails at the kernel if the file exists.
	f, err := os.OpenFile(resolved, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return "", fmt.Errorf("%s already exists; remove it or point --config elsewhere; init never overwrites", resolved)
		}
		return "", fmt.Errorf("create %s: %w", resolved, err)
	}
	defer func() {
		// Surface a close failure (e.g. full disk flushing the last bytes)
		// but never mask a more meaningful earlier error.
		if cerr := f.Close(); cerr != nil && err == nil {
			err = fmt.Errorf("close %s: %w", resolved, cerr)
		}
	}()
	if _, err := f.Write(data); err != nil {
		return "", fmt.Errorf("write %s: %w", resolved, err)
	}
	return resolved, nil
}

// field describes one promptable config field: its name as the config
// validation errors spell it, the prompt label, and the default value.
type field struct {
	name   string
	label  string
	def    func() (string, error)
	getSet func(cfg *config.Config) *string
}

// promptFields lists the fields in prompt order.
var promptFields = []field{
	{
		name:  "host.address",
		label: "Container host address (\"host\" or \"host:port\")",
		def:   func() (string, error) { return "", nil }, // required, no default
		getSet: func(cfg *config.Config) *string {
			return &cfg.Host.Address
		},
	},
	{
		name:  "host.user",
		label: "SSH user to connect as",
		def:   currentUser,
		getSet: func(cfg *config.Config) *string {
			return &cfg.Host.User
		},
	},
	{
		name:  "host.key",
		label: "Path to the private SSH key",
		def:   func() (string, error) { return "~/.ssh/ctmgr_ed25519", nil },
		getSet: func(cfg *config.Config) *string {
			return &cfg.Host.Key
		},
	},
	{
		name:  "host.known_hosts",
		label: "Path to the known_hosts file",
		def:   func() (string, error) { return "~/.ssh/known_hosts", nil },
		getSet: func(cfg *config.Config) *string {
			return &cfg.Host.KnownHosts
		},
	},
	{
		name:  "stacks_dir",
		label: "Remote stacks directory",
		def:   func() (string, error) { return config.DefaultStacksDir, nil },
		getSet: func(cfg *config.Config) *string {
			return &cfg.StacksDir
		},
	},
}

// fillEmptyFields prompts for every still-empty field. An empty answer
// selects the field's default.
func fillEmptyFields(cfg *config.Config, prompt func(label, def string) (string, error)) error {
	for _, f := range promptFields {
		p := f.getSet(cfg)
		if *p != "" {
			continue
		}
		def, err := f.def()
		if err != nil {
			return fmt.Errorf("%s: %w", f.name, err)
		}
		v, err := ask(prompt, f.label, def)
		if err != nil {
			return err
		}
		*p = v
	}
	return nil
}

// repromptOffendingField maps a ValidateShape error back to its field and
// re-prompts exactly that one (even when it already has a value, so the user
// can fix it).
func repromptOffendingField(cfg *config.Config, shapeErr error, prompt func(label, def string) (string, error)) error {
	for _, f := range promptFields {
		if !strings.Contains(shapeErr.Error(), f.name) {
			continue
		}
		def, err := f.def()
		if err != nil {
			return fmt.Errorf("%s: %w", f.name, err)
		}
		v, err := ask(prompt, f.label+" — "+shapeErr.Error(), def)
		if err != nil {
			return err
		}
		*f.getSet(cfg) = v
		return nil
	}
	return fmt.Errorf("invalid config: %w", shapeErr)
}

// ask prompts once and normalizes the answer: surrounding whitespace is
// trimmed (typed noise, including the \r a CRLF terminal echoes), and an
// empty answer selects the default.
func ask(prompt func(label, def string) (string, error), label, def string) (string, error) {
	v, err := prompt(label, def)
	if err != nil {
		return "", fmt.Errorf("prompt: %w", err)
	}
	v = strings.TrimSpace(v)
	if v == "" {
		return def, nil
	}
	return v, nil
}

// currentUser is the OS user the command runs as; on failure (no passwd
// entry, no HOME) it yields "" and the user field is prompted without a
// default / rejected as required.
func currentUser() (string, error) {
	u, err := user.Current()
	if err != nil {
		return "", nil // best effort: fall through to a required-field prompt
	}
	return u.Username, nil
}

// expandField expands ~ in a config path, naming the field on failure.
func expandField(fieldName, p string) (string, error) {
	expanded, err := config.ExpandPath(p)
	if err != nil {
		return "", fmt.Errorf("%s: %w", fieldName, err)
	}
	return expanded, nil
}
