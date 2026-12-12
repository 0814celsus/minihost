// Package schedule implements the calendar-style schedules set in the UI: a
// start date and time, then daily, weekly (chosen weekdays) or monthly (a day of
// the month), in a chosen timezone. A Spec is stored as JSON on the job.
package schedule

import (
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"minihost/internal/cron"
)

const (
	Daily   = "daily"
	Weekly  = "weekly"
	Monthly = "monthly"
)

var (
	WeekdayNames = []string{"Monday", "Tuesday", "Wednesday", "Thursday", "Friday", "Saturday", "Sunday"}
	Minutes      = []int{0, 15, 30, 45}

	//go:embed timezones.txt
	timezones string
)

// MonthDay is a day of the month (1..31), LastDay, or 0 when not monthly.
type MonthDay int

const LastDay MonthDay = -1

func (d MonthDay) MarshalJSON() ([]byte, error) {
	switch d {
	case 0:
		return []byte("null"), nil
	case LastDay:
		return []byte(`"last"`), nil
	}
	return json.Marshal(int(d))
}

func (d *MonthDay) UnmarshalJSON(b []byte) error {
	switch string(b) {
	case "null":
		*d = 0
		return nil
	case `"last"`:
		*d = LastDay
		return nil
	}
	return json.Unmarshal(b, (*int)(d))
}

// Spec is one calendar schedule.
type Spec struct {
	Frequency string   `json:"frequency"`
	Start     string   `json:"start"` // ISO date of the first possible run
	Hour      int      `json:"hour"`
	Minute    int      `json:"minute"`
	Weekdays  []int    `json:"weekdays"` // 0 = Monday (weekly)
	MonthDay  MonthDay `json:"month_day"`
	Timezone  string   `json:"timezone"`
}

// Default is what the schedule form starts with.
func Default(timezone string, loc *time.Location) *Spec {
	return &Spec{Frequency: Daily, Start: time.Now().In(loc).Format(time.DateOnly), Hour: 6,
		Weekdays: []int{}, Timezone: timezone}
}

func (s *Spec) JSON() string {
	if s.Weekdays == nil {
		s.Weekdays = []int{}
	}
	b, _ := json.Marshal(s) // plain fields: can't fail
	return string(b)
}

func FromJSON(raw string) (*Spec, error) {
	var s Spec
	if err := json.Unmarshal([]byte(raw), &s); err != nil {
		return nil, fmt.Errorf("stored schedule: %w", err)
	}
	return &s, nil
}

// Timezones lists the timezones offered in the form.
func Timezones() []string { return strings.Fields(timezones) }

// Form is the raw input of the schedule picker.
type Form struct {
	Frequency, Start, Hour, Minute, Timezone, MonthDay string
	Weekdays                                           []string
}

// Parse validates picker values into a spec. Its errors are meant for the user.
func Parse(f Form) (*Spec, error) {
	if !slices.Contains([]string{Daily, Weekly, Monthly}, f.Frequency) {
		return nil, errors.New("Choose daily, weekly or monthly.")
	}
	start, err := time.Parse(time.DateOnly, f.Start)
	if err != nil {
		return nil, errors.New("Pick a start date.")
	}
	if start.Year() < 2000 || start.Year() > 2100 {
		return nil, errors.New("Pick a start date between 2000 and 2100.")
	}
	if f.Minute == "" {
		f.Minute = "0"
	}
	hour, err1 := strconv.Atoi(f.Hour)
	minute, err2 := strconv.Atoi(f.Minute)
	if err1 != nil || err2 != nil {
		return nil, errors.New("Pick a time.")
	}
	if hour < 0 || hour > 23 || !slices.Contains(Minutes, minute) {
		return nil, errors.New("Pick a valid time.")
	}
	if f.Timezone == "" {
		f.Timezone = "UTC"
	}
	if _, err := time.LoadLocation(f.Timezone); err != nil || f.Timezone == "Local" {
		return nil, fmt.Errorf("Unknown timezone '%s'.", f.Timezone)
	}
	s := &Spec{Frequency: f.Frequency, Start: start.Format(time.DateOnly), Hour: hour, Minute: minute,
		Weekdays: []int{}, Timezone: f.Timezone}
	switch f.Frequency {
	case Weekly:
		for _, raw := range f.Weekdays {
			d, err := strconv.Atoi(raw)
			if err != nil || d < 0 || d > 6 {
				return nil, errors.New("Pick at least one weekday.")
			}
			s.Weekdays = append(s.Weekdays, d)
		}
		slices.Sort(s.Weekdays)
		s.Weekdays = slices.Compact(s.Weekdays)
		if len(s.Weekdays) == 0 {
			return nil, errors.New("Pick at least one weekday.")
		}
	case Monthly:
		if f.MonthDay == "last" {
			s.MonthDay = LastDay
		} else if d, err := strconv.Atoi(f.MonthDay); err == nil && d >= 1 && d <= 31 {
			s.MonthDay = MonthDay(d)
		} else {
			return nil, errors.New("Pick a day of the month.")
		}
	}
	return s, nil
}

// Trigger turns the spec into a cron trigger that starts on the start day.
func (s *Spec) Trigger() (*cron.Trigger, error) {
	loc, err := time.LoadLocation(s.Timezone)
	if err != nil {
		return nil, err
	}
	start, err := time.ParseInLocation(time.DateOnly, s.Start, loc)
	if err != nil {
		return nil, err
	}
	var days, weekdays string
	switch s.Frequency {
	case Weekly:
		parts := make([]string, len(s.Weekdays))
		for i, d := range s.Weekdays {
			parts[i] = strconv.Itoa(d)
		}
		weekdays = strings.Join(parts, ",")
	case Monthly:
		days = "last"
		if s.MonthDay != LastDay {
			days = strconv.Itoa(int(s.MonthDay))
		}
	}
	return cron.Calendar(s.Hour, s.Minute, days, weekdays, start, loc)
}

// NextRuns previews the next n runs.
func (s *Spec) NextRuns(n int, now time.Time) []time.Time {
	t, err := s.Trigger()
	if err != nil {
		return nil
	}
	return t.Upcoming(now, n)
}

func ordinal(n int) string {
	suffix := "th"
	if n%100 < 11 || n%100 > 13 {
		switch n % 10 {
		case 1:
			suffix = "st"
		case 2:
			suffix = "nd"
		case 3:
			suffix = "rd"
		}
	}
	return strconv.Itoa(n) + suffix
}

// Describe says in words when the schedule runs.
func (s *Spec) Describe() string {
	var when string
	switch s.Frequency {
	case Daily:
		when = "Every day"
	case Weekly:
		names := make([]string, len(s.Weekdays))
		for i, d := range s.Weekdays {
			names[i] = WeekdayNames[d]
		}
		if n := len(names); n > 1 {
			when = "Every " + strings.Join(names[:n-1], ", ") + " and " + names[n-1]
		} else {
			when = "Every " + strings.Join(names, "")
		}
	default:
		when = "Monthly on the last day"
		if s.MonthDay != LastDay {
			when = "Monthly on the " + ordinal(int(s.MonthDay))
		}
	}
	start := s.Start
	if d, err := time.Parse(time.DateOnly, s.Start); err == nil {
		start = d.Format("2 Jan 2006")
	}
	return fmt.Sprintf("%s at %02d:%02d (%s), starting %s", when, s.Hour, s.Minute, s.Timezone, start)
}

// Warning points out months that will be skipped; "" if there is nothing to say.
func (s *Spec) Warning() string {
	if s.Frequency == Monthly && s.MonthDay > 28 {
		return fmt.Sprintf("Months without a %s are skipped. Choose \"last day\" to run at the end of every month.",
			ordinal(int(s.MonthDay)))
	}
	return ""
}

// HasWeekday reports whether day d (0 = Monday) is selected.
func (s *Spec) HasWeekday(d int) bool { return slices.Contains(s.Weekdays, d) }

// OnMonthDay reports whether day d (-1 = the last one) is selected.
func (s *Spec) OnMonthDay(d int) bool { return s.Frequency == Monthly && int(s.MonthDay) == d }
