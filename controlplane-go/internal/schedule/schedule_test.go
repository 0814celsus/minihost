package schedule

import (
	"encoding/json"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// testdata/schedules.json was written by the Python control plane.
func TestMatchesPython(t *testing.T) {
	raw, err := os.ReadFile("../../testdata/schedules.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		Form struct {
			Frequency, Start, Hour, Minute, Timezone string
			MonthDay                                 string `json:"month_day"`
			Weekdays                                 []string
		}
		JSON     string `json:"json"`
		Describe string
		Warning  *string
		Now      int64
		Runs     []string
	}
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		f := c.Form
		s, err := Parse(Form{Frequency: f.Frequency, Start: f.Start, Hour: f.Hour, Minute: f.Minute,
			Timezone: f.Timezone, MonthDay: f.MonthDay, Weekdays: f.Weekdays})
		if err != nil {
			t.Errorf("%+v: %v", f, err)
			continue
		}
		stored, err := FromJSON(c.JSON)
		if err != nil || !reflect.DeepEqual(s, stored) {
			t.Errorf("%s: stored %+v, parsed %+v (%v)", c.JSON, stored, s, err)
		}
		if got := s.Describe(); got != c.Describe {
			t.Errorf("Describe = %q, want %q", got, c.Describe)
		}
		if want := c.Warning; (want == nil) != (s.Warning() == "") || want != nil && *want != s.Warning() {
			t.Errorf("Warning = %q, want %v", s.Warning(), want)
		}
		var runs []string
		for _, r := range s.NextRuns(6, time.Unix(c.Now, 0)) {
			runs = append(runs, r.Format("2006-01-02T15:04:05-07:00"))
		}
		// Python's preview got stuck on the day daylight saving ends and listed the
		// same run over and over.
		stuck := len(slices.Compact(slices.Clone(c.Runs))) < len(c.Runs)
		if !stuck && !slices.Equal(runs, c.Runs) {
			t.Errorf("%s: runs %v, want %v", c.JSON, runs, c.Runs)
		}
	}
}

func TestStoredFormHasAllKeys(t *testing.T) {
	s, err := Parse(Form{Frequency: Monthly, Start: "2026-01-01", Hour: "6", MonthDay: "last"})
	if err != nil {
		t.Fatal(err)
	}
	want := `{"frequency":"monthly","start":"2026-01-01","hour":6,"minute":0,"weekdays":[],"month_day":"last","timezone":"UTC"}`
	if got := s.JSON(); got != want {
		t.Errorf("JSON = %s", got)
	}
}

func TestInvalidForms(t *testing.T) {
	ok := Form{Frequency: Daily, Start: "2026-10-12", Hour: "6", Minute: "30", Timezone: "Europe/Vienna"}
	for _, c := range []struct {
		change func(*Form)
		msg    string
	}{
		{func(f *Form) { f.Frequency = "yearly" }, "daily, weekly or monthly"},
		{func(f *Form) { f.Start = "" }, "start date"},
		{func(f *Form) { f.Start = "1999-01-01" }, "between 2000 and 2100"},
		{func(f *Form) { f.Hour = "" }, "Pick a time"},
		{func(f *Form) { f.Hour = "24" }, "valid time"},
		{func(f *Form) { f.Minute = "10" }, "valid time"},
		{func(f *Form) { f.Timezone = "Mars/Base" }, "Unknown timezone"},
		{func(f *Form) { f.Timezone = "../etc/passwd" }, "Unknown timezone"},
		{func(f *Form) { f.Frequency = Weekly }, "weekday"},
		{func(f *Form) { f.Frequency = Weekly; f.Weekdays = []string{"7"} }, "weekday"},
		{func(f *Form) { f.Frequency = Monthly; f.MonthDay = "32" }, "day of the month"},
	} {
		f := ok
		c.change(&f)
		if _, err := Parse(f); err == nil || !strings.Contains(err.Error(), c.msg) {
			t.Errorf("%+v: %v, want %q", f, err, c.msg)
		}
	}
}

func TestTimezonesLoad(t *testing.T) {
	zones := Timezones()
	if !slices.Contains(zones, "Europe/Vienna") || zones[len(zones)-1] != "UTC" {
		t.Error("timezone list is incomplete")
	}
	for _, z := range zones {
		if _, err := time.LoadLocation(z); err != nil {
			t.Error(err)
		}
	}
}
