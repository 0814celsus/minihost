package cron

import (
	"context"
	"slices"
	"testing"
	"time"
)

func entry(t *testing.T, expr string) Entry {
	t.Helper()
	trig, err := Parse(expr, time.UTC)
	if err != nil {
		t.Fatal(err)
	}
	return Entry{Signature: expr, Trigger: trig}
}

func TestScheduler(t *testing.T) {
	now := time.Date(2026, 10, 8, 12, 0, 30, 0, time.UTC)
	s := NewScheduler()
	s.now = func() time.Time { return now }
	at := func(clock string) time.Time {
		d, _ := time.Parse("15:04:05", clock)
		return time.Date(2026, 10, 8, d.Hour(), d.Minute(), d.Second(), 0, time.UTC)
	}
	s.Sync(map[int64]Entry{1: entry(t, "*/10 * * * *"), 2: entry(t, "0 15 * * *")})
	if !s.Next(1).Equal(at("12:10:00")) || !s.Next(2).Equal(at("15:00:00")) || !s.Next(3).IsZero() {
		t.Fatalf("next runs: %v, %v, %v", s.Next(1), s.Next(2), s.Next(3))
	}
	if ids, sleep := s.due(); len(ids) != 0 || sleep != maxSleep {
		t.Errorf("due = %v, %v", ids, sleep)
	}
	now = at("12:09:50")
	if _, sleep := s.due(); sleep != 10*time.Second {
		t.Errorf("sleep = %v", sleep)
	}
	now = at("12:10:00")
	if ids, _ := s.due(); !slices.Equal(ids, []int64{1}) {
		t.Errorf("due = %v", ids)
	}
	if ids, _ := s.due(); len(ids) != 0 {
		t.Error("ran twice for the same minute")
	}
	// several missed runs become one
	now = at("12:45:00")
	if ids, _ := s.due(); !slices.Equal(ids, []int64{1}) || !s.Next(1).Equal(at("12:50:00")) {
		t.Errorf("after a gap: due = %v, next %v", ids, s.Next(1))
	}
	// more than ten minutes late: skipped
	now = at("15:11:00")
	if ids, _ := s.due(); !slices.Equal(ids, []int64{1}) || s.Next(2).Day() != 9 {
		t.Errorf("after a long gap: due = %v, next %v", ids, s.Next(2))
	}
	// an unchanged entry keeps its next run, a changed one gets a new one
	now = at("15:20:00")
	s.Sync(map[int64]Entry{1: entry(t, "*/10 * * * *"), 2: entry(t, "0 16 * * *")})
	if !s.Next(1).Equal(at("15:20:00")) || !s.Next(2).Equal(at("16:00:00")) {
		t.Errorf("after sync: %v, %v", s.Next(1), s.Next(2))
	}
	s.Sync(nil)
	if !s.Next(1).IsZero() {
		t.Error("removed job is still scheduled")
	}
}

func TestSchedulerRun(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := NewScheduler()
	start := time.Now()
	s.now = func() time.Time { // starts 200 ms before a full minute
		return time.Date(2026, 1, 1, 0, 0, 59, 800_000_000, time.UTC).Add(time.Since(start))
	}
	fired := make(chan int64, 1)
	go s.Run(ctx, func(id int64) { fired <- id })
	s.Sync(map[int64]Entry{7: entry(t, "* * * * *")})
	select {
	case id := <-fired:
		if id != 7 {
			t.Errorf("fired %d", id)
		}
	case <-time.After(5 * time.Second):
		t.Error("never fired")
	}
}
