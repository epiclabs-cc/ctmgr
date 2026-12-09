package store

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// ptrString is the pointer helper for stack names in schedule tests.
func ptrString(s string) *string { return &s }

func TestScheduleCRUDLifecycle(t *testing.T) {
	s := openTemp(t)
	ctx := context.Background()

	// Host-wide (nil stack) schedule.
	id, err := s.CreateSchedule(ctx, "ct01", nil, "0 3 * * *", true)
	if err != nil {
		t.Fatalf("CreateSchedule(host-wide): %v", err)
	}

	sc, err := s.GetSchedule(ctx, id)
	if err != nil {
		t.Fatalf("GetSchedule: %v", err)
	}
	if sc.Host != "ct01" {
		t.Errorf("Host = %q, want ct01", sc.Host)
	}
	if sc.Stack != nil {
		t.Errorf("Stack = %v, want nil (host-wide)", *sc.Stack)
	}
	if sc.Cron != "0 3 * * *" {
		t.Errorf("Cron = %q, want the stored expression", sc.Cron)
	}
	if !sc.RunOnNextStart {
		t.Error("RunOnNextStart = false, want true")
	}
	if !sc.Enabled {
		t.Error("a fresh schedule must be enabled")
	}
	if sc.CreatedAt.IsZero() {
		t.Error("CreatedAt not set")
	}

	// Per-stack schedule.
	stackID, err := s.CreateSchedule(ctx, "ct01", ptrString("web"), "30 4 * * 1", false)
	if err != nil {
		t.Fatalf("CreateSchedule(web): %v", err)
	}
	sc2, err := s.GetSchedule(ctx, stackID)
	if err != nil {
		t.Fatalf("GetSchedule(web): %v", err)
	}
	if sc2.Stack == nil || *sc2.Stack != "web" {
		t.Errorf("Stack = %v, want web", sc2.Stack)
	}
	if sc2.RunOnNextStart {
		t.Error("RunOnNextStart = true, want false")
	}

	// Update: new cron, flags.
	if err := s.UpdateSchedule(ctx, id, "0 5 * * *", false, false); err != nil {
		t.Fatalf("UpdateSchedule: %v", err)
	}
	sc, err = s.GetSchedule(ctx, id)
	if err != nil {
		t.Fatalf("GetSchedule(after update): %v", err)
	}
	if sc.Cron != "0 5 * * *" {
		t.Errorf("Cron after update = %q, want 0 5 * * *", sc.Cron)
	}
	if sc.RunOnNextStart || sc.Enabled {
		t.Errorf("flags after update = (%v, %v), want (false, false)", sc.RunOnNextStart, sc.Enabled)
	}

	// List: ascending by id, both rows, other host untouched rows too.
	if _, err := s.CreateSchedule(ctx, "ct02", ptrString("api"), "0 3 * * *", false); err != nil {
		t.Fatalf("CreateSchedule(ct02): %v", err)
	}
	list, err := s.ListSchedules(ctx)
	if err != nil {
		t.Fatalf("ListSchedules: %v", err)
	}
	if len(list) != 3 {
		t.Fatalf("ListSchedules = %d rows, want 3", len(list))
	}
	for i, row := range list {
		if row.ID != list[i].ID || i > 0 && list[i-1].ID > row.ID {
			t.Fatalf("ListSchedules not ascending by id: %v", list)
		}
	}

	// Remove.
	if err := s.RemoveSchedule(ctx, stackID); err != nil {
		t.Fatalf("RemoveSchedule: %v", err)
	}
	if _, err := s.GetSchedule(ctx, stackID); !errors.Is(err, ErrScheduleNotFound) {
		t.Errorf("GetSchedule(removed id) = %v, want ErrScheduleNotFound", err)
	}
	list, err = s.ListSchedules(ctx)
	if err != nil {
		t.Fatalf("ListSchedules(after remove): %v", err)
	}
	if len(list) != 2 {
		t.Fatalf("ListSchedules after remove = %d rows, want 2", len(list))
	}
}

func TestScheduleDuplicateRejected(t *testing.T) {
	s := openTemp(t)
	ctx := context.Background()

	_, err := s.CreateSchedule(ctx, "ct01", nil, "0 3 * * *", false)
	if err != nil {
		t.Fatalf("CreateSchedule(first): %v", err)
	}

	// Same host, same NULL stack → duplicate.
	if _, err := s.CreateSchedule(ctx, "ct01", nil, "0 4 * * *", false); !errors.Is(err, ErrScheduleDuplicate) {
		t.Fatalf("CreateSchedule(host-wide dup) = %v, want ErrScheduleDuplicate", err)
	} else if !strings.Contains(err.Error(), "ctmgr schedule remove") {
		t.Errorf("duplicate error %v does not carry the actionable fix", err)
	}

	// Same host, same stack → duplicate.
	_, err = s.CreateSchedule(ctx, "ct01", ptrString("web"), "0 3 * * *", false)
	if err != nil {
		t.Fatalf("CreateSchedule(web first): %v", err)
	}
	_, err = s.CreateSchedule(ctx, "ct01", ptrString("web"), "0 4 * * *", false)
	if !errors.Is(err, ErrScheduleDuplicate) {
		t.Fatalf("CreateSchedule(stack dup) = %v, want ErrScheduleDuplicate", err)
	}

	// Different stack on the same host is fine; same stack on another host
	// is fine.
	if _, err := s.CreateSchedule(ctx, "ct01", ptrString("api"), "0 3 * * *", false); err != nil {
		t.Errorf("CreateSchedule(other stack) = %v, want accepted", err)
	}
	if _, err := s.CreateSchedule(ctx, "ct02", ptrString("web"), "0 3 * * *", false); err != nil {
		t.Errorf("CreateSchedule(other host) = %v, want accepted", err)
	}
}

func TestScheduleInvalidCronRejected(t *testing.T) {
	s := openTemp(t)
	ctx := context.Background()

	for _, expr := range []string{"", "not a cron", "61 * * * *", "0 3 * *", "* * * * * *"} {
		_, err := s.CreateSchedule(ctx, "ct01", nil, expr, false)
		if err == nil {
			t.Fatalf("CreateSchedule(cron %q) = nil error, want rejection", expr)
		}
		if !strings.Contains(err.Error(), "invalid cron expression") || !strings.Contains(err.Error(), "0 3 * * *") {
			t.Errorf("cron error for %q = %v; want it actionable (name the expression and the 5-field syntax)", expr, err)
		}
	}

	// Update validates too.
	id, err := s.CreateSchedule(ctx, "ct01", nil, "0 3 * * *", false)
	if err != nil {
		t.Fatalf("CreateSchedule: %v", err)
	}
	if err := s.UpdateSchedule(ctx, id, "garbage", true, true); err == nil || !strings.Contains(err.Error(), "invalid cron expression") {
		t.Errorf("UpdateSchedule(garbage cron) = %v, want an actionable invalid-cron error", err)
	}
	// The rejected update must not have modified the row.
	sc, err := s.GetSchedule(ctx, id)
	if err != nil {
		t.Fatalf("GetSchedule: %v", err)
	}
	if sc.Cron != "0 3 * * *" {
		t.Errorf("Cron = %q after a rejected update, want the original", sc.Cron)
	}
}

func TestScheduleInvalidHostNameRejected(t *testing.T) {
	s := openTemp(t)
	ctx := context.Background()

	for _, host := range []string{"", "bad/host", "../escape", "dot.", "has space"} {
		_, err := s.CreateSchedule(ctx, host, nil, "0 3 * * *", false)
		if err == nil {
			t.Fatalf("CreateSchedule(host %q) = nil error, want rejection", host)
		}
		if !strings.Contains(err.Error(), "invalid host name") {
			t.Errorf("host error for %q = %v, want the config charset message", host, err)
		}
	}
}

func TestScheduleUnknownIDErrors(t *testing.T) {
	s := openTemp(t)
	ctx := context.Background()

	if _, err := s.GetSchedule(ctx, 4242); !errors.Is(err, ErrScheduleNotFound) {
		t.Errorf("GetSchedule(unknown) = %v, want ErrScheduleNotFound", err)
	}
	if err := s.UpdateSchedule(ctx, 4242, "0 3 * * *", false, true); !errors.Is(err, ErrScheduleNotFound) {
		t.Errorf("UpdateSchedule(unknown) = %v, want ErrScheduleNotFound", err)
	}
	if err := s.RemoveSchedule(ctx, 4242); !errors.Is(err, ErrScheduleNotFound) {
		t.Errorf("RemoveSchedule(unknown) = %v, want ErrScheduleNotFound", err)
	}
}
