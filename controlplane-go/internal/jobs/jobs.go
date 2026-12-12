// Package jobs runs jobs and report renders, on schedule and on demand.
package jobs

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"

	"minihost/internal/core"
	"minihost/internal/cron"
	"minihost/internal/docker"
	"minihost/internal/manifest"
	"minihost/internal/reports"
	"minihost/internal/store"
)

// Interrupted is the error of runs and deployments a restart put an end to.
const Interrupted = "interrupted by a control-plane restart"

// Service runs jobs. A job never overlaps with itself.
type Service struct {
	*core.Core
	reports   *reports.Service
	pool      *core.Pool
	Scheduler *cron.Scheduler
}

func New(c *core.Core, r *reports.Service) *Service {
	return &Service{Core: c, reports: r, pool: core.NewPool("job", c.Cfg.MaxConcurrentJobs), Scheduler: cron.NewScheduler()}
}

// ---- schedules -------------------------------------------------------------------------

// RunScheduler starts jobs when they are due, until ctx is done.
func (s *Service) RunScheduler(ctx context.Context) {
	s.SyncSchedules()
	s.Scheduler.Run(ctx, func(id int64) {
		core.Protect("schedule", func() {
			if _, err := s.Enqueue(id, "schedule"); err != nil {
				slog.Error("starting a scheduled run", "job", id, "error", err)
			}
		})
	})
}

// SyncSchedules makes the scheduler match the enabled jobs of deployed projects.
// Call it after changing jobs.
func (s *Service) SyncSchedules() {
	jobs, err := store.SchedulableJobs(s.DB)
	if err != nil {
		slog.Error("reading the schedules", "error", err)
		return
	}
	wanted := map[int64]cron.Entry{}
	for _, j := range jobs {
		entry, err := s.entry(&j)
		if err != nil {
			slog.Error("a job's schedule can't be used", "job", j.ID, "name", j.Name, "error", err)
		} else if entry != nil {
			wanted[j.ID] = *entry
		}
	}
	s.Scheduler.Sync(wanted)
}

func (s *Service) entry(j *store.Job) (*cron.Entry, error) {
	if j.IsReport() {
		if j.ScheduleSpec == "" {
			return nil, nil
		}
		m, err := s.manifest(j)
		if err != nil || m.Doc(string(j.DocPath)) == nil {
			return nil, err // report removed from platform.toml: its schedule waits
		}
	}
	switch {
	case j.ScheduleSpec != "": // the calendar schedule from the UI wins over the cron line
		spec := j.Spec()
		if spec == nil {
			return nil, errors.New("damaged calendar schedule")
		}
		t, err := spec.Trigger()
		return &cron.Entry{Signature: "spec:" + string(j.ScheduleSpec), Trigger: t}, err
	case j.Schedule != "":
		t, err := cron.Parse(string(j.Schedule), s.Cfg.Location())
		return &cron.Entry{Signature: "cron:" + string(j.Schedule), Trigger: t}, err
	}
	return nil, nil
}

// manifest is the one of the job's live deployment.
func (s *Service) manifest(j *store.Job) (*manifest.Manifest, error) {
	p, err := store.ProjectByID(s.DB, j.ProjectID)
	if err != nil || p == nil {
		return nil, err
	}
	d, err := store.Current(s.DB, p)
	return d.Manifest(), err
}

// NextRun is when the job runs next; zero if it isn't scheduled.
func (s *Service) NextRun(jobID int64) time.Time { return s.Scheduler.Next(jobID) }

// ---- runs --------------------------------------------------------------------------------

// Enqueue queues a run unless one of the same job is queued or running. It
// returns 0 if there was nothing to do or no live deployment to do it with.
func (s *Service) Enqueue(jobID int64, trigger string) (int64, error) {
	var runID int64
	err := s.DB.Tx(func(tx *sqlx.Tx) error {
		j, err := store.JobByID(tx, jobID)
		if err != nil || j == nil {
			return err
		}
		p, err := store.ProjectByID(tx, j.ProjectID)
		if err != nil || p == nil || p.CurrentDeploymentID == 0 {
			return err
		}
		busy, err := store.ActiveRun(tx, jobID)
		if err != nil {
			return err
		}
		if busy != nil {
			slog.Info("previous run still active, skipping", "project", p.Name, "job", j.Name, "run", busy.ID)
			return nil
		}
		run := &store.Run{JobID: jobID, Trigger: trigger, Status: store.Queued}
		if err := store.InsertRun(tx, run); err != nil {
			return err
		}
		runID = run.ID
		return store.SetRunLog(tx, runID, s.RunLog(runID))
	})
	if err != nil || runID == 0 {
		return 0, err
	}
	core.RemoveLog(s.RunLog(runID)) // SQLite reuses the ids of deleted runs
	s.pool.Submit(func() { s.execute(runID, "") })
	return runID, nil
}

// task is everything a run needs, read once when it starts.
type task struct {
	runID     int64
	job       *store.Job
	project   string
	image     string
	sha       string
	manifest  *manifest.Manifest
	env       map[string]string
	trigger   string
	startedAt time.Time
	log       string
}

func (t *task) timeout() time.Duration { return time.Duration(t.job.TimeoutSeconds) * time.Second }

func (t *task) releaseID() string { return fmt.Sprintf("%s-r%d", t.sha[:min(12, len(t.sha))], t.runID) }

func (s *Service) load(runID int64) (*task, error) {
	run, err := store.RunByID(s.DB, runID)
	if err != nil || run == nil {
		return nil, err
	}
	t := &task{runID: runID, trigger: run.Trigger, startedAt: run.StartedAt.Time, log: s.RunLog(runID)}
	if t.job, err = store.JobByID(s.DB, run.JobID); err != nil || t.job == nil {
		return nil, err
	}
	p, err := store.ProjectByID(s.DB, t.job.ProjectID)
	if err != nil || p == nil {
		return nil, err
	}
	t.project = p.Name
	d, err := store.Current(s.DB, p)
	if err != nil {
		return t, err
	}
	if t.manifest = d.Manifest(); t.manifest == nil {
		return t, errors.New("project has no active deployment")
	}
	t.image, t.sha = string(d.ImageTag), string(d.CommitSHA)
	t.env, err = s.ProjectEnv(p.ID, t.manifest)
	return t, err
}

// outcome is how a run ended.
type outcome struct {
	status   string
	exitCode *int
	err      error
}

func failed(err error) outcome { return outcome{status: store.Failed, err: err} }

// execute does a run. container is the one to re-attach to after a restart, ""
// to start a new one.
func (s *Service) execute(runID int64, container string) {
	ctx := context.Background()
	t, err := s.load(runID)
	if t == nil {
		if err != nil {
			slog.Error("loading a run", "run", runID, "error", err)
		}
		return
	}
	var result outcome
	switch {
	case err != nil:
		result = failed(err)
		core.Logf(t.log, "error: %v", err)
	default:
		if container == "" {
			t.startedAt = time.Now()
			if err := store.StartRun(s.DB, runID, store.Now()); err != nil {
				slog.Error("saving a run", "run", runID, "error", err)
			}
		}
		if t.job.IsReport() {
			result = s.render(ctx, t)
		} else {
			result = s.command(ctx, t, container)
		}
	}
	s.finish(t, result)
}

// command runs a [[jobs]] entry.
func (s *Service) command(ctx context.Context, t *task, container string) outcome {
	result, err := s.runContainer(ctx, t, container)
	if err != nil {
		slog.Error("run failed", "run", t.runID, "error", err)
		core.Logf(t.log, "error: %v", err)
		return failed(err)
	}
	out := outcome{status: store.Success, exitCode: result.ExitCode}
	switch {
	case result.TimedOut:
		out.status = store.TimedOut
	case !result.OK():
		out.status = store.Failed
	}
	code := "unknown"
	if result.ExitCode != nil {
		code = strconv.Itoa(*result.ExitCode)
	}
	core.Logf(t.log, "finished: %s (exit code %s)", out.status, code)
	if result.OK() && t.job.RenderDocsAfter && len(t.manifest.Docs) > 0 {
		if err := s.publish(ctx, t, t.manifest.Docs, "job "+t.job.Name, 0); err != nil {
			slog.Error("rendering reports after a job", "run", t.runID, "error", err)
			core.Logf(t.log, "error: %v", err)
			return outcome{status: store.Failed, exitCode: result.ExitCode, err: err}
		}
		core.Logf(t.log, "reports re-rendered and published")
	}
	return out
}

func (s *Service) runContainer(ctx context.Context, t *task, container string) (docker.Result, error) {
	var since time.Time
	if container == "" {
		cmd := t.job.Command()
		core.Logf(t.log, "%s/%s run #%d image %s", t.project, t.job.Name, t.runID, t.image)
		core.Logf(t.log, "$ %s", strings.Join(cmd, " "))
		data, err := s.DataDir(t.project)
		if err != nil {
			return docker.Result{}, err
		}
		container, err = s.Docker.Start(ctx, docker.Spec{
			Project: t.project, Kind: docker.KindJob, Labels: map[string]string{docker.LabelRunID: strconv.FormatInt(t.runID, 10)},
			Image: t.image, Command: cmd, Env: t.env, Mounts: map[string]string{data: "/data"},
			Memory: t.job.Memory, CPUs: s.Cfg.JobCPUs,
		})
		if err != nil {
			return docker.Result{}, err
		}
		s.setContainer(t.runID, container)
	} else {
		core.Logf(t.log, "re-attached after control-plane restart")
		since = time.Now()
	}
	out, err := core.OpenLog(t.log)
	if err != nil {
		return docker.Result{}, err
	}
	defer out.Close()
	return docker.RunToEnd(ctx, s.Docker, container, out, t.startedAt.Add(t.timeout()), since)
}

func (s *Service) setContainer(runID int64, container string) {
	if err := store.SetRunContainer(s.DB, runID, store.Text(container)); err != nil {
		slog.Error("saving a run's container", "run", runID, "error", err)
	}
}

// render renders one report on its own and publishes it next to the others.
func (s *Service) render(ctx context.Context, t *task) outcome {
	doc := t.manifest.Doc(string(t.job.DocPath))
	if doc == nil {
		err := fmt.Errorf("%s is not in the live version's platform.toml", t.job.DocPath)
		core.Logf(t.log, "%v", err)
		return failed(err)
	}
	core.Logf(t.log, "%s: rendering %s (run #%d, %s) with image %s", t.project, doc.Path, t.runID, t.trigger, t.image)
	if err := s.publish(ctx, t, []manifest.Doc{*doc}, t.trigger, t.timeout()); err != nil {
		var renderErr *reports.RenderError
		if errors.As(err, &renderErr) {
			core.Logf(t.log, "%v", err)
			if renderErr.TimedOut {
				return outcome{status: store.TimedOut, err: err}
			}
			return failed(err)
		}
		slog.Error("report run failed", "run", t.runID, "error", err)
		core.Logf(t.log, "error: %v", err)
		return failed(err)
	}
	core.Logf(t.log, "published")
	return outcome{status: store.Success}
}

func (s *Service) publish(ctx context.Context, t *task, targets []manifest.Doc, trigger string, timeout time.Duration) error {
	release, err := s.reports.Render(ctx, reports.Job{
		Project: t.project, Image: t.image, Docs: t.manifest.Docs, Targets: targets, ReleaseID: t.releaseID(), Env: t.env,
		LogPath: t.log, Trigger: trigger, Commit: t.sha, RunID: t.runID, Timeout: timeout,
		OnStart: func(id string) { s.setContainer(t.runID, id) },
	})
	if err != nil {
		return err
	}
	if err := s.reports.Publish(t.project, release); err != nil {
		return err
	}
	return s.reports.PruneReleases(t.project)
}

func (s *Service) finish(t *task, result outcome) {
	var errText store.Text
	if result.err != nil {
		errText = store.Text(result.err.Error())
	}
	if err := store.FinishRun(s.DB, t.runID, result.status, result.exitCode, errText); err != nil {
		slog.Error("saving the result of a run", "run", t.runID, "error", err)
	}
	if result.status != store.Success {
		s.NotifyFailure(fmt.Sprintf("%s %s/%s %s", map[bool]string{true: "report", false: "job"}[t.job.IsReport()],
			t.project, t.job.Label(), result.status),
			fmt.Sprintf("Run #%d finished with status %s.\n\n%s", t.runID, result.status, core.TailN(t.log, 4000)))
	}
	pruned, err := store.PruneRuns(s.DB, t.job.ID, s.Cfg.KeepRunsPerJob)
	if err != nil {
		slog.Error("pruning old runs", "job", t.job.ID, "error", err)
	}
	for _, id := range pruned {
		core.RemoveLog(s.RunLog(id))
	}
}

// Cancel kills a running job's container; the goroutine that follows it records
// the result.
func (s *Service) Cancel(ctx context.Context, runID int64) error {
	run, err := store.RunByID(s.DB, runID)
	if err != nil || run == nil || run.ContainerID == "" {
		return err
	}
	if err := s.Docker.Kill(ctx, string(run.ContainerID)); err != nil {
		slog.Info("cancelling a run", "run", runID, "error", err) // it just finished
	}
	return nil
}

// Reconcile re-attaches to job containers that are still running after a restart
// and fails the runs that were lost.
func (s *Service) Reconcile(ctx context.Context) error {
	renders, err := s.Docker.List(ctx, docker.KindRender, "", false)
	if err != nil {
		return err
	}
	for _, c := range renders { // their releases are incomplete
		if err := s.Docker.Remove(ctx, c.ID); err != nil {
			return err
		}
	}
	containers, err := s.Docker.List(ctx, docker.KindJob, "", false)
	if err != nil {
		return err
	}
	attached := map[int64]bool{}
	for _, c := range containers {
		runID, _ := strconv.ParseInt(c.Labels[docker.LabelRunID], 10, 64)
		run, err := store.RunByID(s.DB, runID)
		if err != nil {
			return err
		}
		if run == nil || run.Status != store.Running {
			if err := s.Docker.Remove(ctx, c.ID); err != nil {
				return err
			}
			continue
		}
		attached[runID] = true
		s.pool.Submit(func() { s.execute(runID, c.ID) })
	}
	active, err := store.ActiveRuns(s.DB)
	if err != nil {
		return err
	}
	for _, run := range active {
		if !attached[run.ID] {
			if err := store.FinishRun(s.DB, run.ID, store.Failed, nil, Interrupted); err != nil {
				return err
			}
		}
	}
	return nil
}
