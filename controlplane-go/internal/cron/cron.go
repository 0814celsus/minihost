// Package cron computes fire times for cron expressions and runs the scheduler.
//
// Expressions mean exactly what they meant in the Python control plane, which
// used APScheduler 3. Two things differ from Unix cron:
//
//   - numeric weekdays count from Monday: 0 = Monday ... 6 = Sunday. Names
//     (mon-fri, sun) are unambiguous.
//   - day of month and day of week must both match, not either of them.
//
// testdata/cron.json, generated from APScheduler, pins this down, daylight
// saving changes included.
package cron

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

type field int

const (
	month field = iota
	day
	weekday
	hour
	minute
	numFields
)

var (
	fieldNames = [numFields]string{"month", "day", "day_of_week", "hour", "minute"}
	minValue   = [numFields]int{1, 1, 0, 0, 0}
	maxValue   = [numFields]int{12, 31, 6, 23, 59}

	monthNames   = []string{"jan", "feb", "mar", "apr", "may", "jun", "jul", "aug", "sep", "oct", "nov", "dec"}
	weekdayNames = []string{"mon", "tue", "wed", "thu", "fri", "sat", "sun"}

	allRE   = regexp.MustCompile(`^\*(?:/(\d+))?$`)
	rangeRE = regexp.MustCompile(`^(\d+)(?:-(\d+))?(?:/(\d+))?$`)
	namesRE = regexp.MustCompile(`^([a-z]+)(?:-([a-z]+))?$`)
)

const maxYear = 9999

// Trigger computes fire times in its timezone.
type Trigger struct {
	sets    [numFields]uint64 // bit n set: value n matches
	lastDay bool              // "last": the last day of the month matches too
	start   time.Time         // no runs before this; zero = no limit
	loc     *time.Location
}

// Parse reads a five-field crontab expression: minute hour day month weekday.
func Parse(expr string, loc *time.Location) (*Trigger, error) {
	f := strings.Fields(expr)
	if len(f) != 5 {
		return nil, fmt.Errorf("wrong number of fields; got %d, expected 5", len(f))
	}
	return build([numFields]string{minute: f[0], hour: f[1], day: f[2], month: f[3], weekday: f[4]}, loc, time.Time{})
}

// Calendar is a trigger at hour:minute on the matching days from start on. days
// and weekdays use the crontab syntax; "" matches every day.
func Calendar(h, m int, days, weekdays string, start time.Time, loc *time.Location) (*Trigger, error) {
	star := func(s string) string {
		if s == "" {
			return "*"
		}
		return s
	}
	return build([numFields]string{minute: strconv.Itoa(m), hour: strconv.Itoa(h), day: star(days), month: "*",
		weekday: star(weekdays)}, loc, start)
}

func build(exprs [numFields]string, loc *time.Location, start time.Time) (*Trigger, error) {
	t := &Trigger{loc: loc, start: start}
	for f := range numFields {
		for _, part := range strings.Split(exprs[f], ",") {
			if err := t.add(f, strings.ToLower(strings.TrimSpace(part))); err != nil {
				return nil, err
			}
		}
	}
	return t, nil
}

// add compiles one element of a comma-separated list into the field's set.
func (t *Trigger) add(f field, expr string) error {
	invalid := func(format string, args ...any) error {
		return fmt.Errorf("error validating expression '%s': %s", expr, fmt.Sprintf(format, args...))
	}
	first, last, step := minValue[f], maxValue[f], 0
	if m := allRE.FindStringSubmatch(expr); m != nil {
		if m[1] != "" {
			step = number(m[1])
			if step == 0 {
				return invalid("increment must be higher than 0")
			}
		}
	} else if m := rangeRE.FindStringSubmatch(expr); m != nil {
		first = number(m[1])
		switch {
		case m[2] != "":
			last = number(m[2])
		case m[3] == "":
			last = first
		}
		if m[3] != "" {
			step = number(m[3])
			if step == 0 {
				return invalid("increment must be higher than 0")
			}
		}
	} else if f == day && expr == "last" {
		t.lastDay = true
		return nil
	} else if m := namesRE.FindStringSubmatch(expr); m != nil && (f == month || f == weekday) {
		names, base := monthNames, 1
		if f == weekday {
			names, base = weekdayNames, 0
		}
		var ok bool
		if first, ok = index(names, m[1], base); !ok {
			return invalid("invalid %s name \"%s\"", fieldNames[f], m[1])
		}
		last = first
		if m[2] != "" {
			if last, ok = index(names, m[2], base); !ok {
				return invalid("invalid %s name \"%s\"", fieldNames[f], m[2])
			}
		}
	} else {
		return fmt.Errorf("unrecognized expression \"%s\" for field \"%s\"", expr, fieldNames[f])
	}

	switch {
	case first < minValue[f]:
		return invalid("the first value (%d) is lower than the minimum value (%d)", first, minValue[f])
	case last > maxValue[f]:
		return invalid("the last value (%d) is higher than the maximum value (%d)", last, maxValue[f])
	case first > last:
		return invalid("the minimum value in a range must not be higher than the maximum")
	case step > last-first:
		return invalid("the step value (%d) is higher than the total range of the expression (%d)", step, last-first)
	}
	for v := first; v <= last; v += max(step, 1) {
		t.sets[f] |= 1 << v
	}
	return nil
}

func number(s string) int {
	n, err := strconv.Atoi(s)
	if err != nil {
		return 1 << 30 // too many digits: out of every range
	}
	return n
}

func index(names []string, name string, base int) (int, bool) {
	i := slices.Index(names, name)
	return i + base, i >= 0
}

// Next returns the first fire time at or after now, or after prev if prev is
// set. The zero time means there is none.
func (t *Trigger) Next(prev, now time.Time) time.Time {
	from := now
	if !prev.IsZero() {
		if after := prev.Add(time.Microsecond); after.Before(now) {
			from = after
		}
		if !from.After(prev) {
			from = prev.Add(time.Microsecond)
		}
	} else if t.start.After(now) {
		from = t.start
	}
	if r := from.Truncate(time.Second); r.Before(from) {
		from = r.Add(time.Second)
	}

	c := localClock(from, t.loc)
	// Walk from the most to the least significant field. A field without a match
	// carries into the one before it; everything after it restarts at its minimum.
	for f := month; ; {
		if f < 0 || c.wall.Year() > maxYear {
			return time.Time{}
		}
		if f == numFields {
			if c.wall.Second() == 0 {
				return c.instant(t.loc)
			}
			f = c.increment(t.loc, minute)
			continue
		}
		cur := c.value(f)
		next, ok := t.nextValue(f, cur, c.wall)
		switch {
		case !ok:
			f = c.increment(t.loc, carry(f))
		case next == cur:
			f++
		case f == weekday: // can't be set directly: try the next day
			f = c.increment(t.loc, day)
		default:
			c.set(f, next)
			f++
		}
	}
}

func (t *Trigger) nextValue(f field, cur int, wall time.Time) (int, bool) {
	limit := maxValue[f]
	if f == day {
		limit = daysIn(wall)
	}
	for v := cur; v <= limit; v++ {
		if t.sets[f]&(1<<v) != 0 || (f == day && t.lastDay && v == limit) {
			return v, true
		}
	}
	return 0, false
}

// carry is the field to increment when f has no further match; -1 = the year.
func carry(f field) field {
	if f == hour { // the weekday follows from the date
		return day
	}
	return f - 1
}

// clock is a wall-clock time plus which of the two passes through a repeated
// hour it belongs to (when daylight saving ends). The wall time may not exist at
// all (when it starts); instant then picks the moment after the gap.
type clock struct {
	wall   time.Time // the local time, written as if it were UTC
	second bool
}

func localClock(at time.Time, loc *time.Location) clock {
	l := at.In(loc)
	wall := time.Date(l.Year(), l.Month(), l.Day(), l.Hour(), l.Minute(), l.Second(), 0, time.UTC)
	c := clock{wall: wall}
	c.second = !c.instant(loc).Equal(at.Truncate(time.Second))
	return c
}

func (c clock) instant(loc *time.Location) time.Time {
	offset := func(utc time.Time) time.Duration {
		_, secs := utc.In(loc).Zone()
		return time.Duration(secs) * time.Second
	}
	// The offsets in force well before and well after this wall time. They differ
	// only near a transition, where the wall time is ambiguous or doesn't exist.
	before, after := offset(c.wall.Add(-24*time.Hour)), offset(c.wall.Add(24*time.Hour))
	first, second := c.wall.Add(-before), c.wall.Add(-after)
	firstOK, secondOK := offset(first) == before, offset(second) == after
	switch {
	case firstOK && secondOK && c.second:
		return second.In(loc)
	case firstOK:
		return first.In(loc)
	case secondOK:
		return second.In(loc)
	case c.second:
		return second.In(loc)
	}
	return first.In(loc) // in the gap
}

func (c clock) value(f field) int {
	switch f {
	case month:
		return int(c.wall.Month())
	case day:
		return c.wall.Day()
	case weekday:
		return (int(c.wall.Weekday()) + 6) % 7
	case hour:
		return c.wall.Hour()
	default:
		return c.wall.Minute()
	}
}

// set moves field f to v and resets the less significant ones.
func (c *clock) set(f field, v int) {
	w := c.wall
	switch f {
	case month:
		w = time.Date(w.Year(), time.Month(v), 1, 0, 0, 0, 0, time.UTC)
	case day:
		w = time.Date(w.Year(), w.Month(), v, 0, 0, 0, 0, time.UTC)
	case hour:
		w = time.Date(w.Year(), w.Month(), w.Day(), v, 0, 0, 0, time.UTC)
	case minute:
		w = time.Date(w.Year(), w.Month(), w.Day(), w.Hour(), v, 0, 0, time.UTC)
	}
	c.wall = w
}

// increment advances field f by one, carrying into more significant fields, and
// resets the less significant ones. It returns the field the search goes on with.
// The step is taken in real time, so a repeated hour is passed through twice.
func (c *clock) increment(loc *time.Location, f field) field {
	w := c.wall
	if f == minute && w.Minute() == 59 {
		f = hour
	}
	if f == hour && w.Hour() == 23 {
		f = day
	}
	if f == day && w.Day() == daysIn(w) {
		f = month
	}
	if f == month && w.Month() == time.December {
		f = -1
	}
	var next time.Time
	switch f {
	case minute:
		next = w.Truncate(time.Minute).Add(time.Minute)
	case hour:
		next = w.Truncate(time.Hour).Add(time.Hour)
	case day:
		next = time.Date(w.Year(), w.Month(), w.Day()+1, 0, 0, 0, 0, time.UTC)
	case month:
		next = time.Date(w.Year(), w.Month()+1, 1, 0, 0, 0, 0, time.UTC)
	default:
		next = time.Date(w.Year()+1, 1, 1, 0, 0, 0, 0, time.UTC)
	}
	*c = localClock(c.instant(loc).Add(next.Sub(w)), loc)
	return max(f, month)
}

func daysIn(t time.Time) int {
	return time.Date(t.Year(), t.Month()+1, 0, 0, 0, 0, 0, time.UTC).Day()
}

// Upcoming lists the next n fire times from now on.
func (t *Trigger) Upcoming(now time.Time, n int) []time.Time {
	var out []time.Time
	var prev time.Time
	for len(out) < n {
		from := now
		if !prev.IsZero() {
			from = prev.Add(time.Second)
		}
		next := t.Next(prev, from)
		if next.IsZero() {
			break
		}
		out = append(out, next)
		prev = next
	}
	return out
}
