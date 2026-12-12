package jobs

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"minihost/internal/core"
	"minihost/internal/coretest"
	"minihost/internal/docker"
	"minihost/internal/docker/dockertest"
	"minihost/internal/reports"
	"minihost/internal/schedule"
	"minihost/internal/store"
)

var must = coretest.Must

const jobManifest = `{"runtime":"python","app":null,"docs":[{"path":"report.qmd","render_on_deploy":true}],"jobs":[],"env":{}}`

func setup(t *testing.T) (*Service, *dockertest.Engine, *store.Project) {
	c, engine := coretest.New(t)
	engine.Run = writesReport(t)
	return New(c, &reports.Service{Core: c}), engine, coretest.Project(t, c, "sales", jobManifest)
}

// writesReport makes render containers produce report.html.
func writesReport(t *testing.T) func(*dockertest.Container) (string, int, bool) {
	return func(ct *dockertest.Container) (string, int, bool) {
		for dir, target := range ct.Spec.Mounts {
			if target == "/out" {
				must(t, os.MkdirAll(filepath.Join(dir, "report"), 0o755))
				must(t, os.WriteFile(filepath.Join(dir, "report", "report.html"), []byte("x"), 0o644))
			}
		}
		return "output\n", 0, false
	}
}

func addJob(t *testing.T, s *Service, p *store.Project, j store.Job) *store.Job {
	t.Helper()
	j.ProjectID, j.Memory, j.Enabled = p.ID, "1g", true
	if j.Kind == "" {
		j.Kind = store.KindCommand
		j.SetCommand([]string{"python", "etl.py"})
	} else {
		j.CommandJSON = "[]"
	}
	if j.TimeoutSeconds == 0 {
		j.TimeoutSeconds = 600
	}
	must(t, store.SaveJob(s.DB, &j))
	return &j
}

func finished(t *testing.T, s *Service, runID int64) (*store.Run, string) {
	t.Helper()
	var run *store.Run
	coretest.Eventually(t, "run finishes", func() bool {
		var err error
		run, err = store.RunByID(s.DB, runID)
		must(t, err)
		return run.Finished()
	})
	return run, core.Tail(s.RunLog(runID))
}

func enqueue(t *testing.T, s *Service, jobID int64) int64 {
	t.Helper()
	id, err := s.Enqueue(jobID, "manual")
	must(t, err)
	if id == 0 {
		t.Fatal("nothing was started")
	}
	return id
}

func TestCommandRun(t *testing.T) {
	s, engine, p := setup(t)
	j := addJob(t, s, p, store.Job{Name: "etl", RenderDocsAfter: true})
	id := enqueue(t, s, j.ID)
	run, log := finished(t, s, id)
	if run.Status != store.Success || run.ExitCode == nil || *run.ExitCode != 0 || run.ContainerID != "" || run.StartedAt.IsZero() || run.FinishedAt.IsZero() {
		t.Errorf("run = %+v", run)
	}
	for _, want := range []string{"[miniHost] sales/etl run #1 image img", "[miniHost] $ python etl.py", "\noutput\n",
		"finished: success (exit code 0)", "reports re-rendered and published"} {
		if !strings.Contains(log, want) {
			t.Errorf("log misses %q:\n%s", want, log)
		}
	}
	if got := s.reports.CurrentRelease("sales"); got != "abc123def456-r1" {
		t.Errorf("release = %q", got)
	}
	if spec := engine.Started(); len(spec) != 0 {
		t.Errorf("containers left: %v", spec)
	}
}

func TestFailuresAndTimeouts(t *testing.T) {
	s, engine, p := setup(t)
	engine.Run = func(*dockertest.Container) (string, int, bool) { return "oops", 2, false }
	j := addJob(t, s, p, store.Job{Name: "etl", RenderDocsAfter: true})
	if run, _ := finished(t, s, enqueue(t, s, j.ID)); run.Status != store.Failed || *run.ExitCode != 2 {
		t.Errorf("run = %+v", run)
	}
	engine.Run = func(*dockertest.Container) (string, int, bool) { return "", 0, true }
	slow := addJob(t, s, p, store.Job{Name: "slow", TimeoutSeconds: 1})
	report := addJob(t, s, p, store.Job{Name: "report:report", Kind: store.KindReport, DocPath: "report.qmd", TimeoutSeconds: 1})
	a, b := enqueue(t, s, slow.ID), enqueue(t, s, report.ID)
	if run, log := finished(t, s, a); run.Status != store.TimedOut || !strings.Contains(log, "exceeded timeout") {
		t.Errorf("run = %+v\n%s", run, log)
	}
	if run, _ := finished(t, s, b); run.Status != store.TimedOut || run.Error != "rendering failed (timed out)" {
		t.Errorf("run = %+v", run)
	}
	gone := addJob(t, s, p, store.Job{Name: "report:old", Kind: store.KindReport, DocPath: "old.qmd"})
	if run, _ := finished(t, s, enqueue(t, s, gone.ID)); run.Status != store.Failed || !strings.Contains(string(run.Error), "not in the live version") {
		t.Errorf("run = %+v", run)
	}
}

func TestReportRun(t *testing.T) {
	s, _, p := setup(t)
	j := addJob(t, s, p, store.Job{Name: "report:report", Kind: store.KindReport, DocPath: "report.qmd"})
	run, log := finished(t, s, enqueue(t, s, j.ID))
	if run.Status != store.Success || run.ExitCode != nil || !strings.Contains(log, "published") {
		t.Errorf("run = %+v\n%s", run, log)
	}
	if v := s.reports.Versions("sales", (&store.Deployment{ManifestJSON: jobManifest}).Manifest().Docs[0]); len(v) != 1 || v[0].RunID != run.ID {
		t.Errorf("versions = %+v", v)
	}
}

func TestNoOverlapAndCancel(t *testing.T) {
	s, engine, p := setup(t)
	engine.Run = func(*dockertest.Container) (string, int, bool) { return "", 0, true }
	j := addJob(t, s, p, store.Job{Name: "etl"})
	id := enqueue(t, s, j.ID)
	if second, err := s.Enqueue(j.ID, "schedule"); err != nil || second != 0 {
		t.Errorf("second run: %d, %v", second, err)
	}
	coretest.Eventually(t, "container starts", func() bool {
		run, err := store.RunByID(s.DB, id)
		must(t, err)
		return run.ContainerID != ""
	})
	must(t, s.Cancel(context.Background(), id))
	if run, _ := finished(t, s, id); run.Status != store.Failed || *run.ExitCode != 137 {
		t.Errorf("run = %+v", run)
	}
	must(t, s.Cancel(context.Background(), id)) // too late, no harm
	undeployed := coretest.Project(t, s.Core, "new", "")
	if id, err := s.Enqueue(addJob(t, s, undeployed, store.Job{Name: "x"}).ID, "manual"); err != nil || id != 0 {
		t.Errorf("run without a deployment: %d, %v", id, err)
	}
}

func TestOldRunsArePruned(t *testing.T) {
	s, _, p := setup(t)
	s.Cfg.KeepRunsPerJob = 2
	j := addJob(t, s, p, store.Job{Name: "etl"})
	for range 4 {
		finished(t, s, enqueue(t, s, j.ID))
	}
	coretest.Eventually(t, "runs are pruned", func() bool {
		logs, _ := filepath.Glob(filepath.Join(s.Cfg.LogsDir(), "runs", "*"))
		runs, err := store.Runs(s.DB, j.ID, 10)
		must(t, err)
		return len(runs) == 2 && runs[0].ID == 4 && len(logs) == 2
	})
}

func TestReconcile(t *testing.T) {
	s, engine, p := setup(t)
	add := func(name, status string) int64 {
		r := &store.Run{JobID: addJob(t, s, p, store.Job{Name: name}).ID, Trigger: "schedule", Status: status, StartedAt: store.Now()}
		must(t, store.InsertRun(s.DB, r))
		must(t, store.StartRun(s.DB, r.ID, store.Now()))
		if status == store.Queued {
			_, err := s.DB.Exec("UPDATE runs SET status = 'queued' WHERE id = ?", r.ID)
			must(t, err)
		}
		return r.ID
	}
	job := func(id int64, running bool) *dockertest.Container {
		return engine.Add(docker.Spec{Project: "sales", Kind: docker.KindJob, Labels: map[string]string{docker.LabelRunID: strconv.FormatInt(id, 10)}}, running)
	}
	running, ended, lost, queued := add("a", store.Running), add("b", store.Running), add("c", store.Running), add("d", store.Queued)
	overdue := add("e", store.Running)
	must(t, store.StartRun(s.DB, overdue, store.Time{Time: time.Now().Add(-time.Hour)}))
	ct := job(running, true)
	job(ended, false)
	job(overdue, true)
	job(999, true)                                                           // its run was deleted
	engine.Add(docker.Spec{Project: "sales", Kind: docker.KindRender}, true) // can't be resumed

	must(t, s.Reconcile(context.Background()))
	for _, id := range []int64{lost, queued} {
		if run, _ := finished(t, s, id); run.Status != store.Failed || run.Error != Interrupted {
			t.Errorf("run %d = %+v", id, run)
		}
	}
	if run, log := finished(t, s, ended); run.Status != store.Success || !strings.Contains(log, "re-attached") {
		t.Errorf("run = %+v\n%s", run, log)
	}
	if run, _ := finished(t, s, overdue); run.Status != store.TimedOut {
		t.Errorf("overdue run = %+v", run)
	}
	engine.Exit(ct, 5)
	if run, log := finished(t, s, running); run.Status != store.Failed || *run.ExitCode != 5 || !strings.Contains(log, "re-attached") {
		t.Errorf("run = %+v\n%s", run, log)
	}
	coretest.Eventually(t, "containers are gone", func() bool { return len(engine.Started()) == 0 })
}

func TestSchedules(t *testing.T) {
	s, _, p := setup(t)
	form := schedule.Form{Frequency: "weekly", Start: "2026-10-12", Hour: "5", Minute: "45", Timezone: "UTC", Weekdays: []string{"1", "3"}}
	spec, err := schedule.Parse(form)
	must(t, err)
	etl := addJob(t, s, p, store.Job{Name: "etl", Schedule: "0 2 * * *"})
	manual := addJob(t, s, p, store.Job{Name: "manual"})
	broken := addJob(t, s, p, store.Job{Name: "broken", Schedule: "0 2 * * *", ScheduleSpec: `{"frequency": 1}`})
	report := addJob(t, s, p, store.Job{Name: "report:report", Kind: store.KindReport, DocPath: "report.qmd", ScheduleSpec: store.Text(spec.JSON())})
	removed := addJob(t, s, p, store.Job{Name: "report:old", Kind: store.KindReport, DocPath: "old.qmd", ScheduleSpec: store.Text(spec.JSON())})
	at := func(id int64) string {
		s.SyncSchedules()
		next := s.NextRun(id)
		if next.IsZero() {
			return ""
		}
		return next.In(s.Cfg.Location()).Format("15:04")
	}
	for id, want := range map[int64]string{etl.ID: "02:00", manual.ID: "", broken.ID: "", report.ID: "05:45", removed.ID: ""} {
		if got := at(id); got != want {
			t.Errorf("job %d: next run at %q, want %q", id, got, want)
		}
	}
	must(t, store.SetSchedule(s.DB, etl.ID, store.Text(spec.JSON())))
	if got := at(etl.ID); got != "05:45" {
		t.Errorf("with a UI schedule: %s", got)
	}
	must(t, store.SetSchedule(s.DB, etl.ID, ""))
	if got := at(etl.ID); got != "02:00" {
		t.Errorf("back to the cron line: %s", got)
	}
	must(t, store.ToggleJob(s.DB, etl.ID))
	if got := at(etl.ID); got != "" {
		t.Errorf("paused: %s", got)
	}
}
