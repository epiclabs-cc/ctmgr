package config

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

// The L7 contract: every ValidateShape field error is a typed FieldError
// whose Error() renders the message BYTE-IDENTICALLY to the pre-typing
// strings (the "host.address is required" message family is asserted
// verbatim in config_test.go and carried into user-facing output), and whose
// Field names the offending field's YAML path exactly — so callers (init's
// re-prompt loop) can route on the field instead of substring-matching text.

func TestFieldErrorErrorIsByteIdenticalToErr(t *testing.T) {
	inner := errors.New("host.address is required: the container host to connect to (e.g. \"host.example.com\" or \"host.example.com:2222\")")
	fe := &FieldError{Field: "host.address", Err: inner}
	if fe.Error() != inner.Error() {
		t.Errorf("FieldError.Error() = %q, want the inner error's text %q byte-identically", fe.Error(), inner.Error())
	}
}

func TestFieldErrorUnwrap(t *testing.T) {
	inner := errors.New("boom")
	fe := &FieldError{Field: "stacks_dir", Err: inner}
	if got := errors.Unwrap(fe); got != inner {
		t.Errorf("errors.Unwrap(fe) = %v, want the inner error %v", got, inner)
	}
	if !errors.Is(fe, inner) {
		t.Error("errors.Is(fe, inner) = false, want true through Unwrap")
	}
}

func TestFieldErrorSurvivesWrapping(t *testing.T) {
	// init and cmd wrap shape errors with fmt.Errorf("%w"): the tag must
	// stay reachable through the chain.
	fe := &FieldError{Field: "host.user", Err: errors.New("host.user is required")}
	wrapped := fmt.Errorf("still invalid after %d rounds: %w", 3, fe)
	var got *FieldError
	if !errors.As(wrapped, &got) {
		t.Fatalf("errors.As on a wrapped FieldError = false, want true")
	}
	if got.Field != "host.user" {
		t.Errorf("Field through wrap = %q, want %q", got.Field, "host.user")
	}
}

// TestValidateShapeFieldErrors is the routing table: for every wrapped site,
// the rendered message is EXACTLY the pre-typing string and the Field is the
// path the message itself spells.
func TestValidateShapeFieldErrors(t *testing.T) {
	validHC := func(addr string) HostConfig {
		return HostConfig{Address: addr, User: "u", Key: "k", KnownHosts: "kh"}
	}
	hostCfg := func(name, addr string) Config {
		return Config{Hosts: map[string]HostConfig{name: validHC(addr)}}
	}
	tests := []struct {
		name     string
		cfg      Config
		wantErr  string // the FULL rendered message
		wantPath string // FieldError.Field
	}{
		// Legacy block ("host.*" paths).
		{
			name:     "legacy missing address",
			cfg:      Config{},
			wantErr:  `host.address is required: the container host to connect to (e.g. "host.example.com" or "host.example.com:2222")`,
			wantPath: "host.address",
		},
		{
			name:     "legacy address with @",
			cfg:      Config{Host: HostConfig{Address: "u@h", User: "u", Key: "k", KnownHosts: "kh"}},
			wantErr:  `host.address "u@h" contains "@"; put the user in host.user, not in the address`,
			wantPath: "host.address",
		},
		{
			name:     "legacy address whitespace",
			cfg:      Config{Host: HostConfig{Address: "h ", User: "u", Key: "k", KnownHosts: "kh"}},
			wantErr:  `host.address "h " contains whitespace; use a bare host name or "host:port" without spaces`,
			wantPath: "host.address",
		},
		{
			name:     "legacy address malformed",
			cfg:      Config{Host: HostConfig{Address: "h:1:2", User: "u", Key: "k", KnownHosts: "kh"}},
			wantErr:  `host.address "h:1:2" is malformed; use "host" or "host:port" (bracket IPv6 literals: "[::1]:22")`,
			wantPath: "host.address",
		},
		{
			name:     "legacy address missing host name",
			cfg:      Config{Host: HostConfig{Address: ":22", User: "u", Key: "k", KnownHosts: "kh"}},
			wantErr:  `host.address ":22" is missing the host name; use "host" or "host:port"`,
			wantPath: "host.address",
		},
		{
			name:     "legacy address invalid port",
			cfg:      Config{Host: HostConfig{Address: "h:99999", User: "u", Key: "k", KnownHosts: "kh"}},
			wantErr:  `host.address "h:99999" has invalid port "99999"; port must be a number between 1 and 65535`,
			wantPath: "host.address",
		},
		{
			name:     "legacy missing user",
			cfg:      Config{Host: HostConfig{Address: "h", Key: "k", KnownHosts: "kh"}},
			wantErr:  `host.user is required: the SSH user to connect as (e.g. "ctmgr")`,
			wantPath: "host.user",
		},
		{
			name:     "legacy missing key",
			cfg:      Config{Host: HostConfig{Address: "h", User: "u", KnownHosts: "kh"}},
			wantErr:  `host.key is required: path to your private SSH key (e.g. "~/.ssh/id_ed25519"), or set CTMGR_SSH_KEY`,
			wantPath: "host.key",
		},
		{
			name:     "legacy missing known_hosts",
			cfg:      Config{Host: HostConfig{Address: "h", User: "u", Key: "k"}},
			wantErr:  `host.known_hosts is required: path to your known_hosts file (e.g. "~/.ssh/known_hosts"); fix: create it with ssh-keyscan <host> >> ~/.ssh/known_hosts`,
			wantPath: "host.known_hosts",
		},
		{
			// The global stacks_dir allowlist: Field is the bare key, the
			// text unchanged from validateStacksDir.
			name:     "global stacks_dir hostile",
			cfg:      Config{Host: validHC("h"), StacksDir: "$(evil)"},
			wantErr:  `stacks_dir "$(evil)" contains "$"; ` + stacksDirPolicy,
			wantPath: "stacks_dir",
		},
		// Multi-host ("hosts.<name>.*" paths).
		{
			name:     "hosts missing address",
			cfg:      hostCfg("default", ""),
			wantErr:  `hosts.default.address is required: the container host to connect to (e.g. "host.example.com" or "host.example.com:2222")`,
			wantPath: "hosts.default.address",
		},
		{
			// The two-field trap: the message names BOTH the address (the
			// offender) and the user (the fix). Field must say address.
			name:     "hosts address with @ names two fields",
			cfg:      hostCfg("web", "ops@h"),
			wantErr:  `hosts.web.address "ops@h" contains "@"; put the user in hosts.web.user, not in the address`,
			wantPath: "hosts.web.address",
		},
		{
			name:     "hosts missing user",
			cfg:      Config{Hosts: map[string]HostConfig{"web": {Address: "h", Key: "k", KnownHosts: "kh"}}},
			wantErr:  `hosts.web.user is required: the SSH user to connect as (e.g. "ctmgr")`,
			wantPath: "hosts.web.user",
		},
		{
			name:     "hosts missing key",
			cfg:      Config{Hosts: map[string]HostConfig{"web": {Address: "h", User: "u", KnownHosts: "kh"}}},
			wantErr:  `hosts.web.key is required: path to your private SSH key (e.g. "~/.ssh/id_ed25519")`,
			wantPath: "hosts.web.key",
		},
		{
			name:     "hosts missing known_hosts",
			cfg:      Config{Hosts: map[string]HostConfig{"web": {Address: "h", User: "u", Key: "k"}}},
			wantErr:  `hosts.web.known_hosts is required: path to your known_hosts file (e.g. "~/.ssh/known_hosts"); fix: create it with ssh-keyscan <host> >> ~/.ssh/known_hosts`,
			wantPath: "hosts.web.known_hosts",
		},
		{
			name:     "hosts stacks_dir hostile",
			cfg:      Config{Hosts: map[string]HostConfig{"web": {Address: "h", User: "u", Key: "k", KnownHosts: "kh", StacksDir: "$x"}}, StacksByHost: map[string]map[string]StackConfig{"web": nil}},
			wantErr:  `hosts.web.stacks_dir: stacks_dir "$x" contains "$"; ` + stacksDirPolicy,
			wantPath: "hosts.web.stacks_dir",
		},
		{
			// The hosts map key itself: no per-field prompt exists for it, but
			// the error is still tagged (Field "hosts") so routing code can
			// tell it apart from an untagged error.
			name:     "invalid host name",
			cfg:      hostCfg("bad.name", "h"),
			wantErr:  `hosts: invalid host name "bad.name"; host names may contain only letters, digits, underscore, dash (they must be file-name-safe and are used in stacks.<host> keys)`,
			wantPath: "hosts",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateShape(tc.cfg)
			if err == nil {
				t.Fatal("ValidateShape succeeded, want error")
			}
			if err.Error() != tc.wantErr {
				t.Errorf("message = %q, want the byte-identical pre-typing string %q", err.Error(), tc.wantErr)
			}
			var fe *FieldError
			if !errors.As(err, &fe) {
				t.Fatalf("errors.As(err, *FieldError) = false; ValidateShape field errors must be typed")
			}
			if fe.Field != tc.wantPath {
				t.Errorf("Field = %q, want %q", fe.Field, tc.wantPath)
			}
		})
	}
}

// TestValidateShapeNonFieldErrors: the sites the L7 design leaves untyped
// (backup schema fields, stacks keys) must NOT gain a FieldError — routing
// code treats their absence as the substring-fallback signal.
func TestValidateShapeNonFieldErrors(t *testing.T) {
	cfg := Config{Host: HostConfig{Address: "h", User: "u", Key: "k", KnownHosts: "kh"}, Backup: BackupConfig{Mode: "snapshot"}}
	err := ValidateShape(cfg)
	if err == nil {
		t.Fatal("ValidateShape succeeded, want error")
	}
	var fe *FieldError
	if errors.As(err, &fe) {
		t.Errorf("backup.mode error %q is unexpectedly a FieldError (Field %q)", err, fe.Field)
	}
	if !strings.Contains(err.Error(), `backup.mode "snapshot" is invalid`) {
		t.Errorf("message %q lost the backup field's own text", err)
	}
}
