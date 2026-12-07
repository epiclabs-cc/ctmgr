package backup

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/epiclabs-cc/ctmgr/internal/config"
)

// writeTarball creates an empty .tar.gz file in dir with the given name and
// size, returning its path. ModTime is whatever the FS stamps.
func writeTarball(t *testing.T, dir, name string, size int64) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, make([]byte, size), 0o600); err != nil {
		t.Fatalf("writing %s: %v", path, err)
	}
	return path
}

// listCfg is a config whose backup dir points at a per-test temp dir.
func listCfg(t *testing.T) config.Config {
	t.Helper()
	return config.Config{Backup: config.BackupConfig{Dir: t.TempDir()}}
}

func TestLocalBackupsGroupsAcrossStacks(t *testing.T) {
	cfg := listCfg(t)
	dir := cfg.Backup.Dir
	if err := os.MkdirAll(filepath.Join(dir, "web"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "db"), 0o700); err != nil {
		t.Fatal(err)
	}
	writeTarball(t, filepath.Join(dir, "web"), "host1_web_20261207-0905_UTC.tar.gz", 300)
	writeTarball(t, filepath.Join(dir, "web"), "host1_web_20261206-0905_UTC.tar.gz", 200)
	writeTarball(t, filepath.Join(dir, "db"), "host1_db_20261207-0910_UTC.tar.gz", 100)
	// A foreign file in a stack dir must not create a group of its own, and a
	// stray top-level FILE must not be mistaken for a stack.
	writeTarball(t, dir, "stray_file.tar.gz", 50)

	groups, err := LocalBackups(cfg, "")
	if err != nil {
		t.Fatalf("LocalBackups = %v, want nil", err)
	}
	if len(groups) != 2 {
		t.Fatalf("got %d groups (%v), want 2 (db, web)", len(groups), groups)
	}
	// Groups are in lexical stack order: db, then web.
	if groups[0].Stack != "db" || groups[1].Stack != "web" {
		t.Errorf("stack order = %q, %q; want db, web", groups[0].Stack, groups[1].Stack)
	}
	web := groups[1]
	if len(web.Entries) != 2 {
		t.Fatalf("web has %d entries, want 2", len(web.Entries))
	}
	// Entries sorted by name (lexical == chronological for our names).
	if web.Entries[0].Name != "host1_web_20261206-0905_UTC.tar.gz" ||
		web.Entries[1].Name != "host1_web_20261207-0905_UTC.tar.gz" {
		t.Errorf("entries out of order: %q, %q", web.Entries[0].Name, web.Entries[1].Name)
	}
	if web.TotalSize != 500 {
		t.Errorf("web TotalSize = %d, want 500", web.TotalSize)
	}
	if db := groups[0]; db.TotalSize != 100 || len(db.Entries) != 1 {
		t.Errorf("db = %+v, want 1 entry totaling 100", db)
	}
}

func TestLocalBackupsEntryMetadata(t *testing.T) {
	cfg := listCfg(t)
	stackDir := filepath.Join(cfg.Backup.Dir, "web")
	if err := os.MkdirAll(stackDir, 0o700); err != nil {
		t.Fatal(err)
	}
	writeTarball(t, stackDir, "host1_web_20261207-0905_UTC.tar.gz", 1234)

	groups, err := LocalBackups(cfg, "")
	if err != nil || len(groups) != 1 {
		t.Fatalf("LocalBackups = (%v, %v), want one group and no error", groups, err)
	}
	e := groups[0].Entries[0]
	if e.Size != 1234 {
		t.Errorf("Size = %d, want 1234", e.Size)
	}
	fi, err := os.Stat(filepath.Join(stackDir, e.Name))
	if err != nil {
		t.Fatal(err)
	}
	if !e.ModTime.Equal(fi.ModTime()) {
		t.Errorf("ModTime = %v, want %v", e.ModTime, fi.ModTime())
	}
	if e.ModTime.After(time.Now()) {
		t.Errorf("ModTime %v is in the future", e.ModTime)
	}
}

func TestLocalBackupsFilterMatchAndMiss(t *testing.T) {
	cfg := listCfg(t)
	for _, s := range []string{"web", "api"} {
		if err := os.MkdirAll(filepath.Join(cfg.Backup.Dir, s), 0o700); err != nil {
			t.Fatal(err)
		}
		writeTarball(t, filepath.Join(cfg.Backup.Dir, s), "host1_"+s+"_20261207-0905_UTC.tar.gz", 10)
	}

	// Filter match: exactly one group, the filtered stack.
	groups, err := LocalBackups(cfg, "web")
	if err != nil {
		t.Fatalf("LocalBackups(web) = %v, want nil", err)
	}
	if len(groups) != 1 || groups[0].Stack != "web" || len(groups[0].Entries) != 1 {
		t.Fatalf("LocalBackups(web) = %+v, want only web's group", groups)
	}

	// Filter miss: an unknown stack yields ZERO groups and NO error — the cmd
	// layer renders the informative message.
	groups, err = LocalBackups(cfg, "nope")
	if err != nil {
		t.Fatalf("LocalBackups(nope) error = %v, want nil", err)
	}
	if len(groups) != 0 {
		t.Errorf("LocalBackups(nope) = %+v, want zero groups", groups)
	}
}

func TestLocalBackupsMissingBackupDirIsEmpty(t *testing.T) {
	// backup.dir that does not exist (nothing pulled yet): zero groups, nil
	// error — an empty listing is NOT an error.
	cfg := config.Config{Backup: config.BackupConfig{Dir: filepath.Join(t.TempDir(), "does-not-exist")}}

	groups, err := LocalBackups(cfg, "")
	if err != nil {
		t.Fatalf("LocalBackups = %v, want nil for a missing backup dir", err)
	}
	if len(groups) != 0 {
		t.Errorf("LocalBackups = %+v, want zero groups", groups)
	}
}

func TestLocalBackupsEmptyDir(t *testing.T) {
	cfg := listCfg(t) // dir exists but is empty
	groups, err := LocalBackups(cfg, "")
	if err != nil {
		t.Fatalf("LocalBackups = %v, want nil", err)
	}
	if len(groups) != 0 {
		t.Errorf("LocalBackups = %+v, want zero groups", groups)
	}
}

func TestLocalBackupsIgnoresForeignFiles(t *testing.T) {
	cfg := listCfg(t)
	stackDir := filepath.Join(cfg.Backup.Dir, "web")
	if err := os.MkdirAll(stackDir, 0o700); err != nil {
		t.Fatal(err)
	}
	writeTarball(t, stackDir, "host1_web_20261207-0905_UTC.tar.gz", 10) // a real backup
	writeTarball(t, stackDir, "host1_web_20261206-0905.tar", 10)        // .tar, not .tar.gz
	writeTarball(t, stackDir, "host1_web_20261205-0905.tgz", 10)        // .tgz
	writeTarball(t, stackDir, "README.txt", 10)                         // no suffix
	writeTarball(t, stackDir, "partial.tar.gz.partial", 10)             // suffix not at the end

	groups, err := LocalBackups(cfg, "")
	if err != nil {
		t.Fatalf("LocalBackups = %v, want nil", err)
	}
	// Only the one real backup survives; the stack still forms its group.
	if len(groups) != 1 || len(groups[0].Entries) != 1 {
		t.Fatalf("LocalBackups = %+v, want one group with exactly one entry", groups)
	}
	if groups[0].Entries[0].Name != "host1_web_20261207-0905_UTC.tar.gz" {
		t.Errorf("entry = %q, want only the real .tar.gz", groups[0].Entries[0].Name)
	}
	if groups[0].TotalSize != 10 {
		t.Errorf("TotalSize = %d, want 10 (foreign files contribute nothing)", groups[0].TotalSize)
	}
}

func TestLocalBackupsStackWithoutBackupsIsNoGroup(t *testing.T) {
	// A stack directory with zero .tar.gz files yields NO group (the
	// alternative — an empty group — would render a confusing "0 backups"
	// line; the cmd layer instead says there is nothing yet).
	cfg := listCfg(t)
	if err := os.MkdirAll(filepath.Join(cfg.Backup.Dir, "web"), 0o700); err != nil {
		t.Fatal(err)
	}

	groups, err := LocalBackups(cfg, "")
	if err != nil {
		t.Fatalf("LocalBackups = %v, want nil", err)
	}
	if len(groups) != 0 {
		t.Errorf("LocalBackups = %+v, want zero groups", groups)
	}
}

func TestLocalBackupsUnreadableDirIsError(t *testing.T) {
	// A real filesystem failure (not "missing") is an error: the cmd layer
	// maps it to the loud ctmgr: exit path.
	if os.Geteuid() == 0 {
		t.Skip("running as root: permission-based unreadability does not apply")
	}
	cfg := listCfg(t)
	dir := cfg.Backup.Dir
	stackDir := filepath.Join(dir, "web")
	if err := os.MkdirAll(stackDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(stackDir, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(stackDir, 0o700) })

	_, err := LocalBackups(cfg, "web")
	if err == nil {
		t.Fatal("LocalBackups = nil error, want an error for the unreadable stack dir")
	}
}
