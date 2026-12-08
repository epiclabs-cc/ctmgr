package cmd

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/epiclabs-cc/ctmgr/internal/backup"
	"github.com/epiclabs-cc/ctmgr/internal/config"
	"github.com/epiclabs-cc/ctmgr/internal/store"
	"github.com/epiclabs-cc/ctmgr/internal/upgrade"
)

// This file is the CLI's history-recording wiring (ADR-0013): every actual
// backup/upgrade run lands a row in the daemon's database (the same store
// `ctmgr serve` reads). Recording is BEST-EFFORT everywhere: a store that
// fails to open, or a row that fails to insert, is a warning on stderr —
// the run itself, its output, and its exit code are untouched. (The
// scheduler's own recording lives in internal/server/scheduler.go; the
// write adapters both callers share live in internal/store.)

// openStoreForHistory opens the history database best-effort: the config's
// serve section is loaded LENIENTLY (config.LoadServe — a CLI run must not
// fail because the config's host section is mid-edit), and any failure
// prints a stderr warning and returns nil. A nil store means "this run is
// not recorded"; every recording call tolerates nil.
func openStoreForHistory(flagPath string) *store.Store {
	path, err := resolveConfigPath(flagPath)
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "ctmgr: warning: history recording disabled: %v\n", err)
		return nil
	}
	scfg, err := config.LoadServe(path)
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "ctmgr: warning: history recording disabled: %v\n", err)
		return nil
	}
	s, err := store.Open(scfg.DB)
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "ctmgr: warning: opening the history database %s failed; this run will not be recorded: %v\n", scfg.DB, err)
		return nil
	}
	return s
}

// closeStoreForHistory closes the history store, tolerating nil (the
// open-failure path never has one to close).
func closeStoreForHistory(s *store.Store) {
	if s != nil {
		_ = s.Close()
	}
}

// recordBackupRunHistory records one backup run best-effort: a nil store
// (the open failed) records nothing; an insert failure is a stderr warning,
// never a change to the run's own outcome.
func recordBackupRunHistory(ctx context.Context, s *store.Store, host, stack string, res backup.Result, started, finished time.Time) {
	if s == nil {
		return
	}
	if err := store.RecordBackupRun(ctx, s, host, stack, res, started, finished); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "ctmgr: warning: recording the backup history row for %s/%s: %v\n", host, stack, err)
	}
}

// recordUpgradeRunHistory is recordBackupRunHistory for upgrade runs; vars
// is the requested variable→tag set (stored as vars_json).
func recordUpgradeRunHistory(ctx context.Context, s *store.Store, host, stack string, res upgrade.Result, vars map[string]string, started, finished time.Time) {
	if s == nil {
		return
	}
	if err := store.RecordUpgradeRun(ctx, s, host, stack, res, vars, started, finished); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "ctmgr: warning: recording the upgrade history row for %s/%s: %v\n", host, stack, err)
	}
}
