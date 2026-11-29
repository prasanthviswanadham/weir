package config

import (
	"fmt"
	"strings"
	"time"
)

// ProposeSchedule is either an interval or a weekly slot.
type ProposeSchedule struct {
	Interval time.Duration
	Weekday  time.Weekday
	Hour     int
	Minute   int
	Weekly   bool
}

var weekdays = map[string]time.Weekday{
	"sun": time.Sunday, "mon": time.Monday, "tue": time.Tuesday, "wed": time.Wednesday,
	"thu": time.Thursday, "fri": time.Friday, "sat": time.Saturday,
}

// ParseProposeSchedule parses "Mon 06:00" or a duration like "7d".
func ParseProposeSchedule(s string) (ProposeSchedule, error) {
	s = strings.TrimSpace(s)
	fields := strings.Fields(s)
	if len(fields) == 2 {
		wd, ok := weekdays[strings.ToLower(fields[0])[:min(3, len(fields[0]))]]
		if !ok {
			return ProposeSchedule{}, fmt.Errorf("unknown weekday %q", fields[0])
		}
		var h, m int
		if _, err := fmt.Sscanf(fields[1], "%d:%d", &h, &m); err != nil || h < 0 || h > 23 || m < 0 || m > 59 {
			return ProposeSchedule{}, fmt.Errorf("invalid time %q (want HH:MM)", fields[1])
		}
		return ProposeSchedule{Weekly: true, Weekday: wd, Hour: h, Minute: m}, nil
	}
	d, err := ParseDuration(s)
	if err != nil || d <= 0 {
		return ProposeSchedule{}, fmt.Errorf("want \"Mon 06:00\" or a duration, got %q", s)
	}
	return ProposeSchedule{Interval: d}, nil
}

// Due reports whether a task scheduled this way is due at now, given the
// time it last ran.
func (p ProposeSchedule) Due(now, last time.Time, loc *time.Location) bool {
	if !p.Weekly {
		return last.IsZero() || now.Sub(last) >= p.Interval
	}
	n := now.In(loc)
	// Most recent slot at or before now.
	daysBack := (int(n.Weekday()) - int(p.Weekday) + 7) % 7
	slot := time.Date(n.Year(), n.Month(), n.Day()-daysBack, p.Hour, p.Minute, 0, 0, loc)
	if slot.After(n) {
		slot = slot.AddDate(0, 0, -7)
	}
	return last.Before(slot)
}

// IntervalDue reports whether an interval task is due.
func IntervalDue(now, last time.Time, every time.Duration) bool {
	return last.IsZero() || now.Sub(last) >= every
}
