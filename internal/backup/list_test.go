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

// writeLocalTarball creates an empty .tar.gz under the two-level local
// layout: <backupDir>/<host>/<stack>/<name> (ADR-0004, amended 2026-12-07).
func writeLocalTarball(t *testing.T, backupDir, host, stack, name string, size int64) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(backupDir, host, stack), 0o700); err != nil {
		t.Fatal(err)
	}
	writeTarball(t, filepath.Join(backupDir, host, stack), name, size)
}

// listCfg is a config whose backup dir points at a per-test temp dir.
func listCfg(t *testing.T) config.Config {
	t.Helper()
	return config.Config{Backup: config.BackupConfig{Dir: t.TempDir()}}
}

func TestLocalBackupsGroupsAcrossStacks(t *testing.T) {
	cfg := listCfg(t)
	dir := cfg.Backup.Dir
	writeLocalTarball(t, dir, "host1", "web", "host1_web_20261207-0905_UTC.tar.gz", 300)
	writeLocalTarball(t, dir, "host1", "web", "host1_web_20261206-0905_UTC.tar.gz", 200)
	writeLocalTarball(t, dir, "host1", "db", "host1_db_20261207-0910_UTC.tar.gz", 100)
	// A foreign file in a stack dir must not become a backup, and a stray
	// top-level FILE must not be mistaken for a host.
	writeTarball(t, filepath.Join(dir, "host1", "web"), "stray_readme.txt", 50)
	writeTarball(t, dir, "stray_top.tar.gz", 50)

	groups, err := LocalBackups(cfg, "", "")
	if err != nil {
		t.Fatalf("LocalBackups = %v, want nil", err)
	}
	if len(groups) != 2 {
		t.Fatalf("got %d groups (%v), want 2 (db, web)", len(groups), groups)
	}
	// Groups are host-major, in lexical (host, stack) order: db, then web.
	if groups[0].Host != "host1" || groups[0].Stack != "db" ||
		groups[1].Host != "host1" || groups[1].Stack != "web" {
		t.Errorf("group order = %+v, %+v; want host1/db, host1/web", groups[0], groups[1])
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

func TestLocalBackupsHostMajorGrouping(t *testing.T) {
	// Two hosts backing up the same stacks: groups are per (host, stack),
	// ordered host-major — ALL of host1's stacks before host2's.
	cfg := listCfg(t)
	dir := cfg.Backup.Dir
	writeLocalTarball(t, dir, "he-ct01", "web", "he-ct01_web_20261207-0905_UTC.tar.gz", 10)
	writeLocalTarball(t, dir, "he-ct01", "api", "he-ct01_api_20261207-0905_UTC.tar.gz", 10)
	writeLocalTarball(t, dir, "he-ct02", "web", "he-ct02_web_20261207-0905_UTC.tar.gz", 10)
	writeLocalTarball(t, dir, "he-ct02", "api", "he-ct02_api_20261207-0905_UTC.tar.gz", 10)

	groups, err := LocalBackups(cfg, "", "")
	if err != nil {
		t.Fatalf("LocalBackups = %v, want nil", err)
	}
	if len(groups) != 4 {
		t.Fatalf("got %d groups, want 4", len(groups))
	}
	wantOrder := []string{"he-ct01/api", "he-ct01/web", "he-ct02/api", "he-ct02/web"}
	for i, g := range groups {
		if got := g.Host + "/" + g.Stack; got != wantOrder[i] {
			t.Errorf("group %d = %q, want %q", i, got, wantOrder[i])
		}
	}
}

func TestLocalBackupsFilterMatchesAcrossHosts(t *testing.T) {
	// The stack filter matches stack directories across hosts: the same
	// stack under two hosts yields BOTH groups (nothing else leaks in).
	cfg := listCfg(t)
	dir := cfg.Backup.Dir
	writeLocalTarball(t, dir, "he-ct01", "web", "he-ct01_web_20261207-0905_UTC.tar.gz", 10)
	writeLocalTarball(t, dir, "he-ct01", "db", "he-ct01_db_20261207-0905_UTC.tar.gz", 10)
	writeLocalTarball(t, dir, "he-ct02", "web", "he-ct02_web_20261207-0905_UTC.tar.gz", 10)

	groups, err := LocalBackups(cfg, "", "web")
	if err != nil {
		t.Fatalf("LocalBackups(web) = %v, want nil", err)
	}
	if len(groups) != 2 {
		t.Fatalf("LocalBackups(web) = %+v, want both hosts' web groups", groups)
	}
	if groups[0].Host+"/"+groups[0].Stack != "he-ct01/web" ||
		groups[1].Host+"/"+groups[1].Stack != "he-ct02/web" {
		t.Errorf("groups = %v, want he-ct01/web then he-ct02/web", groups)
	}

	// A filter matching no stack anywhere yields zero groups, no error.
	groups, err = LocalBackups(cfg, "", "nope")
	if err != nil {
		t.Fatalf("LocalBackups(nope) error = %v, want nil", err)
	}
	if len(groups) != 0 {
		t.Errorf("LocalBackups(nope) = %+v, want zero groups", groups)
	}
}

func TestLocalBackupsEmptyHostDirSkipped(t *testing.T) {
	// A hostname dir with no stack dirs is skipped: no group, no error.
	cfg := listCfg(t)
	dir := cfg.Backup.Dir
	if err := os.MkdirAll(filepath.Join(dir, "ghost-host"), 0o700); err != nil {
		t.Fatal(err)
	}
	writeLocalTarball(t, dir, "he-ct01", "web", "he-ct01_web_20261207-0905_UTC.tar.gz", 10)

	groups, err := LocalBackups(cfg, "", "")
	if err != nil {
		t.Fatalf("LocalBackups = %v, want nil", err)
	}
	if len(groups) != 1 || groups[0].Host != "he-ct01" {
		t.Errorf("LocalBackups = %+v, want only he-ct01's group (ghost-host skipped)", groups)
	}
}

func TestLocalBackupsEntryMetadata(t *testing.T) {
	cfg := listCfg(t)
	stackDir := filepath.Join(cfg.Backup.Dir, "host1", "web")
	if err := os.MkdirAll(stackDir, 0o700); err != nil {
		t.Fatal(err)
	}
	writeTarball(t, stackDir, "host1_web_20261207-0905_UTC.tar.gz", 1234)

	groups, err := LocalBackups(cfg, "", "")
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
		writeLocalTarball(t, cfg.Backup.Dir, "host1", s, "host1_"+s+"_20261207-0905_UTC.tar.gz", 10)
	}

	// Filter match: exactly one group, the filtered stack.
	groups, err := LocalBackups(cfg, "", "web")
	if err != nil {
		t.Fatalf("LocalBackups(web) = %v, want nil", err)
	}
	if len(groups) != 1 || groups[0].Host != "host1" || groups[0].Stack != "web" || len(groups[0].Entries) != 1 {
		t.Fatalf("LocalBackups(web) = %+v, want only host1/web's group", groups)
	}

	// Filter miss: an unknown stack yields ZERO groups and NO error — the cmd
	// layer renders the informative message.
	groups, err = LocalBackups(cfg, "", "nope")
	if err != nil {
		t.Fatalf("LocalBackups(nope) error = %v, want nil", err)
	}
	if len(groups) != 0 {
		t.Errorf("LocalBackups(nope) = %+v, want zero groups", groups)
	}
}

func TestLocalBackupsHostFilterMatchesOneHostDir(t *testing.T) {
	// The host filter prunes the traversal at the hostname level: only that
	// hostname directory's groups come back — NOT the config's hosts: entry
	// name (ADR-0012; the dir names are the container hosts' own hostnames
	// as reported at pull time).
	cfg := listCfg(t)
	dir := cfg.Backup.Dir
	writeLocalTarball(t, dir, "he-ct01", "web", "he-ct01_web_20261207-0905_UTC.tar.gz", 10)
	writeLocalTarball(t, dir, "he-ct01", "db", "he-ct01_db_20261207-0905_UTC.tar.gz", 10)
	writeLocalTarball(t, dir, "he-ct02", "web", "he-ct02_web_20261207-0905_UTC.tar.gz", 10)

	groups, err := LocalBackups(cfg, "he-ct01", "")
	if err != nil {
		t.Fatalf("LocalBackups(he-ct01) = %v, want nil", err)
	}
	if len(groups) != 2 {
		t.Fatalf("LocalBackups(he-ct01) = %+v, want exactly he-ct01's two groups", groups)
	}
	for _, g := range groups {
		if g.Host != "he-ct01" {
			t.Errorf("group %s/%s leaked in through the host filter", g.Host, g.Stack)
		}
	}

	// Host filter + stack filter compose: one group.
	groups, err = LocalBackups(cfg, "he-ct01", "db")
	if err != nil {
		t.Fatalf("LocalBackups(he-ct01, db) = %v, want nil", err)
	}
	if len(groups) != 1 || groups[0].Host != "he-ct01" || groups[0].Stack != "db" {
		t.Errorf("LocalBackups(he-ct01, db) = %+v, want exactly he-ct01/db", groups)
	}
}

func TestLocalBackupsHostFilterMissIsZeroGroupsNoError(t *testing.T) {
	// An unknown hostname yields ZERO groups and NO error — the cmd layer
	// renders the informative message. Nothing on disk is consulted for a
	// host that was never pulled.
	cfg := listCfg(t)
	writeLocalTarball(t, cfg.Backup.Dir, "he-ct01", "web", "he-ct01_web_20261207-0905_UTC.tar.gz", 10)

	groups, err := LocalBackups(cfg, "ghost-host", "")
	if err != nil {
		t.Fatalf("LocalBackups(ghost-host) error = %v, want nil", err)
	}
	if len(groups) != 0 {
		t.Errorf("LocalBackups(ghost-host) = %+v, want zero groups", groups)
	}
}

func TestLocalBackupsMissingBackupDirIsEmpty(t *testing.T) {
	// backup.dir that does not exist (nothing pulled yet): zero groups, nil
	// error — an empty listing is NOT an error.
	cfg := config.Config{Backup: config.BackupConfig{Dir: filepath.Join(t.TempDir(), "does-not-exist")}}

	groups, err := LocalBackups(cfg, "", "")
	if err != nil {
		t.Fatalf("LocalBackups = %v, want nil for a missing backup dir", err)
	}
	if len(groups) != 0 {
		t.Errorf("LocalBackups = %+v, want zero groups", groups)
	}
}

func TestLocalBackupsEmptyDir(t *testing.T) {
	cfg := listCfg(t) // dir exists but is empty
	groups, err := LocalBackups(cfg, "", "")
	if err != nil {
		t.Fatalf("LocalBackups = %v, want nil", err)
	}
	if len(groups) != 0 {
		t.Errorf("LocalBackups = %+v, want zero groups", groups)
	}
}

func TestLocalBackupsIgnoresForeignFiles(t *testing.T) {
	cfg := listCfg(t)
	stackDir := filepath.Join(cfg.Backup.Dir, "host1", "web")
	if err := os.MkdirAll(stackDir, 0o700); err != nil {
		t.Fatal(err)
	}
	writeTarball(t, stackDir, "host1_web_20261207-0905_UTC.tar.gz", 10) // a real backup
	writeTarball(t, stackDir, "host1_web_20261206-0905.tar", 10)        // .tar, not .tar.gz
	writeTarball(t, stackDir, "host1_web_20261205-0905.tgz", 10)        // .tgz
	writeTarball(t, stackDir, "README.txt", 10)                         // no suffix
	writeTarball(t, stackDir, "partial.tar.gz.partial", 10)             // suffix not at the end

	groups, err := LocalBackups(cfg, "", "")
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
	if err := os.MkdirAll(filepath.Join(cfg.Backup.Dir, "host1", "web"), 0o700); err != nil {
		t.Fatal(err)
	}

	groups, err := LocalBackups(cfg, "", "")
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
	stackDir := filepath.Join(dir, "host1", "web")
	if err := os.MkdirAll(stackDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(stackDir, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(stackDir, 0o700) })

	_, err := LocalBackups(cfg, "", "web")
	if err == nil {
		t.Fatal("LocalBackups = nil error, want an error for the unreadable stack dir")
	}
}
