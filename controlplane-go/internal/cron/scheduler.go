package cron

import (
	"context"
	"log/slog"
	"sync"
	"time"
)

const (
	// misfireGrace is how late a run may still start, e.g. after the machine was
	// suspended. Missed runs of one job are combined into one.
	misfireGrace = 10 * time.Minute
	// maxSleep bounds how long a change of the system clock goes unnoticed.
	maxSleep = 30 * time.Second
)

// Entry is what a job's schedule should be. An entry whose Signature didn't
// change keeps its next run time.
type Entry struct {
	Signature string
	Trigger   *Trigger
}

type scheduled struct {
	Entry
	next time.Time // zero: never again
}

// Scheduler calls a function whenever a job is due. Jobs are known by id.
type Scheduler struct {
	mu   sync.Mutex
	jobs map[int64]*scheduled
	wake chan struct{}
	now  func() time.Time
}

func NewScheduler() *Scheduler {
	return &Scheduler{jobs: map[int64]*scheduled{}, wake: make(chan struct{}, 1), now: time.Now}
}

// Sync replaces the set of scheduled jobs.
func (s *Scheduler) Sync(wanted map[int64]Entry) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id := range s.jobs {
		if _, ok := wanted[id]; !ok {
			delete(s.jobs, id)
		}
	}
	for id, e := range wanted {
		if j, ok := s.jobs[id]; ok && j.Signature == e.Signature {
			continue
		}
		s.jobs[id] = &scheduled{Entry: e, next: e.Trigger.Next(time.Time{}, s.now())}
	}
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// Next is when a job runs next; zero if it isn't scheduled.
func (s *Scheduler) Next(id int64) time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	if j, ok := s.jobs[id]; ok {
		return j.next
	}
	return time.Time{}
}

// due returns the jobs to run now and the time until the next one.
func (s *Scheduler) due() (ids []int64, sleep time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	sleep = maxSleep
	for id, j := range s.jobs {
		var last time.Time
		for !j.next.IsZero() && !j.next.After(now) {
			last = j.next
			j.next = j.Trigger.Next(last, now)
		}
		if !last.IsZero() {
			if late := now.Sub(last); late > misfireGrace {
				slog.Warn("missed a scheduled run", "job", id, "time", last, "late", late)
			} else {
				ids = append(ids, id)
			}
		}
		if !j.next.IsZero() {
			sleep = min(sleep, j.next.Sub(now))
		}
	}
	return ids, sleep
}

// Run calls fire for every due job until ctx is done.
func (s *Scheduler) Run(ctx context.Context, fire func(id int64)) {
	for {
		ids, sleep := s.due()
		for _, id := range ids {
			fire(id)
		}
		timer := time.NewTimer(sleep)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-s.wake:
			timer.Stop()
		case <-timer.C:
		}
	}
}
