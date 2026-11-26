// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package backup

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Calendar is a parsed systemd calendar event (systemd.time(7)) for the
// internal job scheduler. Supported: the shorthands (minutely, hourly,
// daily, weekly, monthly, quarterly, semiannually, yearly/annually) and
// "[DOW] [[YYYY-]MM-DD] [HH:MM[:SS]]" where every numeric component is
// "*", a value, a list "a,b", a range "a..b" and an optional "/step";
// weekdays are names (Mon, monday) with lists and ranges ("Mon..Fri").
// Not supported: "~" (last days of the month), fractional seconds, time
// zones and the UTC suffix. Times are evaluated in the local time zone,
// like systemd timers.
type Calendar struct {
	spec                                   string
	dow                                    uint8 // bit 0 = Sunday; 0 = any
	year, month, day, hour, minute, second field
}

// field is one numeric component: a union of ranges (empty = any).
type field []rng

type rng struct{ lo, hi, step int }

func (f field) match(v int) bool {
	if len(f) == 0 {
		return true
	}
	for _, r := range f {
		if v >= r.lo && v <= r.hi && (v-r.lo)%r.step == 0 {
			return true
		}
	}
	return false
}

var shorthands = map[string]string{
	"minutely":     "*-*-* *:*:00",
	"hourly":       "*-*-* *:00:00",
	"daily":        "*-*-* 00:00:00",
	"weekly":       "Mon *-*-* 00:00:00",
	"monthly":      "*-*-01 00:00:00",
	"quarterly":    "*-01,04,07,10-01 00:00:00",
	"semiannually": "*-01,07-01 00:00:00",
	"yearly":       "*-01-01 00:00:00",
	"annually":     "*-01-01 00:00:00",
}

var weekdays = map[string]int{
	"sun": 0, "sunday": 0, "mon": 1, "monday": 1, "tue": 2, "tuesday": 2, "wed": 3, "wednesday": 3,
	"thu": 4, "thursday": 4, "fri": 5, "friday": 5, "sat": 6, "saturday": 6,
}

// ParseCalendar parses a systemd calendar event.
func ParseCalendar(spec string) (*Calendar, error) {
	s := strings.TrimSpace(spec)
	if s == "" {
		return nil, fmt.Errorf("empty schedule")
	}
	if x, ok := shorthands[strings.ToLower(s)]; ok {
		s = x
	}
	c := &Calendar{spec: spec}
	var haveDate, haveTime bool
	for _, tok := range strings.Fields(s) {
		switch {
		case strings.Contains(tok, ":"):
			if haveTime {
				return nil, fmt.Errorf("schedule %q: more than one time", spec)
			}
			haveTime = true
			parts := strings.Split(tok, ":")
			if len(parts) < 2 || len(parts) > 3 {
				return nil, fmt.Errorf("schedule %q: time must be HH:MM[:SS]", spec)
			}
			var err error
			if c.hour, err = parseField(parts[0], 0, 23); err != nil {
				return nil, fmt.Errorf("schedule %q: hour: %v", spec, err)
			}
			if c.minute, err = parseField(parts[1], 0, 59); err != nil {
				return nil, fmt.Errorf("schedule %q: minute: %v", spec, err)
			}
			c.second = field{{0, 0, 1}}
			if len(parts) == 3 {
				if c.second, err = parseField(parts[2], 0, 59); err != nil {
					return nil, fmt.Errorf("schedule %q: second: %v", spec, err)
				}
			}
		case isDateToken(tok):
			if haveDate {
				return nil, fmt.Errorf("schedule %q: more than one date", spec)
			}
			haveDate = true
			parts := strings.Split(tok, "-")
			if len(parts) == 2 {
				parts = append([]string{"*"}, parts...)
			}
			if len(parts) != 3 {
				return nil, fmt.Errorf("schedule %q: date must be [YYYY-]MM-DD", spec)
			}
			var err error
			if c.year, err = parseField(parts[0], 1970, 2199); err != nil {
				return nil, fmt.Errorf("schedule %q: year: %v", spec, err)
			}
			if c.month, err = parseField(parts[1], 1, 12); err != nil {
				return nil, fmt.Errorf("schedule %q: month: %v", spec, err)
			}
			if c.day, err = parseField(parts[2], 1, 31); err != nil {
				return nil, fmt.Errorf("schedule %q: day: %v", spec, err)
			}
		default:
			if haveDate || haveTime || c.dow != 0 {
				return nil, fmt.Errorf("schedule %q: weekdays must come first", spec)
			}
			d, err := parseWeekdays(tok)
			if err != nil {
				return nil, fmt.Errorf("schedule %q: %v", spec, err)
			}
			c.dow = d
		}
	}
	if !haveTime {
		c.hour, c.minute, c.second = field{{0, 0, 1}}, field{{0, 0, 1}}, field{{0, 0, 1}}
	}
	if c.Next(time.Now()).IsZero() {
		return nil, fmt.Errorf("schedule %q never elapses", spec)
	}
	return c, nil
}

func (c *Calendar) String() string { return c.spec }

func isDateToken(tok string) bool {
	if !strings.Contains(tok, "-") {
		return false
	}
	for _, r := range tok {
		if !(r >= '0' && r <= '9' || strings.ContainsRune("*-,./", r)) {
			return false
		}
	}
	return true
}

func parseWeekdays(tok string) (uint8, error) {
	var mask uint8
	for _, part := range strings.Split(strings.ToLower(tok), ",") {
		lo, hi, isRange := strings.Cut(part, "..")
		a, ok := weekdays[lo]
		if !ok {
			return 0, fmt.Errorf("unknown weekday %q", lo)
		}
		b := a
		if isRange {
			if b, ok = weekdays[hi]; !ok {
				return 0, fmt.Errorf("unknown weekday %q", hi)
			}
		}
		for d := a; ; d = (d + 1) % 7 {
			mask |= 1 << d
			if d == b {
				break
			}
		}
	}
	return mask, nil
}

// parseField parses "*", "a", "a,b", "a..b", each with an optional "/step".
func parseField(s string, min, max int) (field, error) {
	var f field
	for _, part := range strings.Split(s, ",") {
		step := 1
		if base, st, ok := strings.Cut(part, "/"); ok {
			n, err := strconv.Atoi(st)
			if err != nil || n <= 0 {
				return nil, fmt.Errorf("bad step %q", st)
			}
			step, part = n, base
		}
		r := rng{min, max, step}
		switch {
		case part == "*":
		case strings.Contains(part, ".."):
			a, b, _ := strings.Cut(part, "..")
			x, err1 := strconv.Atoi(a)
			y, err2 := strconv.Atoi(b)
			if err1 != nil || err2 != nil || x > y {
				return nil, fmt.Errorf("bad range %q", part)
			}
			r.lo, r.hi = x, y
		default:
			x, err := strconv.Atoi(part)
			if err != nil {
				return nil, fmt.Errorf("bad value %q", part)
			}
			r.lo = x
			if step == 1 {
				r.hi = x
			}
		}
		if r.lo < min || r.hi > max {
			return nil, fmt.Errorf("%q out of range %d..%d", part, min, max)
		}
		if r.lo == min && r.hi == max && step == 1 {
			return nil, nil // any
		}
		f = append(f, r)
	}
	return f, nil
}

// Next returns the first time strictly after t that matches, or the zero
// time if there is none within 8 years.
func (c *Calendar) Next(t time.Time) time.Time {
	loc := t.Location()
	t = t.Truncate(time.Second)
	day := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, loc)
	for i := 0; i < 366*8; i++ {
		d := day.AddDate(0, 0, i)
		if !c.year.match(d.Year()) || !c.month.match(int(d.Month())) || !c.day.match(d.Day()) {
			continue
		}
		if c.dow != 0 && c.dow&(1<<uint(d.Weekday())) == 0 {
			continue
		}
		for h := 0; h < 24; h++ {
			if !c.hour.match(h) {
				continue
			}
			for m := 0; m < 60; m++ {
				if !c.minute.match(m) {
					continue
				}
				for s := 0; s < 60; s++ {
					if !c.second.match(s) {
						continue
					}
					x := time.Date(d.Year(), d.Month(), d.Day(), h, m, s, 0, loc)
					// Skip non-existent local times (DST gaps normalise to another hour).
					if x.Hour() != h || x.Day() != d.Day() {
						continue
					}
					if x.After(t) {
						return x
					}
				}
			}
		}
	}
	return time.Time{}
}
