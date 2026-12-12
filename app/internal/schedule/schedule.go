// Package schedule parses workflow schedules (issue #90) and computes when
// they fire next. All times are UTC.
//
// A spec is one of:
//
//	every 6h        every N hours (1 to 168), counted from the last run
//	daily 02:30     every day at HH:MM
//	0 3 * * 1       a five-field cron expression (minute hour day month weekday)
//
// Cron fields accept *, numbers, ranges (1-5), steps (*/15, 0-30/10) and
// comma-separated lists. Weekday 0 and 7 are Sunday. As in classic cron,
// when both day of month and weekday are restricted, either one matching is
// enough.
package schedule

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// MaxIntervalHours is the longest "every N hours" interval.
const MaxIntervalHours = 168

// Spec is a parsed schedule.
type Spec struct {
	kind     string // "every", "daily" or "cron"
	hours    int
	hour     int
	minute   int
	cron     [5]uint64 // bit sets per field
	domStar  bool
	dowStar  bool
	original string
}

// String returns the canonical spec text, which Parse accepts.
func (s Spec) String() string {
	switch s.kind {
	case "every":
		return fmt.Sprintf("every %dh", s.hours)
	case "daily":
		return fmt.Sprintf("daily %02d:%02d", s.hour, s.minute)
	}
	return s.original
}

// Describe returns a short human-readable description.
func (s Spec) Describe() string {
	switch s.kind {
	case "every":
		if s.hours == 1 {
			return "every hour"
		}
		return fmt.Sprintf("every %d hours", s.hours)
	case "daily":
		return fmt.Sprintf("daily at %02d:%02d UTC", s.hour, s.minute)
	}
	return "cron " + s.original + " (UTC)"
}

// Mode reports "every", "daily" or "cron", for the schedule form.
func (s Spec) Mode() string { return s.kind }

// Hours returns the interval of an "every" spec.
func (s Spec) Hours() int { return s.hours }

// Clock returns the HH:MM of a "daily" spec.
func (s Spec) Clock() string { return fmt.Sprintf("%02d:%02d", s.hour, s.minute) }

// Parse reads a spec. It rejects cron expressions that never fire.
func Parse(text string) (Spec, error) {
	text = strings.Join(strings.Fields(text), " ")
	lower := strings.ToLower(text)
	switch {
	case text == "":
		return Spec{}, errors.New("schedule is empty")
	case strings.HasPrefix(lower, "every "):
		v := strings.TrimSpace(strings.TrimPrefix(lower, "every "))
		for _, suf := range []string{" hours", " hour", "hours", "hour", "h"} {
			if strings.HasSuffix(v, suf) {
				v = strings.TrimSpace(strings.TrimSuffix(v, suf))
				break
			}
		}
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > MaxIntervalHours {
			return Spec{}, fmt.Errorf("interval must be 1 to %d hours, such as \"every 6h\"", MaxIntervalHours)
		}
		return Spec{kind: "every", hours: n}, nil
	case strings.HasPrefix(lower, "daily "):
		h, m, err := ParseClock(strings.TrimPrefix(lower, "daily "))
		if err != nil {
			return Spec{}, err
		}
		return Spec{kind: "daily", hour: h, minute: m}, nil
	}
	return parseCron(text)
}

// ParseClock reads a 24-hour HH:MM time.
func ParseClock(v string) (hour, minute int, err error) {
	t, perr := time.Parse("15:04", strings.TrimSpace(v))
	if perr != nil {
		return 0, 0, errors.New("time must be HH:MM (24-hour, UTC), such as \"02:30\"")
	}
	return t.Hour(), t.Minute(), nil
}

var cronRanges = [5]struct {
	name     string
	min, max int
}{{"minute", 0, 59}, {"hour", 0, 23}, {"day of month", 1, 31}, {"month", 1, 12}, {"weekday", 0, 7}}

func parseCron(text string) (Spec, error) {
	fields := strings.Fields(text)
	if len(fields) != 5 {
		return Spec{}, errors.New(`use "every N hours", "daily HH:MM" or a cron expression with five fields (minute hour day month weekday)`)
	}
	s := Spec{kind: "cron", original: strings.Join(fields, " ")}
	for i, f := range fields {
		bits, err := parseField(f, cronRanges[i].min, cronRanges[i].max)
		if err != nil {
			return Spec{}, fmt.Errorf("cron %s field %q: %v", cronRanges[i].name, f, err)
		}
		s.cron[i] = bits
	}
	if s.cron[4]&(1<<7) != 0 { // 7 is Sunday too
		s.cron[4] |= 1
	}
	s.domStar = fields[2] == "*" || fields[2] == "*/1"
	s.dowStar = fields[4] == "*" || fields[4] == "*/1"
	if s.Next(time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)).IsZero() {
		return Spec{}, errors.New("this cron expression never fires")
	}
	return s, nil
}

func parseField(f string, lo, hi int) (uint64, error) {
	var bits uint64
	for _, part := range strings.Split(f, ",") {
		step := 1
		if i := strings.IndexByte(part, '/'); i >= 0 {
			n, err := strconv.Atoi(part[i+1:])
			if err != nil || n < 1 || n > hi {
				return 0, errors.New("bad step")
			}
			step, part = n, part[:i]
		}
		a, b := lo, hi
		switch {
		case part == "*":
		case strings.Contains(part, "-"):
			x, y, _ := strings.Cut(part, "-")
			var err1, err2 error
			a, err1 = strconv.Atoi(x)
			b, err2 = strconv.Atoi(y)
			if err1 != nil || err2 != nil || a > b {
				return 0, errors.New("bad range")
			}
		default:
			n, err := strconv.Atoi(part)
			if err != nil {
				return 0, errors.New("not a number")
			}
			a, b = n, n
			if step > 1 { // "5/15" means from 5 to the end
				b = hi
			}
		}
		if a < lo || b > hi {
			return 0, fmt.Errorf("out of range %d-%d", lo, hi)
		}
		for v := a; v <= b; v += step {
			bits |= 1 << uint(v)
		}
	}
	return bits, nil
}

func has(bits uint64, v int) bool { return bits&(1<<uint(v)) != 0 }

func (s Spec) dayMatches(t time.Time) bool {
	dom := has(s.cron[2], t.Day())
	dow := has(s.cron[4], int(t.Weekday()))
	switch {
	case s.domStar && s.dowStar:
		return true
	case s.domStar:
		return dow
	case s.dowStar:
		return dom
	}
	return dom || dow
}

// Next returns the first firing time strictly after t, at whole minutes, or
// the zero time if a cron expression never fires within five years.
func (s Spec) Next(t time.Time) time.Time {
	t = t.UTC().Truncate(time.Minute)
	switch s.kind {
	case "every":
		return t.Add(time.Duration(s.hours) * time.Hour)
	case "daily":
		n := time.Date(t.Year(), t.Month(), t.Day(), s.hour, s.minute, 0, 0, time.UTC)
		if !n.After(t) {
			n = n.AddDate(0, 0, 1)
		}
		return n
	}
	n := t.Add(time.Minute)
	limit := t.AddDate(5, 0, 0)
	for n.Before(limit) {
		switch {
		case !has(s.cron[3], int(n.Month())):
			n = time.Date(n.Year(), n.Month()+1, 1, 0, 0, 0, 0, time.UTC)
		case !s.dayMatches(n):
			n = time.Date(n.Year(), n.Month(), n.Day()+1, 0, 0, 0, 0, time.UTC)
		case !has(s.cron[1], n.Hour()):
			n = time.Date(n.Year(), n.Month(), n.Day(), n.Hour()+1, 0, 0, 0, time.UTC)
		case !has(s.cron[0], n.Minute()):
			n = n.Add(time.Minute)
		default:
			return n
		}
	}
	return time.Time{}
}

// After returns when a schedule that was due at slot fires next, given the
// current time: the slot after the one that fired, or, if that is already
// past (the app was down), the next one after now, so missed slots collapse
// into the single run that just fired.
func (s Spec) After(slot, now time.Time) time.Time {
	n := s.Next(slot)
	if !n.After(now) {
		n = s.Next(now)
	}
	return n
}
