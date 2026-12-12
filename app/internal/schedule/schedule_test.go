package schedule

import (
	"testing"
	"time"
)

func at(s string) time.Time {
	t, err := time.Parse("2006-01-02 15:04", s)
	if err != nil {
		panic(err)
	}
	return t
}

func TestParseAndNext(t *testing.T) {
	cases := []struct {
		spec, canon, from, want string
	}{
		{"every 6h", "every 6h", "2026-11-22 10:17", "2026-11-22 16:17"},
		{"Every 2 hours", "every 2h", "2026-11-22 23:00", "2026-11-23 01:00"},
		{"daily 02:30", "daily 02:30", "2026-11-22 01:00", "2026-11-22 02:30"},
		{"daily 2:30", "daily 02:30", "2026-11-22 02:30", "2026-11-23 02:30"},
		{"0 3 * * 1", "0 3 * * 1", "2026-11-22 10:00", "2026-11-23 03:00"}, // Sunday -> Monday
		{"*/15 * * * *", "*/15 * * * *", "2026-11-22 10:01", "2026-11-22 10:15"},
		{"30 9 1 * *", "30 9 1 * *", "2026-11-22 10:00", "2026-12-01 09:30"},
		{"0 0 29 2 *", "0 0 29 2 *", "2026-03-01 00:00", "2028-02-29 00:00"},
		{"0 12 * * 7", "0 12 * * 7", "2026-11-22 12:00", "2026-11-29 12:00"}, // 7 = Sunday
		{"0 8 13 * 5", "0 8 13 * 5", "2026-11-22 00:00", "2026-11-27 08:00"}, // day 13 OR Friday
		{"0 9-17/4 * * 1-5", "0 9-17/4 * * 1-5", "2026-11-23 09:00", "2026-11-23 13:00"},
	}
	for _, c := range cases {
		s, err := Parse(c.spec)
		if err != nil {
			t.Errorf("%q: %v", c.spec, err)
			continue
		}
		if s.String() != c.canon {
			t.Errorf("%q: canonical %q, want %q", c.spec, s.String(), c.canon)
		}
		if got := s.Next(at(c.from)); !got.Equal(at(c.want)) {
			t.Errorf("%q from %s: next %s, want %s", c.spec, c.from, got, c.want)
		}
	}
}

func TestParseRejects(t *testing.T) {
	for _, spec := range []string{"", "every 0h", "every 200h", "every x", "daily 25:00", "daily noon",
		"* * * *", "60 * * * *", "* 24 * * *", "0 0 31 2 *", "5-1 * * * *", "*/0 * * * *", "a b c d e"} {
		if _, err := Parse(spec); err == nil {
			t.Errorf("%q: accepted", spec)
		}
	}
}

func TestAfterCollapsesMissedSlots(t *testing.T) {
	s, _ := Parse("every 1h")
	// On time: the following slot.
	if got := s.After(at("2026-11-22 10:00"), at("2026-11-22 10:00")); !got.Equal(at("2026-11-22 11:00")) {
		t.Errorf("on time: %s", got)
	}
	// After a day of downtime: one hour from now, not 23 catch-up slots.
	if got := s.After(at("2026-11-21 10:00"), at("2026-11-22 10:30")); !got.Equal(at("2026-11-22 11:30")) {
		t.Errorf("after downtime: %s", got)
	}
	d, _ := Parse("daily 03:00")
	if got := d.After(at("2026-11-20 03:00"), at("2026-11-22 09:00")); !got.Equal(at("2026-11-23 03:00")) {
		t.Errorf("daily after downtime: %s", got)
	}
}
