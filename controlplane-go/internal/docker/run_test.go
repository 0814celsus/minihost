package docker_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"minihost/internal/docker"
	"minihost/internal/docker/dockertest"
)

func TestRunToEnd(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct {
		run      func(*dockertest.Container) (string, int, bool)
		timeout  time.Duration
		ok       bool
		code     int
		timedOut bool
		log      string
	}{
		"success": {func(*dockertest.Container) (string, int, bool) { return "hi\n", 0, false }, time.Minute, true, 0, false, "hi\n"},
		"failure": {func(*dockertest.Container) (string, int, bool) { return "", 3, false }, time.Minute, false, 3, false, ""},
		"timeout": {func(*dockertest.Container) (string, int, bool) { return "", 0, true }, 20 * time.Millisecond, false, 137, true, "exceeded timeout"},
		"overdue": {func(*dockertest.Container) (string, int, bool) { return "", 0, true }, -time.Hour, false, 137, true, "exceeded timeout"},
	} {
		t.Run(name, func(t *testing.T) {
			e := dockertest.New()
			e.Run = tc.run
			id, err := e.Start(ctx, docker.Spec{Kind: docker.KindJob})
			if err != nil {
				t.Fatal(err)
			}
			var log strings.Builder
			res, err := docker.RunToEnd(ctx, e, id, &log, time.Now().Add(tc.timeout), time.Time{})
			if err != nil || res.OK() != tc.ok || res.ExitCode == nil || *res.ExitCode != tc.code || res.TimedOut != tc.timedOut {
				t.Errorf("result = %+v, %v", res, err)
			}
			if !strings.Contains(log.String(), tc.log) {
				t.Errorf("log = %q", log.String())
			}
			if list, _ := e.List(ctx, docker.KindJob, "", false); len(list) != 0 {
				t.Error("container wasn't removed")
			}
		})
	}
	t.Run("disappeared", func(t *testing.T) {
		res, err := docker.RunToEnd(ctx, dockertest.New(), "gone", &strings.Builder{}, time.Now().Add(time.Minute), time.Time{})
		if err != nil || res.ExitCode != nil || res.OK() {
			t.Errorf("result = %+v, %v", res, err)
		}
	})
}
