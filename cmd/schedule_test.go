package cmd

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/epiclabs-cc/ctmgr/internal/store"
)

// The schedule-command tests reuse the user-command test scaffolding
// (writeUserConfig/openUserStore): a temp config whose serve section points
// at a per-test temp database. Same lenient-serve openStore path the real
// command walks.

func TestScheduleSetListRemoveLifecycle(t *testing.T) {
	cfgPath, dbPath := writeUserConfig(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)

	// Host-wide schedule.
	var out strings.Builder
	if err := runScheduleSet(ctx, cfgPath, "ct01", "", "0 3 * * *", false, &out); err != nil {
		t.Fatalf("runScheduleSet(host-wide): %v", err)
	}
	if got := out.String(); !strings.Contains(got, "✓ schedule 1 created") || !strings.Contains(got, "(host-wide)") {
		t.Errorf("set output = %q, want the id and the host-wide scope", got)
	}

	// Per-stack schedule with --run-on-next-start.
	out.Reset()
	if err := runScheduleSet(ctx, cfgPath, "ct01", "web", "30 4 * * 1", true, &out); err != nil {
		t.Fatalf("runScheduleSet(web): %v", err)
	}
	if got := out.String(); !strings.Contains(got, "schedule 2 created") || !strings.Contains(got, "stack web") {
		t.Errorf("set output = %q, want the id and the stack scope", got)
	}

	// List: both rows, columns, computed next run.
	out.Reset()
	if err := runScheduleList(ctx, cfgPath, "", now, &out); err != nil {
		t.Fatalf("runScheduleList: %v", err)
	}
	got := out.String()
	for _, want := range []string{"ID", "HOST", "STACK", "CRON", "ENABLED", "NEXT RUN"} {
		if !strings.Contains(got, want) {
			t.Errorf("list output missing column %q:\n%s", want, got)
		}
	}
	if !strings.Contains(got, "0 3 * * *") || !strings.Contains(got, "30 4 * * 1") {
		t.Errorf("list output missing the cron expressions:\n%s", got)
	}
	// Next runs are deterministic from the fixed now (Dec 8 2026 12:00 UTC:
	// 0 3 * * * → Dec 9 03:00; 30 4 * * 1 → Monday Dec 14 04:30).
	if !strings.Contains(got, "2026-12-09 03:00") {
		t.Errorf("list output missing the computed host-wide next run:\n%s", got)
	}
	if !strings.Contains(got, "2026-12-14 04:30") {
		t.Errorf("list output missing the computed weekly next run:\n%s", got)
	}

	// List --host filter.
	out.Reset()
	if err := runScheduleList(ctx, cfgPath, "ct01", now, &out); err != nil {
		t.Fatalf("runScheduleList(--host): %v", err)
	}
	if got := out.String(); !strings.Contains(got, "ct01") {
		t.Errorf("filtered list output = %q, want ct01's rows", got)
	}

	// Remove by id (the list-printed id).
	out.Reset()
	if err := runScheduleRemove(ctx, cfgPath, "1", &out); err != nil {
		t.Fatalf("runScheduleRemove: %v", err)
	}
	if got := out.String(); !strings.Contains(got, "✓ schedule 1 removed") {
		t.Errorf("remove output = %q, want the removed confirmation", got)
	}

	// The row is really gone.
	s := openUserStore(t, dbPath)
	t.Cleanup(func() { _ = s.Close() })
	if _, err := s.GetSchedule(ctx, 1); err == nil {
		t.Error("GetSchedule(removed id 1) = nil error, want not-found")
	}

	// Removing an unknown id is an actionable error.
	err := runScheduleRemove(ctx, cfgPath, "99", &out)
	if err == nil {
		t.Fatal("runScheduleRemove(unknown id): want an error, got none")
	}
	if !strings.Contains(err.Error(), "not found") {
		t.Errorf("unknown-id error = %v, want it to say not found", err)
	}
}

// dbPathOf was removed: the scaffolding helper now returns the database
// path directly (writeUserConfig's second result).

func TestScheduleSetInvalidCronActionable(t *testing.T) {
	cfgPath, _ := writeUserConfig(t)
	ctx := context.Background()

	var out strings.Builder
	err := runScheduleSet(ctx, cfgPath, "ct01", "", "not a cron", false, &out)
	if err == nil {
		t.Fatal("runScheduleSet(invalid cron): want an error, got none")
	}
	for _, want := range []string{"invalid cron expression", "0 3 * * *"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("invalid-cron error = %v; want it actionable (mention %q)", err, want)
		}
	}
}

func TestScheduleSetDuplicateRejected(t *testing.T) {
	cfgPath, _ := writeUserConfig(t)
	ctx := context.Background()

	var out strings.Builder
	if err := runScheduleSet(ctx, cfgPath, "ct01", "", "0 3 * * *", false, &out); err != nil {
		t.Fatalf("runScheduleSet(first): %v", err)
	}

	err := runScheduleSet(ctx, cfgPath, "ct01", "", "0 4 * * *", false, &out)
	if err == nil {
		t.Fatal("runScheduleSet(duplicate): want an error, got none")
	}
	for _, want := range []string{"already has a schedule", "ctmgr schedule remove"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("duplicate error = %v; want it actionable (mention %q)", err, want)
		}
	}
}

func TestScheduleSetMissingFlagsActionable(t *testing.T) {
	cfgPath, _ := writeUserConfig(t)
	ctx := context.Background()

	var out strings.Builder
	err := runScheduleSet(ctx, cfgPath, "", "", "0 3 * * *", false, &out)
	if err == nil || !strings.Contains(err.Error(), "--host") {
		t.Errorf("missing --host error = %v, want it to point at --host", err)
	}

	err = runScheduleSet(ctx, cfgPath, "ct01", "", "", false, &out)
	if err == nil || !strings.Contains(err.Error(), "--cron") {
		t.Errorf("missing --cron error = %v, want it to point at --cron", err)
	}
}

// TestScheduleStackRoundTrip pins the nullable-stack storage: a --stack
// schedule stores the stack name, an omitted --stack stores NULL, and both
// survive the store round-trip exactly.
func TestScheduleStackRoundTrip(t *testing.T) {
	cfgPath, dbPath := writeUserConfig(t)
	ctx := context.Background()

	var out strings.Builder
	if err := runScheduleSet(ctx, cfgPath, "ct01", "web", "0 3 * * *", false, &out); err != nil {
		t.Fatalf("runScheduleSet(web): %v", err)
	}
	if err := runScheduleSet(ctx, cfgPath, "ct02", "", "0 3 * * *", false, &out); err != nil {
		t.Fatalf("runScheduleSet(host-wide): %v", err)
	}

	s, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })

	list, err := s.ListSchedules(ctx)
	if err != nil {
		t.Fatalf("ListSchedules: %v", err)
	}
	if len(list) != 2 {
		t.Fatalf("ListSchedules = %d rows, want 2", len(list))
	}
	web, wide := list[0], list[1]
	if web.Stack == nil || *web.Stack != "web" {
		t.Errorf("web schedule Stack = %v, want web", web.Stack)
	}
	if wide.Stack != nil {
		t.Errorf("host-wide schedule Stack = %v, want nil", *wide.Stack)
	}
	if wide.Host != "ct02" {
		t.Errorf("host-wide schedule Host = %q, want ct02", wide.Host)
	}
}
