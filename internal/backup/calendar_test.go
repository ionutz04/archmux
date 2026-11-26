// SPDX-License-Identifier: AGPL-3.0-or-later
// Copyright (C) archmox contributors

package backup

import (
	"os/exec"
	"strings"
	"testing"
	"time"
)

func TestCalendarNext(t *testing.T) {
	loc := time.FixedZone("T", 3600)
	base := time.Date(2026, 11, 26, 14, 30, 15, 0, loc) // a Thursday
	cases := []struct {
		spec string
		want string
	}{
		{"daily", "2026-11-27 00:00:00"},
		{"hourly", "2026-11-26 15:00:00"},
		{"minutely", "2026-11-26 14:31:00"},
		{"weekly", "2026-11-30 00:00:00"},
		{"monthly", "2026-12-01 00:00:00"},
		{"yearly", "2027-01-01 00:00:00"},
		{"quarterly", "2027-01-01 00:00:00"},
		{"02:00", "2026-11-27 02:00:00"},
		{"14:30", "2026-11-27 14:30:00"},
		{"14:31", "2026-11-26 14:31:00"},
		{"*-*-* 02:00", "2026-11-27 02:00:00"},
		{"Sat 03:30", "2026-11-28 03:30:00"},
		{"Mon..Fri 02:00", "2026-11-27 02:00:00"},
		{"Sat,Sun 01:00", "2026-11-28 01:00:00"},
		{"Fri..Mon 05:00", "2026-11-27 05:00:00"},
		{"*:0/15", "2026-11-26 14:45:00"},
		{"*:00/20:30", "2026-11-26 14:40:30"},
		{"12-24 18:00", "2026-12-24 18:00:00"},
		{"2027-03-01", "2027-03-01 00:00:00"},
		{"*-02-29 00:00", "2028-02-29 00:00:00"},
		{"0..6/3:00", "2026-11-27 00:00:00"},
		{"Mon *-*-1..7 04:00", "2026-12-07 04:00:00"},
	}
	for _, c := range cases {
		cal, err := ParseCalendar(c.spec)
		if err != nil {
			t.Errorf("%q: %v", c.spec, err)
			continue
		}
		got := cal.Next(base).Format("2006-01-02 15:04:05")
		if got != c.want {
			t.Errorf("%q: next = %s, want %s", c.spec, got, c.want)
		}
	}
	for _, bad := range []string{"", "Funday", "25:00", "*-13-01", "1:2:3:4", "02:00 03:00", "*-02-30", "02:00 Mon"} {
		if _, err := ParseCalendar(bad); err == nil {
			t.Errorf("%q: expected an error", bad)
		}
	}
}

// TestCalendarMatchesSystemd compares with systemd-analyze where present.
func TestCalendarMatchesSystemd(t *testing.T) {
	if _, err := exec.LookPath("systemd-analyze"); err != nil {
		t.Skip("systemd-analyze missing")
	}
	now := time.Now()
	for _, spec := range []string{"daily", "Mon..Fri 02:00", "*:0/15", "Sat 03:30", "*-*-01 06:00", "weekly"} {
		out, err := exec.Command("systemd-analyze", "calendar", "--base-time="+now.Format("2006-01-02 15:04:05"), spec).Output()
		if err != nil {
			t.Skipf("systemd-analyze calendar: %v", err)
		}
		var sd string
		for _, l := range strings.Split(string(out), "\n") {
			if k, v, ok := strings.Cut(strings.TrimSpace(l), ":"); ok && k == "Next elapse" {
				f := strings.Fields(v) // Thu 2026-11-26 15:00:00 CET
				if len(f) >= 3 {
					sd = f[1] + " " + f[2]
				}
			}
		}
		cal, err := ParseCalendar(spec)
		if err != nil {
			t.Fatal(err)
		}
		if got := cal.Next(now).Format("2006-01-02 15:04:05"); got != sd {
			t.Errorf("%q: archmox %s, systemd %s", spec, got, sd)
		}
	}
}
