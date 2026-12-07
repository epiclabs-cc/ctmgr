package onboard

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/epiclabs-cc/ctmgr/internal/ssh"
)

// recordKeygen captures the args of a runKeygen call and optionally fails
// with a wrapped exec.ErrNotFound, mimicking a missing binary.
func recordKeygen(err error) (func(args []string) error, *[][]string) {
	calls := [][]string{}
	return func(args []string) error {
		calls = append(calls, args)
		return err
	}, &calls
}

func TestGenerateKeyRefusesExistingFiles(t *testing.T) {
	dir := t.TempDir()
	for _, existing := range []string{"key", "key.pub"} {
		path := filepath.Join(dir, "key")
		_ = os.Remove(path)
		_ = os.Remove(path + ".pub")
		name := path
		if existing == "key.pub" {
			name = path + ".pub"
		}
		if err := os.WriteFile(name, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		run, _ := recordKeygen(nil)
		_, err := GenerateKey(path, "u", "h", run)
		if err == nil {
			t.Fatalf("GenerateKey with existing %s succeeded, want error", existing)
		}
		if !strings.Contains(err.Error(), "refusing to overwrite") {
			t.Errorf("error %q lacks the no-overwrite policy", err)
		}
	}
	// The keygen must never have run in either case.
}

func TestGenerateKeyArgs(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "key")
	run, calls := recordKeygen(nil)

	_, err := GenerateKey(path, "ctmgr", "host.example.com:2222", run)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	if len(*calls) != 1 {
		t.Fatalf("runKeygen called %d times, want once", len(*calls))
	}
	want := []string{"-t", "ed25519", "-f", path, "-N", "", "-C", "ctmgr ctmgr@host.example.com:2222", "-q"}
	if got := (*calls)[0]; strings.Join(got, " ") != strings.Join(want, " ") {
		t.Errorf("args = %v, want %v", got, want)
	}
}

func TestGenerateKeyMessage(t *testing.T) {
	dir := t.TempDir()
	run, _ := recordKeygen(nil)

	t.Run("non-default port", func(t *testing.T) {
		msg, err := GenerateKey(filepath.Join(dir, "k1"), "ctmgr", "host.example.com:2222", run)
		if err != nil {
			t.Fatalf("GenerateKey: %v", err)
		}
		if !strings.Contains(msg, "ssh-copy-id -i "+ssh.QuotePOSIX(filepath.Join(dir, "k1")+".pub")+" -p 2222 ctmgr@host.example.com") {
			t.Errorf("message %q lacks the port-aware ssh-copy-id command", msg)
		}
		if !strings.Contains(msg, "ssh-keyscan -p 2222 host.example.com >> ~/.ssh/known_hosts") {
			t.Errorf("message %q lacks the port-aware keyscan hint", msg)
		}
		if !strings.Contains(msg, "refuses unknown hosts") {
			t.Errorf("message %q lacks the strict host-key reminder (README wording)", msg)
		}
	})

	t.Run("default port", func(t *testing.T) {
		msg, err := GenerateKey(filepath.Join(dir, "k2"), "ctmgr", "host.example.com", run)
		if err != nil {
			t.Fatalf("GenerateKey: %v", err)
		}
		if !strings.Contains(msg, "ssh-copy-id -i "+ssh.QuotePOSIX(filepath.Join(dir, "k2")+".pub")+" ctmgr@host.example.com") {
			t.Errorf("message %q lacks the plain ssh-copy-id command", msg)
		}
		if strings.Contains(msg, "-p ") {
			t.Errorf("message %q carries -p for a default-port address", msg)
		}
		if !strings.Contains(msg, "ssh-keyscan host.example.com >> ~/.ssh/known_hosts") {
			t.Errorf("message %q lacks the plain keyscan hint", msg)
		}
	})
}

func TestGenerateKeyEmptyUserAddress(t *testing.T) {
	// The config-less fallback contract: empty user/address are omitted from
	// the comment and become placeholders in the printed commands, never a
	// silently broken "ssh-copy-id ... @" line.
	dir := t.TempDir()
	run, calls := recordKeygen(nil)
	msg, err := GenerateKey(filepath.Join(dir, "k"), "", "", run)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	want := []string{"-t", "ed25519", "-f", filepath.Join(dir, "k"), "-N", "", "-C", "ctmgr", "-q"}
	if got := (*calls)[0]; strings.Join(got, " ") != strings.Join(want, " ") {
		t.Errorf("args = %v, want %v", got, want)
	}
	if !strings.Contains(msg, "ssh-copy-id -i "+ssh.QuotePOSIX(filepath.Join(dir, "k")+".pub")+" <user>@<host>") {
		t.Errorf("message %q lacks the placeholder ssh-copy-id command", msg)
	}
	if !strings.Contains(msg, "ssh-keyscan <host> >> ~/.ssh/known_hosts") {
		t.Errorf("message %q lacks the placeholder keyscan command", msg)
	}
	if !strings.Contains(msg, "replace the <user>/<host> placeholders") {
		t.Errorf("message %q lacks the complete-the-placeholders note", msg)
	}
	if strings.Contains(msg, ">> @") || strings.Contains(msg, ".pub @") {
		t.Errorf("message %q contains an empty user@target fragment", msg)
	}
}

func TestGenerateKeyAddressOnly(t *testing.T) {
	// A user-less address stays a valid ssh-copy-id invocation: ssh-copy-id
	// accepts a bare host and the remote ssh picks the local username.
	dir := t.TempDir()
	run, calls := recordKeygen(nil)
	msg, err := GenerateKey(filepath.Join(dir, "k"), "", "host.example.com", run)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	want := []string{"-t", "ed25519", "-f", filepath.Join(dir, "k"), "-N", "", "-C", "ctmgr host.example.com", "-q"}
	if got := (*calls)[0]; strings.Join(got, " ") != strings.Join(want, " ") {
		t.Errorf("args = %v, want %v", got, want)
	}
	if !strings.Contains(msg, "ssh-copy-id -i "+ssh.QuotePOSIX(filepath.Join(dir, "k")+".pub")+" host.example.com") {
		t.Errorf("message %q lacks the user-less ssh-copy-id command", msg)
	}
	if strings.Contains(msg, "placeholder") {
		t.Errorf("message %q should not carry the placeholders note when the address is known", msg)
	}
}

func TestGenerateKeySpacedPathIsQuoted(t *testing.T) {
	// A key path containing a space must reach the printed commands quoted:
	// an unquoted interpolation would paste as two shell words (the command
	// silently targets the wrong path) and is command-injection adjacent.
	dir := t.TempDir()
	path := filepath.Join(dir, "my keys", "id_ed25519")
	run, _ := recordKeygen(nil)
	msg, err := GenerateKey(path, "ctmgr", "host.example.com", run)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	pubQuoted := ssh.QuotePOSIX(path + ".pub")
	if !strings.Contains(msg, "ssh-copy-id -i "+pubQuoted+" ctmgr@host.example.com") {
		t.Errorf("message %q lacks the single-quoted ssh-copy-id command", msg)
	}
	// The unquoted interpolation form must appear nowhere: right after the
	// -i flag (which is where it used to be printed) it would split into
	// words in any shell.
	if strings.Contains(msg, "-i "+path+".pub") {
		t.Errorf("message %q contains an unquoted -i <path>.pub interpolation", msg)
	}
	if !strings.Contains(msg, "public key:  "+pubQuoted) {
		t.Errorf("message %q does not quote the public-key display path", msg)
	}
	if !strings.Contains(msg, "private key: "+ssh.QuotePOSIX(path)) {
		t.Errorf("message %q does not quote the private-key display path", msg)
	}
}

func TestGenerateKeyMissingBinary(t *testing.T) {
	dir := t.TempDir()
	// exec.Command reports a missing binary as exec.ErrNotFound; GenerateKey
	// must map it to an actionable message, not leak the wrapped error.
	run, calls := recordKeygen(fmt.Errorf("exec: %w", exec.ErrNotFound))
	_, err := GenerateKey(filepath.Join(dir, "key"), "u", "h", run)
	if err == nil {
		t.Fatal("GenerateKey with a missing ssh-keygen succeeded, want error")
	}
	if !strings.Contains(err.Error(), "ssh-keygen not found") || !strings.Contains(err.Error(), "openssh-client") {
		t.Errorf("error %q is not the actionable missing-ssh-keygen message", err)
	}
	if len(*calls) != 1 {
		t.Errorf("runKeygen called %d times, want once", len(*calls))
	}
}

func TestGenerateKeyRunnerFailureSurfaces(t *testing.T) {
	dir := t.TempDir()
	run, _ := recordKeygen(errors.New("boom"))
	_, err := GenerateKey(filepath.Join(dir, "key"), "u", "h", run)
	if err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("GenerateKey = %v, want the runner error surfaced", err)
	}
}

func TestGenerateKeyLocalBinaryEndToEnd(t *testing.T) {
	// The nil-runner wiring: only meaningful where ssh-keygen is installed.
	if _, err := exec.LookPath("ssh-keygen"); err != nil {
		t.Skip("ssh-keygen not installed")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "key")
	msg, err := GenerateKey(path, "ctmgr-test", "host.example.com", nil)
	if err != nil {
		t.Fatalf("GenerateKey (local binary): %v", err)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatalf("ssh-keygen did not produce %s: %v", path, err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("private key mode = %04o, want 0600", fi.Mode().Perm())
	}
	if _, err := os.Stat(path + ".pub"); err != nil {
		t.Fatalf("ssh-keygen did not produce %s.pub: %v", path, err)
	}
	pub, err := os.ReadFile(path + ".pub")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(pub), "ctmgr ctmgr-test@host.example.com") {
		t.Errorf("pubkey comment = %q, want it to end in the ctmgr comment", pub)
	}
	if !strings.Contains(msg, "ssh-copy-id") {
		t.Errorf("message %q lacks the install command", msg)
	}
}
