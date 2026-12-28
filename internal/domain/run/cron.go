package run

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata"
)

var (
	ErrInvalidScheduleSpec = errors.New("invalid_schedule_spec")
	ErrCronIntervalTooShort = errors.New("cron_interval_too_short")
)

const MinCronInterval = 5 * time.Minute

// CronExpr represents a parsed standard 5-field cron expression
// (minute, hour, day-of-month, month, day-of-week).
type CronExpr struct {
	minute    uint64 // bits 0..59
	hour      uint32 // bits 0..23
	dom       uint32 // bits 1..31
	month     uint16 // bits 1..12
	dow       uint8  // bits 0..6 (0 = Sunday)
	domWild   bool
	dowWild   bool
}

// LoadCompanionLocation loads a valid IANA timezone, defaulting to Asia/Shanghai
// when empty.
func LoadCompanionLocation(tz string) (*time.Location, error) {
	tz = strings.TrimSpace(tz)
	if tz == "" {
		tz = DefaultCompanionTimezone
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return nil, fmt.Errorf("invalid timezone %q: %w", tz, err)
	}
	return loc, nil
}

// CompanionBudgetDay returns YYYY-MM-DD in the user's configured timezone.
func CompanionBudgetDay(now time.Time, tz string) string {
	loc, err := LoadCompanionLocation(tz)
	if err != nil {
		loc = time.UTC
	}
	return now.In(loc).Format("2006-01-02")
}

// ValidHHMM checks whether v is a valid 24-hour "HH:MM" clock string.
func ValidHHMM(v string) bool {
	if len(v) != 5 || v[2] != ':' {
		return false
	}
	h, err1 := strconv.Atoi(v[0:2])
	m, err2 := strconv.Atoi(v[3:5])
	if err1 != nil || err2 != nil {
		return false
	}
	return h >= 0 && h <= 23 && m >= 0 && m <= 59
}

// IsQuietHours reports whether now falls inside [start, end) in timezone.
// Supports overnight windows such as 23:00..08:00.
func IsQuietHours(start, end, timezone string, now time.Time) bool {
	if !ValidHHMM(start) || !ValidHHMM(end) || start == end {
		return false
	}
	loc, err := LoadCompanionLocation(timezone)
	if err != nil {
		loc = time.UTC
	}
	lt := now.In(loc)
	cur := lt.Hour()*60 + lt.Minute()
	sMin := mustHHMM(start)
	eMin := mustHHMM(end)
	if sMin < eMin {
		return cur >= sMin && cur < eMin
	}
	return cur >= sMin || cur < eMin
}

func mustHHMM(v string) int {
	h, _ := strconv.Atoi(v[0:2])
	m, _ := strconv.Atoi(v[3:5])
	return h*60 + m
}

// ParseCron parses a standard 5-field cron expression.
func ParseCron(spec string) (CronExpr, error) {
	fields := strings.Fields(strings.TrimSpace(spec))
	if len(fields) != 5 {
		return CronExpr{}, fmt.Errorf("%w: expected 5 fields", ErrInvalidScheduleSpec)
	}
	minMask, _, err := parseCronField(fields[0], 0, 59, false)
	if err != nil {
		return CronExpr{}, fmt.Errorf("%w: minute: %v", ErrInvalidScheduleSpec, err)
	}
	hourMask, _, err := parseCronField(fields[1], 0, 23, false)
	if err != nil {
		return CronExpr{}, fmt.Errorf("%w: hour: %v", ErrInvalidScheduleSpec, err)
	}
	domMask, domWild, err := parseCronField(fields[2], 1, 31, false)
	if err != nil {
		return CronExpr{}, fmt.Errorf("%w: dom: %v", ErrInvalidScheduleSpec, err)
	}
	monMask, _, err := parseCronField(fields[3], 1, 12, false)
	if err != nil {
		return CronExpr{}, fmt.Errorf("%w: month: %v", ErrInvalidScheduleSpec, err)
	}
	dowMask, dowWild, err := parseCronField(fields[4], 0, 6, true)
	if err != nil {
		return CronExpr{}, fmt.Errorf("%w: dow: %v", ErrInvalidScheduleSpec, err)
	}
	return CronExpr{
		minute:  minMask,
		hour:    uint32(hourMask),
		dom:     uint32(domMask),
		month:   uint16(monMask),
		dow:     uint8(dowMask),
		domWild: domWild,
		dowWild: dowWild,
	}, nil
}

func parseCronField(field string, minVal, maxVal int, allowSevenAsZero bool) (uint64, bool, error) {
	if field == "" {
		return 0, false, errors.New("empty field")
	}
	isWild := field == "*"
	var mask uint64
	parts := strings.Split(field, ",")
	for _, part := range parts {
		if part == "" {
			return 0, false, errors.New("empty list item")
		}
		step := 1
		rangeExpr := part
		if idx := strings.IndexByte(part, '/'); idx >= 0 {
			rangeExpr = part[:idx]
			stepStr := part[idx+1:]
			if stepStr == "" {
				return 0, false, errors.New("empty step")
			}
			v, err := strconv.Atoi(stepStr)
			if err != nil || v <= 0 {
				return 0, false, errors.New("invalid step")
			}
			step = v
		}
		var lo, hi int
		switch {
		case rangeExpr == "*":
			lo, hi = minVal, maxVal
		case strings.Contains(rangeExpr, "-"):
			bounds := strings.Split(rangeExpr, "-")
			if len(bounds) != 2 {
				return 0, false, errors.New("invalid range")
			}
			var err error
			lo, err = parseCronNum(bounds[0], minVal, maxVal, allowSevenAsZero)
			if err != nil {
				return 0, false, err
			}
			hi, err = parseCronNum(bounds[1], minVal, maxVal, allowSevenAsZero)
			if err != nil {
				return 0, false, err
			}
			if lo > hi {
				return 0, false, errors.New("range start > end")
			}
		default:
			v, err := parseCronNum(rangeExpr, minVal, maxVal, allowSevenAsZero)
			if err != nil {
				return 0, false, err
			}
			lo = v
			if strings.Contains(part, "/") {
				hi = maxVal
			} else {
				hi = v
			}
		}
		for v := lo; v <= hi; v += step {
			bit := v
			if allowSevenAsZero && bit == 7 {
				bit = 0
			}
			mask |= uint64(1) << uint(bit)
		}
	}
	if mask == 0 {
		return 0, false, errors.New("empty match set")
	}
	return mask, isWild, nil
}

func parseCronNum(s string, minVal, maxVal int, allowSevenAsZero bool) (int, error) {
	v, err := strconv.Atoi(s)
	if err != nil {
		return 0, errors.New("non-integer value")
	}
	if allowSevenAsZero && v == 7 {
		return 7, nil
	}
	if v < minVal || v > maxVal {
		return 0, fmt.Errorf("value %d out of range [%d,%d]", v, minVal, maxVal)
	}
	return v, nil
}

func (c CronExpr) matchesDay(t time.Time) bool {
	domMatch := (c.dom & (1 << uint(t.Day()))) != 0
	dowMatch := (c.dow & (1 << uint(t.Weekday()))) != 0
	if c.domWild && c.dowWild {
		return true
	}
	if c.domWild {
		return dowMatch
	}
	if c.dowWild {
		return domMatch
	}
	return domMatch || dowMatch
}

// Next returns the first timestamp strictly after `after` matching c, computed
// in `loc` and returned in UTC.
func (c CronExpr) Next(after time.Time, loc *time.Location) (time.Time, bool) {
	if loc == nil {
		loc = time.UTC
	}
	t := after.In(loc).Truncate(time.Minute).Add(time.Minute)
	limit := t.AddDate(4, 0, 1)
	for t.Before(limit) {
		if (c.month & (1 << uint(t.Month()))) == 0 {
			t = time.Date(t.Year(), t.Month()+1, 1, 0, 0, 0, 0, loc)
			continue
		}
		if !c.matchesDay(t) {
			t = time.Date(t.Year(), t.Month(), t.Day()+1, 0, 0, 0, 0, loc)
			continue
		}
		if (c.hour & (1 << uint(t.Hour()))) == 0 {
			t = time.Date(t.Year(), t.Month(), t.Day(), t.Hour()+1, 0, 0, 0, loc)
			continue
		}
		if (c.minute & (1 << uint(t.Minute()))) == 0 {
			t = t.Add(time.Minute)
			continue
		}
		return t.UTC(), true
	}
	return time.Time{}, false
}

// ValidateMinInterval ensures consecutive firings are at least minGap apart.
func (c CronExpr) ValidateMinInterval(minGap time.Duration, ref time.Time, loc *time.Location) error {
	prev, ok := c.Next(ref, loc)
	if !ok {
		return fmt.Errorf("%w: schedule never fires", ErrInvalidScheduleSpec)
	}
	for i := 0; i < 128; i++ {
		next, ok := c.Next(prev, loc)
		if !ok {
			break
		}
		if next.Sub(prev) < minGap {
			return fmt.Errorf("%w: interval %s is shorter than minimum %s", ErrCronIntervalTooShort, next.Sub(prev), minGap)
		}
		prev = next
	}
	return nil
}

// ValidateScheduleSpec validates kind + spec under timezone and returns the
// next UTC fire timestamp after `now`.
func ValidateScheduleSpec(kind, spec, timezone string, now time.Time) (time.Time, error) {
	spec = strings.TrimSpace(spec)
	if spec == "" || len(spec) > 128 {
		return time.Time{}, ErrInvalidScheduleSpec
	}
	loc, err := LoadCompanionLocation(timezone)
	if err != nil {
		return time.Time{}, fmt.Errorf("%w: %v", ErrInvalidScheduleSpec, err)
	}
	switch kind {
	case ScheduleKindOnce:
		t, err := time.Parse(time.RFC3339, spec)
		if err != nil {
			return time.Time{}, fmt.Errorf("%w: once spec must be RFC3339", ErrInvalidScheduleSpec)
		}
		utc := t.UTC().Truncate(time.Microsecond)
		if !utc.After(now.UTC().Add(-time.Minute)) {
			return time.Time{}, fmt.Errorf("%w: once timestamp must be in the future", ErrInvalidScheduleSpec)
		}
		return utc, nil
	case ScheduleKindCron, ScheduleKindConsolidation:
		expr, err := ParseCron(spec)
		if err != nil {
			return time.Time{}, err
		}
		if err := expr.ValidateMinInterval(MinCronInterval, now, loc); err != nil {
			return time.Time{}, err
		}
		next, ok := expr.Next(now, loc)
		if !ok {
			return time.Time{}, fmt.Errorf("%w: schedule never fires", ErrInvalidScheduleSpec)
		}
		return next.UTC().Truncate(time.Microsecond), nil
	default:
		return time.Time{}, fmt.Errorf("%w: unsupported kind %q", ErrInvalidScheduleSpec, kind)
	}
}

// NextScheduleFire computes the next UTC fire time strictly after `after`.
func NextScheduleFire(kind, spec, timezone string, after time.Time) (time.Time, bool, error) {
	switch kind {
	case ScheduleKindOnce:
		return time.Time{}, false, nil
	case ScheduleKindCron, ScheduleKindConsolidation:
		loc, err := LoadCompanionLocation(timezone)
		if err != nil {
			loc = time.UTC
		}
		expr, err := ParseCron(spec)
		if err != nil {
			return time.Time{}, false, err
		}
		next, ok := expr.Next(after, loc)
		if !ok {
			return time.Time{}, false, nil
		}
		return next.UTC().Truncate(time.Microsecond), true, nil
	default:
		return time.Time{}, false, fmt.Errorf("%w: unsupported kind %q", ErrInvalidScheduleSpec, kind)
	}
}
