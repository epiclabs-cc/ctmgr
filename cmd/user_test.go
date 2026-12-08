package cmd

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/epiclabs-cc/ctmgr/internal/store"
)

// writeUserConfig writes a temp config YAML whose serve section points the
// database at a per-test temp file, and returns (configPath, dbPath). Every
// user-command test runs against its own database — no cross-test state.
func writeUserConfig(t *testing.T) (configPath, dbPath string) {
	t.Helper()
	dir := t.TempDir()
	dbPath = filepath.Join(dir, "ctmgr.db")
	configPath = filepath.Join(dir, "config.yaml")
	yaml := "serve:\n  db: " + dbPath + "\n"
	if err := os.WriteFile(configPath, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	return configPath, dbPath
}

// openUserStore opens the test's database directly (bypassing the CLI) to
// assert on what actually landed.
func openUserStore(t *testing.T, dbPath string) *store.Store {
	t.Helper()
	s, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestUserAddAdminThenList(t *testing.T) {
	cfgPath, dbPath := writeUserConfig(t)
	ctx := context.Background()

	var out strings.Builder
	if err := runUserAdd(ctx, cfgPath, "Boss", true, true, strings.NewReader("longenough\n"), &out); err != nil {
		t.Fatalf("runUserAdd(--admin): %v", err)
	}
	if !strings.Contains(out.String(), "boss created (admin)") {
		t.Errorf("add output = %q, want it to name the normalized username and the admin role", out.String())
	}

	out.Reset()
	if err := runUserList(ctx, cfgPath, &out); err != nil {
		t.Fatalf("runUserList: %v", err)
	}
	got := out.String()
	for _, want := range []string{"USERNAME", "ADMIN", "CREATED"} {
		if !strings.Contains(got, want) {
			t.Errorf("list output missing header column %q:\n%s", want, got)
		}
	}
	if !strings.Contains(got, "boss") {
		t.Errorf("list output missing the username:\n%s", got)
	}
	// The admin column must say yes for the --admin bootstrap.
	if !strings.Contains(got, "boss") || !strings.Contains(got, "yes") {
		t.Errorf("list output = %q; want boss with the admin flag (yes)", got)
	}
	_ = dbPath
}

func TestUserAddNonAdminThenList(t *testing.T) {
	cfgPath, _ := writeUserConfig(t)
	ctx := context.Background()

	var out strings.Builder
	if err := runUserAdd(ctx, cfgPath, "Viewer", false, true, strings.NewReader("longenough\n"), &out); err != nil {
		t.Fatalf("runUserAdd: %v", err)
	}
	if !strings.Contains(out.String(), "viewer created (user)") {
		t.Errorf("add output = %q, want the non-admin role", out.String())
	}

	out.Reset()
	if err := runUserList(ctx, cfgPath, &out); err != nil {
		t.Fatalf("runUserList: %v", err)
	}
	if got := out.String(); !strings.Contains(got, "viewer") || strings.Contains(got, "yes") {
		t.Errorf("list output = %q; want viewer listed as a non-admin (no admin flag)", got)
	}
}

func TestUserRemoveLastAdminRefused(t *testing.T) {
	cfgPath, _ := writeUserConfig(t)
	ctx := context.Background()

	var out strings.Builder
	if err := runUserAdd(ctx, cfgPath, "boss", true, true, strings.NewReader("longenough\n"), &out); err != nil {
		t.Fatalf("runUserAdd: %v", err)
	}

	err := runUserRemove(ctx, cfgPath, "boss", &out)
	if err == nil {
		t.Fatal("runUserRemove(last admin): want an error, got none")
	}
	for _, want := range []string{"last admin", "user add"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("remove error = %v; want it to be actionable (mention %q)", err, want)
		}
	}

	// The refusal kept the user.
	out.Reset()
	if err := runUserList(ctx, cfgPath, &out); err != nil {
		t.Fatalf("runUserList: %v", err)
	}
	if got := out.String(); !strings.Contains(got, "boss") {
		t.Errorf("list after refused remove = %q; want boss still present", got)
	}
}

func TestUserRemoveNonLastAdminSucceeds(t *testing.T) {
	cfgPath, _ := writeUserConfig(t)
	ctx := context.Background()

	var out strings.Builder
	for _, name := range []string{"boss", "deputy"} {
		if err := runUserAdd(ctx, cfgPath, name, true, true, strings.NewReader("longenough\n"), &out); err != nil {
			t.Fatalf("runUserAdd(%s): %v", name, err)
		}
	}

	out.Reset()
	if err := runUserRemove(ctx, cfgPath, "deputy", &out); err != nil {
		t.Fatalf("runUserRemove(one of two admins): %v", err)
	}
	if got := out.String(); !strings.Contains(got, "deputy removed") {
		t.Errorf("remove output = %q, want the removed confirmation", got)
	}

	out.Reset()
	if err := runUserList(ctx, cfgPath, &out); err != nil {
		t.Fatalf("runUserList: %v", err)
	}
	got := out.String()
	if strings.Contains(got, "deputy") {
		t.Errorf("list after remove still shows deputy:\n%s", got)
	}
	if !strings.Contains(got, "boss") {
		t.Errorf("list after remove lost boss:\n%s", got)
	}
}

func TestUserAddDuplicateUsername(t *testing.T) {
	cfgPath, _ := writeUserConfig(t)
	ctx := context.Background()

	var out strings.Builder
	if err := runUserAdd(ctx, cfgPath, "dup", false, true, strings.NewReader("longenough\n"), &out); err != nil {
		t.Fatalf("runUserAdd(first): %v", err)
	}
	// Case is normalized, so DUP collides with dup.
	err := runUserAdd(ctx, cfgPath, "DUP", false, true, strings.NewReader("longenough\n"), &out)
	if err == nil {
		t.Fatal("runUserAdd(duplicate): want an error, got none")
	}
	if !strings.Contains(err.Error(), "already taken") {
		t.Errorf("duplicate error = %v, want it to name the conflict", err)
	}
}

func TestUserAddShortPassword(t *testing.T) {
	cfgPath, _ := writeUserConfig(t)
	ctx := context.Background()

	var out strings.Builder
	err := runUserAdd(ctx, cfgPath, "someone", false, true, strings.NewReader("short\n"), &out)
	if err == nil {
		t.Fatal("runUserAdd(short password): want an error, got none")
	}
	if !strings.Contains(err.Error(), "too short") {
		t.Errorf("short-password error = %v, want it to say the password is too short", err)
	}
}

func TestUserAddNonTerminalStdinRefused(t *testing.T) {
	cfgPath, dbPath := writeUserConfig(t)
	ctx := context.Background()

	var out strings.Builder
	// passwordStdin=false routes to the interactive prompt; under the test
	// runner stdin is never a terminal (promptPasswordTwice checks
	// os.Stdin), so the call must fail with the actionable
	// --password-stdin pointer — and must not have written anything.
	err := runUserAdd(ctx, cfgPath, "scripted", false, false, strings.NewReader("longenough\n"), &out)
	if err == nil {
		t.Fatal("runUserAdd(non-terminal stdin, no --password-stdin): want an error, got none")
	}
	if !strings.Contains(err.Error(), "--password-stdin") {
		t.Errorf("non-terminal error = %v, want it to point at --password-stdin", err)
	}

	// Zero DB writes: the store must hold no users (and the tables exist,
	// so opening it again must succeed cleanly).
	s := openUserStore(t, dbPath)
	n, err := s.CountUsers(ctx)
	if err != nil {
		t.Fatalf("CountUsers: %v", err)
	}
	if n != 0 {
		t.Errorf("CountUsers after refused run = %d, want 0", n)
	}
}
