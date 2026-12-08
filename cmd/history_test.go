package cmd

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/epiclabs-cc/ctmgr/internal/backup"
	"github.com/epiclabs-cc/ctmgr/internal/ssh"
	"github.com/epiclabs-cc/ctmgr/internal/store"
	"github.com/epiclabs-cc/ctmgr/internal/upgrade"
)

// history_test.go pins the CLI's history-write wiring (ADR-0013) against a
// REAL store: runBackupTargets / runUpgradeTargets with a non-nil store must
// land one row per actual run, and the rows must survive the store's close —
// every test RE-OPENS the database the way `ctmgr serve` would read it, so
// the assertion is on durable rows, not on in-flight writes.

// newHistoryDB opens a store at a fresh temp path and returns it with the
// path, so a test can close and REOPEN the same file.
func newHistoryDB(t *testing.T) (*store.Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "ctmgr.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatalf("store.Open(%s): %v", path, err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st, path
}

// reopenHistoryStore closes st and reopens the same file, proving the rows
// were committed durably. database/sql's Close is idempotent, so the
// original's cleanup close stays harmless.
func reopenHistoryStore(t *testing.T, st *store.Store, path string) *store.Store {
	t.Helper()
	if err := st.Close(); err != nil {
		t.Fatalf("close history store: %v", err)
	}
	reopened, err := store.Open(path)
	if err != nil {
		t.Fatalf("reopen history store: %v", err)
	}
	return reopened
}

func readBackupRows(t *testing.T, st *store.Store) []store.BackupRun {
	t.Helper()
	rows, err := st.ListBackupRuns(context.Background())
	if err != nil {
		t.Fatalf("ListBackupRuns: %v", err)
	}
	return rows
}

func readUpgradeRows(t *testing.T, st *store.Store) []store.UpgradeRun {
	t.Helper()
	rows, err := st.ListUpgradeRuns(context.Background())
	if err != nil {
		t.Fatalf("ListUpgradeRuns: %v", err)
	}
	return rows
}

func TestRunBackupTargetsRecordsHistoryOK(t *testing.T) {
	cfg := backupCfg(t)
	f := &patternRunner{rules: liveRules(gzPayload(t))}
	st, dbPath := newHistoryDB(t)

	var out strings.Builder
	err := runBackupTargets(context.Background(), cfg, f, "default", st, "web", false, "", &out)
	if err != nil {
		t.Fatalf("runBackupTargets = %v, want nil", err)
	}

	rows := readBackupRows(t, reopenHistoryStore(t, st, dbPath))
	if len(rows) != 1 {
		t.Fatalf("backup_runs rows = %d, want the one successful run", len(rows))
	}
	r := rows[0]
	if r.Host != "default" || r.Stack != "web" || r.Outcome != "ok" {
		t.Errorf("row = %s/%s/%s, want default/web/ok", r.Host, r.Stack, r.Outcome)
	}
	if !strings.HasSuffix(r.TarballPath, ".tar.gz") {
		t.Errorf("tarball_path = %q, want the pulled local tarball", r.TarballPath)
	}
	if !strings.Contains(r.Detail, "ok") {
		t.Errorf("detail = %q, want the run's summary", r.Detail)
	}
	if r.StartedAt.IsZero() || r.FinishedAt.IsZero() || r.FinishedAt.Before(r.StartedAt) {
		t.Errorf("started/finished = %v/%v, want a sane bracket", r.StartedAt, r.FinishedAt)
	}
}

func TestRunBackupTargetsRecordsHistoryFailures(t *testing.T) {
	// The --all mixed fixture (web's tar ok, api's tar fails): one row per
	// actual run, and the failure carries outcome=error with an EMPTY
	// tarball — api never reached the pull.
	cfg := backupCfg(t)
	gz := gzPayload(t)
	f := &patternRunner{rules: append([]patternRule{
		{match: prefix("ls -1 'containers'"), res: ssh.Result{Stdout: "web\napi\n"}},
		{match: contains("-C 'containers/api'"), res: ssh.Result{ExitCode: 1, Stderr: "tar: containers/api: Cannot open"}},
		{match: prefix("if [ -f "), res: ssh.Result{Stdout: "compose.yml\n"}},
	}, liveRules(gz)...)}
	st, dbPath := newHistoryDB(t)

	var out strings.Builder
	err := runBackupTargets(context.Background(), cfg, f, "default", st, "", true, "", &out)
	if err == nil {
		t.Fatal("runBackupTargets = nil, want the mixed run's exit 1")
	}

	rows := readBackupRows(t, reopenHistoryStore(t, st, dbPath))
	if len(rows) != 2 {
		t.Fatalf("backup_runs rows = %d (%+v), want one per attempted stack", len(rows), rows)
	}
	byStack := map[string]store.BackupRun{}
	for _, r := range rows {
		byStack[r.Stack] = r
	}
	web, ok := byStack["web"]
	if !ok || web.Outcome != "ok" || !strings.HasSuffix(web.TarballPath, ".tar.gz") {
		t.Errorf("web's row = %+v, want ok with its pulled tarball", web)
	}
	api, ok := byStack["api"]
	if !ok || api.Outcome != "error" {
		t.Errorf("api's row = %+v, want error", api)
	}
	if api.TarballPath != "" {
		t.Errorf("api's row tarball = %q, want empty (the tar failed before any pull)", api.TarballPath)
	}
	if !strings.Contains(api.Detail, "tar") {
		t.Errorf("api's row detail = %q, want the tar failure", api.Detail)
	}
}

func TestRunUpgradeTargetsRecordsHistoryOK(t *testing.T) {
	f := upHappyFake()
	st, dbPath := newHistoryDB(t)

	var out strings.Builder
	err := runUpgradeTargets(context.Background(), fakeCfg(), f, "default", st, "web", "1.3.0", &out)
	if err != nil {
		t.Fatalf("runUpgradeTargets = %v, want nil", err)
	}

	rows := readUpgradeRows(t, reopenHistoryStore(t, st, dbPath))
	if len(rows) != 1 {
		t.Fatalf("upgrade_runs rows = %d, want the one run", len(rows))
	}
	r := rows[0]
	if r.Host != "default" || r.Stack != "web" || r.Outcome != "ok" {
		t.Errorf("row = %s/%s/%s, want default/web/ok", r.Host, r.Stack, r.Outcome)
	}
	// The bare-tag compat form requests exactly IMG_TAG, and the change
	// snapshot decoded back into the variable-keyed objects.
	if r.VarsJSON != `{"IMG_TAG":"1.3.0"}` {
		t.Errorf("vars_json = %q, want the requested tag", r.VarsJSON)
	}
	if r.FromJSON != `{"IMG_TAG":"1.2.3"}` || r.ToJSON != `{"IMG_TAG":"1.3.0"}` {
		t.Errorf("from/to = %q/%q, want the variable-keyed snapshot", r.FromJSON, r.ToJSON)
	}
}

func TestRunUpgradeTargetsRecordsHistoryFailure(t *testing.T) {
	// A failed pull: StateError, one row, outcome=error, and the detail
	// carries the actionable cause — history is how an operator sees what
	// was ATTEMPTED, even though nothing changed.
	f := upHappyFake().expect(cmdPull, ssh.Result{ExitCode: 1, Stderr: "manifest for nginx:1.3.0 not found"})
	st, dbPath := newHistoryDB(t)

	var out strings.Builder
	err := runUpgradeTargets(context.Background(), fakeCfg(), f, "default", st, "web", "1.3.0", &out)
	if err == nil {
		t.Fatal("runUpgradeTargets = nil, want the pull failure's exit 1")
	}

	rows := readUpgradeRows(t, reopenHistoryStore(t, st, dbPath))
	if len(rows) != 1 {
		t.Fatalf("upgrade_runs rows = %d, want the one failed run", len(rows))
	}
	r := rows[0]
	if r.Outcome != "error" {
		t.Errorf("outcome = %q, want error", r.Outcome)
	}
	if !strings.Contains(r.Detail, "tag 1.3.0 is not pullable") {
		t.Errorf("detail = %q, want the pull-failure cause", r.Detail)
	}
	if r.VarsJSON != `{"IMG_TAG":"1.3.0"}` {
		t.Errorf("vars_json = %q, want the REQUESTED tag (the run was attempted)", r.VarsJSON)
	}
}

func TestOpenStoreForHistoryBadConfigWarnsAndReturnsNil(t *testing.T) {
	// A config file that cannot decode: recording is disabled with a stderr
	// warning, and the caller proceeds with a nil store — never a failure.
	dir := t.TempDir()
	bad := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(bad, []byte("not: [valid: yaml\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Capture the stderr the warning goes to.
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	oldStderr := os.Stderr
	os.Stderr = w

	hist := openStoreForHistory(bad)

	_ = w.Close()
	os.Stderr = oldStderr
	var captured strings.Builder
	buf := make([]byte, 4096)
	for {
		n, rerr := r.Read(buf)
		captured.Write(buf[:n])
		if rerr != nil {
			break
		}
	}
	_ = r.Close()

	if hist != nil {
		t.Fatalf("openStoreForHistory(bad config) = %v, want nil", hist)
	}
	if got := captured.String(); !strings.Contains(got, "history recording disabled") {
		t.Errorf("stderr = %q, want the disabled warning", got)
	}
}

func TestRecordHistoryNilStoreIsNoop(t *testing.T) {
	// The explicit nil-store contract of cmd/history.go: a store that could
	// not be opened records NOTHING, silently for the caller (the warning
	// happened at open time), and the run's own flow is untouched.
	recordBackupRunHistory(context.Background(), nil, "default", "web",
		backup.Result{Stack: "web", State: backup.StateOK, LocalPath: "/b/web.tar.gz", Detail: "ok"},
		time.Now(), time.Now())
	recordUpgradeRunHistory(context.Background(), nil, "default", "web",
		upgrade.Result{Stack: "web", State: upgrade.StateOK, From: "1.2.3", To: "1.3.0"},
		map[string]string{"IMG_TAG": "1.3.0"}, time.Now(), time.Now())
}
