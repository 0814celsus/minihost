package cron

import (
	"encoding/json"
	"os"
	"testing"
	"time"
)

// testdata/cron.json holds fire times computed by APScheduler 3.11.
func TestMatchesAPScheduler(t *testing.T) {
	raw, err := os.ReadFile("../../testdata/cron.json")
	if err != nil {
		t.Fatal(err)
	}
	var golden struct {
		Cases []struct {
			Expr  string  `json:"expr"`
			TZ    string  `json:"tz"`
			NowUS int64   `json:"now_us"`
			Runs  []int64 `json:"runs"`
		} `json:"cases"`
		Valid map[string]bool `json:"valid"`
	}
	if err := json.Unmarshal(raw, &golden); err != nil {
		t.Fatal(err)
	}
	for _, c := range golden.Cases {
		loc, err := time.LoadLocation(c.TZ)
		if err != nil {
			t.Fatal(err)
		}
		trig, err := Parse(c.Expr, loc)
		if err != nil {
			t.Errorf("Parse(%q): %v", c.Expr, err)
			continue
		}
		now := time.UnixMicro(c.NowUS).In(loc)
		got := trig.Upcoming(now, 12)
		if len(got) != len(c.Runs) {
			t.Errorf("%q in %s from %s: %d runs, want %d", c.Expr, c.TZ, now, len(got), len(c.Runs))
			continue
		}
		for i := range got {
			if got[i].Unix() != c.Runs[i] {
				t.Errorf("%q in %s from %s: run %d is %s, want %s", c.Expr, c.TZ, now, i, got[i], time.Unix(c.Runs[i], 0).In(loc))
				break
			}
		}
	}
	for expr, want := range golden.Valid {
		if _, err := Parse(expr, time.UTC); (err == nil) != want {
			t.Errorf("Parse(%q): %v, want valid = %v", expr, err, want)
		}
	}
}

// APScheduler ignored the "/2" without a word; an error is more useful.
func TestRejectsStepOnNames(t *testing.T) {
	if _, err := Parse("* * * * mon-sun/2", time.UTC); err == nil {
		t.Error("accepted a step on a weekday range")
	}
}

func TestNumericWeekdaysCountFromMonday(t *testing.T) {
	trig, err := Parse("0 5 * * 0", time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	if next := trig.Next(time.Time{}, time.Date(2026, 10, 8, 0, 0, 0, 0, time.UTC)); next.Weekday() != time.Monday {
		t.Errorf("weekday 0 fired on %s", next.Weekday())
	}
}
