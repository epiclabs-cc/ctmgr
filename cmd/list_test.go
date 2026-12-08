package cmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/epiclabs-cc/ctmgr/internal/backup"
	"github.com/epiclabs-cc/ctmgr/internal/config"
)

// writeBackup creates an empty .tar.gz file in dir (created if needed) with
// the given size in bytes.
func writeBackup(t *testing.T, dir, name string, size int64) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), make([]byte, size), 0o600); err != nil {
		t.Fatal(err)
	}
}

// listCfgs returns a config whose backup.dir is a per-test temp dir. The
// listing tests run against the real filesystem — no runner: the listing is
// purely local (that is its point).
func listCfgs(t *testing.T) config.Config {
	t.Helper()
	return config.Config{Backup: config.BackupConfig{Dir: t.TempDir()}}
}

// localBackupsForTest is the same listing call renderListBackups receives
// from runListBackups, so the tests exercise the real library seam.
func localBackupsForTest(cfg config.Config, stack string) ([]backup.StackBackups, error) {
	return backup.LocalBackups(cfg, "", stack)
}

func TestRunListBackupsFullListingRender(t *testing.T) {
	cfg := listCfgs(t)
	dir := cfg.Backup.Dir
	// Out-of-order creation on disk: the listing must still come out sorted
	// by name (lexical == chronological for our tarball names).
	writeBackup(t, filepath.Join(dir, "host1", "web"), "host1_web_20261207-0905_UTC.tar.gz", 12_700_000) // 12.1 MB
	writeBackup(t, filepath.Join(dir, "host1", "web"), "host1_web_20261206-0905_UTC.tar.gz", 15_000)     // 14.6 KB
	writeBackup(t, filepath.Join(dir, "host1", "db"), "host1_db_20261207-0910_UTC.tar.gz", 500)          // 500 B

	groups, err := localBackupsForTest(cfg, "")
	if err != nil {
		t.Fatalf("localBackupsForTest = %v, want nil", err)
	}
	var out strings.Builder
	if err := printBackupGroups(&out, groups); err != nil {
		t.Fatalf("printBackupGroups = %v, want nil", err)
	}

	got := out.String()
	if !strings.Contains(got, "host1/db: 1 backups, 500 B") {
		t.Errorf("output %q: want db's host/stack header", got)
	}
	if !strings.Contains(got, "host1/web: 2 backups, "+humanSize(12_715_000)) {
		t.Errorf("output %q: want web's host/stack header with the summed total", got)
	}
	// Rows are sorted by name, indented two spaces, and name/size-aligned.
	if !strings.Contains(got, "  host1_web_20261206-0905_UTC.tar.gz   14.6 KB   ") {
		t.Errorf("output %q: want web's older row first, aligned", got)
	}
	if !strings.Contains(got, "  host1_web_20261207-0905_UTC.tar.gz   12.1 MB   ") {
		t.Errorf("output %q: want web's newer row", got)
	}
	// ModTime renders "2006-01-02 15:04" in local time — fresh files, so
	// today's local date must appear.
	if !strings.Contains(got, "   "+time.Now().Format("2006-01-02")+" ") {
		t.Errorf("output %q: want the local-date column", got)
	}
	// The two groups come out in host-major lexical order: db before web.
	if strings.Index(got, "host1/db: 1 backups") > strings.Index(got, "host1/web: 2 backups") {
		t.Errorf("output %q: groups not in lexical (host, stack) order", got)
	}
}

func TestRunListBackupsHostMajorGroupsRender(t *testing.T) {
	// Backups pulled from two hosts: each (host, stack) group renders its
	// own host/stack header, all of host1 before he-ct02.
	cfg := listCfgs(t)
	dir := cfg.Backup.Dir
	writeBackup(t, filepath.Join(dir, "he-ct01", "web"), "he-ct01_web_20261207-0905_UTC.tar.gz", 1024)
	writeBackup(t, filepath.Join(dir, "he-ct01", "db"), "he-ct01_db_20261207-0905_UTC.tar.gz", 1024)
	writeBackup(t, filepath.Join(dir, "he-ct02", "web"), "he-ct02_web_20261207-0905_UTC.tar.gz", 1024)

	groups, err := localBackupsForTest(cfg, "")
	if err != nil {
		t.Fatalf("localBackupsForTest = %v, want nil", err)
	}
	var out strings.Builder
	if err := printBackupGroups(&out, groups); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	for _, want := range []string{
		"he-ct01/db: 1 backups, 1.0 KB",
		"he-ct01/web: 1 backups, 1.0 KB",
		"he-ct02/web: 1 backups, 1.0 KB",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("output %q: want the header %q", got, want)
		}
	}
	idx := func(s string) int { return strings.Index(got, s) }
	if idx("he-ct01/db") >= idx("he-ct01/web") || idx("he-ct01/web") >= idx("he-ct02/web") {
		t.Errorf("output %q: groups not in host-major (host, stack) order", got)
	}
}

func TestRunListBackupsFilterMatch(t *testing.T) {
	cfg := listCfgs(t)
	for _, s := range []string{"web", "api"} {
		writeBackup(t, filepath.Join(cfg.Backup.Dir, "host1", s), "host1_"+s+"_20261207-0905_UTC.tar.gz", 1024)
	}

	groups, err := localBackupsForTest(cfg, "web")
	if err != nil || len(groups) != 1 || groups[0].Host != "host1" || groups[0].Stack != "web" || len(groups[0].Entries) != 1 {
		t.Fatalf("filter(web) = (%+v, %v), want exactly host1/web's group", groups, err)
	}
	var out strings.Builder
	if err := printBackupGroups(&out, groups); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); strings.Contains(got, "api") {
		t.Errorf("output %q: the api group leaked through the filter", got)
	}
}

func TestRunListBackupsZeroBackupsMessage(t *testing.T) {
	// Zero groups overall: an informative message naming backup.dir, exit 0.
	cfg := listCfgs(t)
	var out strings.Builder
	if err := renderListBackups(cfg, "", "", nil, &out); err != nil {
		t.Fatalf("renderListBackups = %v, want nil (exit 0)", err)
	}
	if got := out.String(); !strings.Contains(got, "no backups yet (backup.dir: "+cfg.Backup.Dir+")") {
		t.Errorf("output %q: want the no-backups-yet message", got)
	}
}

func TestRunListBackupsMissingDirMessage(t *testing.T) {
	// A backup dir that does not exist is "nothing yet", not an error: the
	// same informative message and exit 0.
	dir := filepath.Join(t.TempDir(), "absent")
	cfg := config.Config{Backup: config.BackupConfig{Dir: dir}}
	var out strings.Builder
	if err := renderListBackups(cfg, "", "", nil, &out); err != nil {
		t.Fatalf("renderListBackups = %v, want nil (exit 0)", err)
	}
	if got := out.String(); !strings.Contains(got, "no backups yet (backup.dir: "+dir+")") {
		t.Errorf("output %q: want the message naming the configured dir", got)
	}
}

func TestRunListBackupsFilterMissMessage(t *testing.T) {
	cfg := listCfgs(t)
	writeBackup(t, filepath.Join(cfg.Backup.Dir, "host1", "web"), "host1_web_20261207-0905_UTC.tar.gz", 1024)

	groups, err := localBackupsForTest(cfg, "nope")
	if err != nil || len(groups) != 0 {
		t.Fatalf("filter(nope) = (%+v, %v), want zero groups, nil error", groups, err)
	}
	var out strings.Builder
	if err := renderListBackups(cfg, "", "nope", groups, &out); err != nil {
		t.Fatalf("renderListBackups(nope) = %v, want nil (exit 0)", err)
	}
	if got := out.String(); got != "no backups for stack 'nope'\n" {
		t.Errorf("output %q: want the per-stack no-backups message", got)
	}
}

func TestRunListBackupsForeignFilesExcluded(t *testing.T) {
	cfg := listCfgs(t)
	web := filepath.Join(cfg.Backup.Dir, "host1", "web")
	writeBackup(t, web, "host1_web_20261207-0905_UTC.tar.gz", 1024) // the real backup
	writeBackup(t, web, "host1_web_20261206-0905.tar", 999)         // .tar, not .tar.gz
	writeBackup(t, web, "host1_web_20261205-0905.tgz", 999)         // .tgz
	writeBackup(t, web, "README.txt", 999)                          // no suffix
	writeBackup(t, web, "partial.tar.gz.partial", 999)              // suffix mid-name

	groups, err := localBackupsForTest(cfg, "")
	if err != nil || len(groups) != 1 || len(groups[0].Entries) != 1 {
		t.Fatalf("listing = (%+v, %v), want one group with exactly one real entry", groups, err)
	}
	var out strings.Builder
	if err := printBackupGroups(&out, groups); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); strings.Contains(got, ".tar\n") || strings.Contains(got, ".tgz") ||
		strings.Contains(got, "README") || strings.Contains(got, "partial") {
		t.Errorf("output %q: a foreign file leaked into the listing", got)
	}
	if !strings.Contains(out.String(), "host1_web_20261207-0905_UTC.tar.gz   1.0 KB") {
		t.Errorf("output %q: want the real backup's row", out.String())
	}
}

func TestRunListBackupsRealErrorExitsOne(t *testing.T) {
	// A real filesystem failure (unreadable stack dir) is NOT an empty
	// listing: runListBackups returns the error — main prints `ctmgr: ...`
	// and exits 1. End-to-end with a real config file (config.Load only
	// checks local file existence, so no SSH is involved).
	if os.Geteuid() == 0 {
		t.Skip("running as root: permission-based unreadability does not apply")
	}
	dir := t.TempDir()
	backupDir := filepath.Join(dir, "backups")
	cfgPath := writeListConfig(t, dir, backupDir)
	stackDir := filepath.Join(backupDir, "host1", "web")
	if err := os.MkdirAll(stackDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(stackDir, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(stackDir, 0o700) })

	var out strings.Builder
	err := runListBackups(cfgPath, "", "web", &out)
	if err == nil {
		t.Fatalf("runListBackups = nil error, output %q; want the loud error (exit 1)", out.String())
	}
	if strings.Contains(out.String(), "no backups") {
		t.Errorf("output %q: the unreadable dir must not masquerade as an empty listing", out.String())
	}
}

func TestRunListBackupsEndToEnd(t *testing.T) {
	// The full runListBackups path with a real config file: resolution,
	// listing, rendering. An unreachable host cannot block this — there is
	// no SSH anywhere in the call chain.
	dir := t.TempDir()
	backupDir := filepath.Join(dir, "backups")
	cfgPath := writeListConfig(t, dir, backupDir)
	writeBackup(t, filepath.Join(backupDir, "host1", "web"), "host1_web_20261207-0905_UTC.tar.gz", 1024)

	var out strings.Builder
	if err := runListBackups(cfgPath, "", "", &out); err != nil {
		t.Fatalf("runListBackups = %v, want nil", err)
	}
	if got := out.String(); !strings.Contains(got, "host1/web: 1 backups, 1.0 KB") ||
		!strings.Contains(got, "host1_web_20261207-0905_UTC.tar.gz") {
		t.Errorf("output %q: want web's rendered group", got)
	}

	// Filter miss through the full path: the per-stack message, exit 0.
	out.Reset()
	if err := runListBackups(cfgPath, "", "nope", &out); err != nil {
		t.Fatalf("runListBackups(nope) = %v, want nil (exit 0)", err)
	}
	if got := out.String(); got != "no backups for stack 'nope'\n" {
		t.Errorf("output %q: want the per-stack message", got)
	}
}

func TestRunListBackupsHostFilterMatchAndMiss(t *testing.T) {
	// The --host filter matches the REMOTE-HOSTNAME directory, not the
	// config's hosts: entry name (ADR-0012): the config entry here is
	// "ct-a" but the backups live under the container host's own hostname.
	cfg := listCfgs(t)
	writeBackup(t, filepath.Join(cfg.Backup.Dir, "he-ct01", "web"), "he-ct01_web_20261207-0905_UTC.tar.gz", 1024)
	writeBackup(t, filepath.Join(cfg.Backup.Dir, "he-ct02", "web"), "he-ct02_web_20261207-0905_UTC.tar.gz", 1024)

	// Match: exactly he-ct01's groups, nothing from he-ct02.
	groups, err := localBackupsHostForTest(cfg, "he-ct01", "")
	if err != nil || len(groups) != 1 || groups[0].Host != "he-ct01" || groups[0].Stack != "web" {
		t.Fatalf("filter(host=he-ct01) = (%+v, %v), want exactly he-ct01's group", groups, err)
	}
	var out strings.Builder
	if err := printBackupGroups(&out, groups); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); strings.Contains(got, "he-ct02") {
		t.Errorf("output %q: he-ct02's group leaked through the host filter", got)
	}

	// Miss: zero groups, nil error; the zero-groups message names the host
	// (and backup.dir), exit 0.
	out.Reset()
	if err := renderListBackups(cfg, "ghost-host", "", nil, &out); err != nil {
		t.Fatalf("renderListBackups(host=ghost-host) = %v, want nil (exit 0)", err)
	}
	if got := out.String(); got != "no backups for host 'ghost-host' (backup.dir: "+cfg.Backup.Dir+")\n" {
		t.Errorf("output %q: want the per-host no-backups message", got)
	}

	// The host message wins over the stack message when both filters miss.
	out.Reset()
	if err := renderListBackups(cfg, "ghost-host", "nope", nil, &out); err != nil {
		t.Fatalf("renderListBackups(host+stack miss) = %v, want nil (exit 0)", err)
	}
	if got := out.String(); !strings.Contains(got, "host 'ghost-host'") {
		t.Errorf("output %q: want the host message to dominate with --host given", got)
	}
}

func TestRunListBackupsHostFilterEndToEnd(t *testing.T) {
	// The full runListBackups path with a real config file and the host
	// filter threaded through: the filtered listing renders, and a host
	// filter miss prints the host message (exit 0) — all purely local.
	dir := t.TempDir()
	backupDir := filepath.Join(dir, "backups")
	cfgPath := writeListConfig(t, dir, backupDir)
	writeBackup(t, filepath.Join(backupDir, "he-ct01", "web"), "he-ct01_web_20261207-0905_UTC.tar.gz", 1024)
	writeBackup(t, filepath.Join(backupDir, "he-ct02", "web"), "he-ct02_web_20261207-0905_UTC.tar.gz", 1024)

	var out strings.Builder
	if err := runListBackups(cfgPath, "he-ct02", "", &out); err != nil {
		t.Fatalf("runListBackups(host=he-ct02) = %v, want nil", err)
	}
	if got := out.String(); !strings.Contains(got, "he-ct02/web: 1 backups, 1.0 KB") || strings.Contains(got, "he-ct01") {
		t.Errorf("output %q: want only he-ct02's group", got)
	}

	out.Reset()
	if err := runListBackups(cfgPath, "ghost-host", "", &out); err != nil {
		t.Fatalf("runListBackups(host=ghost-host) = %v, want nil (exit 0)", err)
	}
	if got := out.String(); !strings.Contains(got, "no backups for host 'ghost-host'") {
		t.Errorf("output %q: want the per-host message through the full path", got)
	}
}

// localBackupsHostForTest is the host-filtered listing call renderListBackups
// receives from runListBackups.
func localBackupsHostForTest(cfg config.Config, host, stack string) ([]backup.StackBackups, error) {
	return backup.LocalBackups(cfg, host, stack)
}

// writeListConfig writes a valid (Load-able) config file whose backup.dir is
// backupDir, with throwaway key/known_hosts files, returning the config
// path. The referenced files only need to EXIST — nothing here contacts a
// host.
func writeListConfig(t *testing.T, dir, backupDir string) string {
	t.Helper()
	key := filepath.Join(dir, "key")
	kh := filepath.Join(dir, "kh")
	for _, p := range []string{key, kh} {
		if err := os.WriteFile(p, []byte("x\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	body := "host:\n  address: host.example.com\n  user: ctmgr\n  key: " + key + "\n  known_hosts: " + kh + "\nbackup:\n  dir: " + backupDir + "\n"
	cfgPath := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(cfgPath, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return cfgPath
}

func TestPrintBackupGroupsSizeLadder(t *testing.T) {
	// One group whose entries span the B/KB/MB ladder: the size column is
	// right-aligned on the widest cell.
	cfg := listCfgs(t)
	web := filepath.Join(cfg.Backup.Dir, "host1", "web")
	writeBackup(t, web, "host1_web_20261207-0900_UTC.tar.gz", 500)
	writeBackup(t, web, "host1_web_20261207-0910_UTC.tar.gz", 15_000)
	writeBackup(t, web, "host1_web_20261207-0920_UTC.tar.gz", 12_700_000)

	groups, err := localBackupsForTest(cfg, "")
	if err != nil || len(groups) != 1 {
		t.Fatalf("listing = (%+v, %v), want one group", groups, err)
	}
	var out strings.Builder
	if err := printBackupGroups(&out, groups); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	// "12.1 MB" is the widest size cell: the smaller sizes are padded to it.
	if !strings.Contains(got, "   12.1 MB   ") || !strings.Contains(got, "  14.6 KB   ") ||
		!strings.Contains(got, "    500 B   ") {
		t.Errorf("output %q: size column not aligned/padded as expected", got)
	}
}

func TestHumanSize(t *testing.T) {
	tests := []struct {
		n    int64
		want string
	}{
		{0, "0 B"},
		{1, "1 B"},
		{1023, "1023 B"},
		{1024, "1.0 KB"},
		{15_000, "14.6 KB"},
		{1024 * 1024, "1.0 MB"},
		{12_700_000, "12.1 MB"},
		{1024 * 1024 * 1024, "1.0 GB"},
		{3_400_000_000, "3.2 GB"},
	}
	for _, tt := range tests {
		if got := humanSize(tt.n); got != tt.want {
			t.Errorf("humanSize(%d) = %q, want %q", tt.n, got, tt.want)
		}
	}
}

func TestListCmdShape(t *testing.T) {
	// `ctmgr list` is a help-only group; `list backups` takes 0-1 args and is
	// wired into the root.
	if listCmd.RunE != nil {
		t.Error("listCmd must have no RunE of its own (help only)")
	}
	if err := listBackupsCmd.Args(listBackupsCmd, []string{"web"}); err != nil {
		t.Errorf("Args([web]) = %v, want nil", err)
	}
	if err := listBackupsCmd.Args(listBackupsCmd, []string{"web", "api"}); err == nil {
		t.Error("Args([web, api]) = nil, want an error (at most one stack)")
	}
	found := false
	for _, sub := range rootCmd.Commands() {
		if sub.Name() == "list" {
			found = true
			break
		}
	}
	if !found {
		t.Error("listCmd is not registered on the root command")
	}
	if listCmd.Name() != "list" || listBackupsCmd.Name() != "backups" {
		t.Errorf("command names = %q/%q, want list/backups", listCmd.Name(), listBackupsCmd.Name())
	}
}
