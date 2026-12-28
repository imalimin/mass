package run

import (
	"errors"
	"testing"
	"time"
)

func TestCronParsingAndMinInterval(t *testing.T) {
	now := time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)

	// Valid schedules.
	for _, spec := range []string{"30 8 * * *", "0 */2 * * *", "*/5 * * * *", "30 1 * * 1-5"} {
		next, err := ValidateScheduleSpec(ScheduleKindCron, spec, "Asia/Shanghai", now)
		if err != nil {
			t.Fatalf("expected valid spec %q, got error: %v", spec, err)
		}
		if !next.After(now) {
			t.Fatalf("expected next fire after now for %q, got %v", spec, next)
		}
	}

	// Too frequent schedules must be rejected (< 5m).
	for _, spec := range []string{"* * * * *", "*/2 * * * *", "0,3 * * * *", "58,1 * * * *"} {
		_, err := ValidateScheduleSpec(ScheduleKindCron, spec, "Asia/Shanghai", now)
		if !errors.Is(err, ErrCronIntervalTooShort) {
			t.Fatalf("expected ErrCronIntervalTooShort for %q, got %v", spec, err)
		}
	}

	// Asia/Shanghai 08:30 equals 00:30 UTC.
	next, err := ValidateScheduleSpec(ScheduleKindCron, "30 8 * * *", "Asia/Shanghai", now)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := time.Date(2026, 6, 1, 0, 30, 0, 0, time.UTC)
	if !next.Equal(want) {
		t.Fatalf("got %v, want %v", next, want)
	}
}

func TestIsQuietHours(t *testing.T) {
	loc, _ := LoadCompanionLocation("Asia/Shanghai")
	t2330 := time.Date(2026, 6, 1, 23, 30, 0, 0, loc)
	t0730 := time.Date(2026, 6, 2, 7, 30, 0, 0, loc)
	t0900 := time.Date(2026, 6, 2, 9, 0, 0, 0, loc)

	if !IsQuietHours("23:00", "08:00", "Asia/Shanghai", t2330) {
		t.Fatal("23:30 should be inside overnight quiet hours 23:00-08:00")
	}
	if !IsQuietHours("23:00", "08:00", "Asia/Shanghai", t0730) {
		t.Fatal("07:30 should be inside overnight quiet hours 23:00-08:00")
	}
	if IsQuietHours("23:00", "08:00", "Asia/Shanghai", t0900) {
		t.Fatal("09:00 should be outside overnight quiet hours 23:00-08:00")
	}
}
