package cmd

import (
	"path/filepath"
	"testing"
)

func TestResolveConfigPath(t *testing.T) {
	t.Run("flag wins", func(t *testing.T) {
		t.Setenv(envConfigPath, "/env/path.yaml")
		got, err := resolveConfigPath("/flag/path.yaml")
		if err != nil {
			t.Fatal(err)
		}
		if got != "/flag/path.yaml" {
			t.Errorf("resolveConfigPath = %q, want the flag path", got)
		}
	})

	t.Run("env second", func(t *testing.T) {
		t.Setenv(envConfigPath, "/env/path.yaml")
		got, err := resolveConfigPath("")
		if err != nil {
			t.Fatal(err)
		}
		if got != "/env/path.yaml" {
			t.Errorf("resolveConfigPath = %q, want the env path", got)
		}
	})

	t.Run("env empty is ignored", func(t *testing.T) {
		t.Setenv(envConfigPath, "")
		home := t.TempDir()
		t.Setenv("HOME", home)
		got, err := resolveConfigPath("")
		if err != nil {
			t.Fatal(err)
		}
		want := filepath.Join(home, ".config", "ctmgr", "config.yaml")
		if got != want {
			t.Errorf("resolveConfigPath = %q, want default %q", got, want)
		}
	})
}
