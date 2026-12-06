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

	t.Run("env ~ is expanded", func(t *testing.T) {
		// A literal ~ in CTMGR_CONFIG must resolve against the home dir
		// (review L9), exactly like host.key/known_hosts in the config file.
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv(envConfigPath, "~/x.yaml")
		got, err := resolveConfigPath("")
		if err != nil {
			t.Fatal(err)
		}
		if want := filepath.Join(home, "x.yaml"); got != want {
			t.Errorf("resolveConfigPath = %q, want %q", got, want)
		}
	})

	t.Run("flag ~ is expanded", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		got, err := resolveConfigPath("~/x.yaml")
		if err != nil {
			t.Fatal(err)
		}
		if want := filepath.Join(home, "x.yaml"); got != want {
			t.Errorf("resolveConfigPath = %q, want %q", got, want)
		}
	})
}
