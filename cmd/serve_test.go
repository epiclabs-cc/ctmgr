package cmd

import (
	"context"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/epiclabs-cc/ctmgr/internal/store"
)

// serve_test.go is the serve smoke test: the REAL runServe (config file,
// store, HTTP server, scheduler goroutine) against a dial-to-nowhere host,
// verifying the full daemon wiring end to end — a seeded run_on_next_start
// schedule FIRES on the daemon's startup tick, the SSH-down fire lands an
// outcome=error backup_runs row in the SAME database the CLI seeded, and the
// durable last_run anchor moved. Everything else about the scheduler's
// due/firing logic is unit-tested in internal/server with pinned clocks.

// syncWriter is a mutex-guarded builder: the HTTP server's startup line and
// the scheduler's log lines arrive from different goroutines.
type syncWriter struct {
	mu sync.Mutex
	b  strings.Builder
}

func (w *syncWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.Write(p)
}

func (w *syncWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.String()
}

// writeServeConfig writes a legacy single-host config whose serve section
// points the daemon at a per-test database, with the host address set to the
// dial-to-nowhere 127.0.0.1:1 so the scheduled fire fails fast. Returns the
// config path and the database path (the CLI must seed through the SAME db).
func writeServeConfig(t *testing.T) (cfgPath, dbPath string) {
	t.Helper()
	dir := t.TempDir()
	dbPath = dir + "/ctmgr.db"
	cfgPath = writeHostsConfigBody(t, `
host:
  address: 127.0.0.1:1
  user: ctmgr
  key: @KEY@
  known_hosts: @KH@
serve:
  db: `+dbPath+`
  listen: 127.0.0.1:8080
`)
	return cfgPath, dbPath
}

// serveBannerScenario writes a config whose serve.listen is `listen`, with
// an optional `allowedHostsYaml` fragment under serve:, seeds one admin
// (the bootstrap rule), runs the REAL runServe on a background context,
// and returns its startup output once the listening line has appeared.
func serveBannerScenario(t *testing.T, listen, allowedHostsYaml string) string {
	t.Helper()
	dir := t.TempDir()
	dbPath := dir + "/ctmgr.db"
	body := `
host:
  address: 127.0.0.1:1
  user: ctmgr
  key: @KEY@
  known_hosts: @KH@
serve:
  db: ` + dbPath + `
  listen: ` + listen + `
` + allowedHostsYaml
	cfgPath := writeHostsConfigBody(t, body)

	seed, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("seed store.Open: %v", err)
	}
	if _, err := seed.CreateUser(context.Background(), "admin", "password123", true); err != nil {
		t.Fatalf("seed CreateUser: %v", err)
	}
	if err := seed.Close(); err != nil {
		t.Fatalf("seed Close: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	var out syncWriter
	done := make(chan error, 1)
	go func() { done <- runServe(ctx, cfgPath, "", "test", &out) }()

	// Wait for the listening line (the banner hint, if any, is written
	// right after it in the same goroutine; the actual ln.Addr may be the
	// [::] spelling even for a 0.0.0.0 bind, so match the prefix only).
	deadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(out.String(), "listening on ") {
		if time.Now().After(deadline) {
			t.Fatalf("no listening line for %s after 10s; serve output:\n%s", listen, out.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond) // let the hint land with the line

	// Shut the daemon down cleanly so the port and DB are released.
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("runServe after cancel = %v, want nil", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatalf("runServe did not return within 15s; serve output:\n%s", out.String())
	}
	return out.String()
}

// TestServeBannerWildcardHint pins the v0.3.1 banner: a wildcard listen
// with NO allowed_hosts entries appends the actionable hint to the
// listening line — otherwise the operator sees every non-loopback Host
// answered 421 with no clue. The hint disappears the moment allowed_hosts
// names a host, and a NON-wildcard listen never carries it.
func TestServeBannerWildcardHint(t *testing.T) {
	// Reserve a free TCP port (ValidateListen requires a real port).
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve port: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()

	for _, tc := range []struct {
		name, listen, allowedHostsYaml, want, notWant string
	}{
		{
			name:             "wildcard, no allowed_hosts → hint",
			listen:           fmt.Sprintf("0.0.0.0:%d", port),
			allowedHostsYaml: "",
			want:             " (non-loopback access requires serve.allowed_hosts entries)",
			notWant:          "",
		},
		{
			name:             "wildcard, allowed_hosts configured → no hint",
			listen:           fmt.Sprintf("0.0.0.0:%d", port),
			allowedHostsYaml: "  allowed_hosts:\n    - dash.example.com\n",
			want:             "",
			notWant:          "serve.allowed_hosts entries",
		},
		{
			name:             "loopback listen → no hint",
			listen:           fmt.Sprintf("127.0.0.1:%d", port),
			allowedHostsYaml: "",
			want:             "",
			notWant:          "serve.allowed_hosts entries",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := serveBannerScenario(t, tc.listen, tc.allowedHostsYaml)
			if tc.want != "" && !strings.Contains(out, tc.want) {
				t.Errorf("serve output = %q, want it to contain %q", out, tc.want)
			}
			if tc.notWant != "" && strings.Contains(out, tc.notWant) {
				t.Errorf("serve output = %q, want it to NOT contain %q", out, tc.notWant)
			}
		})
	}
}

func TestServeSmokeRunOnNextStartFiresAndRecordsError(t *testing.T) {
	cfgPath, dbPath := writeServeConfig(t)

	// Seed the daemon's database the way an operator would: one dashboard
	// user (the bootstrap rule) and one startup-forced schedule.
	seed, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("seed store.Open: %v", err)
	}
	if _, err := seed.CreateUser(context.Background(), "admin", "password123", true); err != nil {
		t.Fatalf("seed CreateUser: %v", err)
	}
	if _, err := seed.CreateSchedule(context.Background(), "default", nil, "*/5 * * * *", true); err != nil {
		t.Fatalf("seed CreateSchedule: %v", err)
	}
	if err := seed.Close(); err != nil {
		t.Fatalf("seed Close: %v", err)
	}

	// Shrink the tick loop so a mis-wired ticker cannot hang the test; the
	// startup tick itself is immediate.
	oldInterval := serveSchedulerInterval
	serveSchedulerInterval = 20 * time.Millisecond
	t.Cleanup(func() { serveSchedulerInterval = oldInterval })

	// Reserve a free TCP port for the daemon (ValidateListen requires a
	// real port, so no :0 wildcard through the --listen flag).
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve port: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var out syncWriter
	done := make(chan error, 1)
	go func() { done <- runServe(ctx, cfgPath, fmt.Sprintf("127.0.0.1:%d", port), "test", &out) }()

	// Poll the database from a SEPARATE handle (the same shape `ctmgr
	// backup` takes while the daemon serves) until the scheduled fire's
	// error row lands.
	probe, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("probe store.Open: %v", err)
	}
	t.Cleanup(func() { _ = probe.Close() })

	deadline := time.Now().Add(10 * time.Second)
	var rows []store.BackupRun
	for {
		rows, err = probe.ListBackupRuns(context.Background())
		if err != nil {
			t.Fatalf("probe ListBackupRuns: %v", err)
		}
		if len(rows) > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no backup_runs row after 10s; serve output:\n%s", out.String())
		}
		time.Sleep(20 * time.Millisecond)
	}

	if len(rows) != 1 {
		t.Fatalf("backup_runs rows = %d (%+v), want the one scheduled fire", len(rows), rows)
	}
	r := rows[0]
	if r.Host != "default" || r.Stack != "(host-wide)" || r.Outcome != "error" {
		t.Errorf("row = %s/%s/%s, want default/(host-wide)/error", r.Host, r.Stack, r.Outcome)
	}
	if r.TarballPath != "" {
		t.Errorf("row tarball = %q, want empty (nothing ran)", r.TarballPath)
	}
	if !strings.Contains(r.Detail, "SSH connection failed") {
		t.Errorf("row detail = %q, want the SSH-down cause", r.Detail)
	}

	// The startup fire also stamped the schedule's durable anchor and the
	// one-shot flag was cleared — the next daemon start must not re-fire it.
	scheds, err := probe.ListSchedules(context.Background())
	if err != nil || len(scheds) != 1 {
		t.Fatalf("ListSchedules = %v (%d rows)", err, len(scheds))
	}
	if scheds[0].LastRunAt.IsZero() {
		t.Error("last_run not stamped by the startup fire")
	}
	if scheds[0].RunOnNextStart {
		t.Error("run_on_next_start still set after the startup fire")
	}

	// The daemon was actually listening (the smoke test proves the wiring,
	// not just the scheduler).
	if got := out.String(); !strings.Contains(got, "listening on") {
		t.Errorf("serve output = %q, want the listening line", got)
	}

	// Graceful shutdown: the canceled context unwinds the HTTP server AND
	// the scheduler goroutine; runServe must return nil within its bounds.
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("runServe after cancel = %v, want nil", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatalf("runServe did not return within 15s of cancel; output:\n%s", out.String())
	}
}
