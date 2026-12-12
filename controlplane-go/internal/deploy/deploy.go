// Package deploy is the deployment pipeline: clone -> validate manifest -> build
// image -> render docs -> activate.
//
// A deployment only becomes the project's current one if every step succeeds, so a
// broken commit never replaces a working version. Rollback re-activates an older
// successful deployment whose image still exists.
package deploy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"time"

	"github.com/jmoiron/sqlx"

	"minihost/internal/apps"
	"minihost/internal/core"
	"minihost/internal/docker"
	"minihost/internal/jobs"
	"minihost/internal/manifest"
	"minihost/internal/reports"
	"minihost/internal/store"
	"minihost/internal/units"
)

// ErrImageGone means a deployment can't be rolled back to.
var ErrImageGone = errors.New("That deployment's image is no longer available; deploy again instead.")

// BuildFunc builds an image from a checked-out repository.
type BuildFunc func(ctx context.Context, project, repo, dockerfile, tag, log string) error

// Service deploys projects, one deployment per project at a time.
type Service struct {
	*core.Core
	apps    *apps.Service
	jobs    *jobs.Service
	reports *reports.Service
	pool    *core.Pool
	locks   core.Locks // one per project
	Build   BuildFunc  // replaced in tests
}

func New(c *core.Core, a *apps.Service, j *jobs.Service, r *reports.Service) *Service {
	return &Service{Core: c, apps: a, jobs: j, reports: r, pool: core.NewPool("deploy", c.Cfg.MaxConcurrentBuilds), Build: build}
}

func projectLock(id int64) string { return strconv.FormatInt(id, 10) }

func releaseID(d *store.Deployment) string {
	sha := d.ShortSHA()
	if sha == "" {
		sha = "unknown"
	}
	return fmt.Sprintf("%s-d%d", sha, d.ID)
}

// Start queues a build of the branch head. started is false if a deployment was
// in progress already; id is that one then.
func (s *Service) Start(projectID int64, trigger string) (id int64, started bool, err error) {
	err = s.DB.Tx(func(tx *sqlx.Tx) error {
		busy, err := store.ActiveDeployment(tx, projectID)
		if err != nil {
			return err
		}
		if busy != nil {
			id = busy.ID
			return nil
		}
		d := &store.Deployment{ProjectID: projectID, Trigger: trigger, Status: store.Pending}
		if err := store.InsertDeployment(tx, d); err != nil {
			return err
		}
		id, started = d.ID, true
		d.LogPath = s.DeploymentLog(d.ID)
		return store.UpdateDeployment(tx, d)
	})
	if err != nil || !started {
		return id, false, err
	}
	core.RemoveLog(s.DeploymentLog(id)) // SQLite reuses the ids of deleted deployments
	s.pool.Submit(func() { s.run(context.Background(), id) })
	return id, true, nil
}

func (s *Service) load(id int64) (*store.Deployment, *store.Project, error) {
	d, err := store.DeploymentByID(s.DB, id)
	if err != nil {
		return nil, nil, err
	}
	if d == nil {
		return nil, nil, errors.New("the deployment was deleted")
	}
	p, err := store.ProjectByID(s.DB, d.ProjectID)
	if err == nil && p == nil {
		err = errors.New("the project was deleted")
	}
	return d, p, err
}

// run does a deployment from start to end and records the result.
func (s *Service) run(ctx context.Context, id int64) {
	d, p, err := s.load(id)
	if err != nil {
		slog.Error("loading a deployment", "deployment", id, "error", err)
		return
	}
	defer s.locks.Lock(projectLock(p.ID))()
	log := s.DeploymentLog(id)
	if err := s.deploy(ctx, d, p, log); err != nil {
		core.Logf(log, "FAILED: %v", err)
		if !expected(err) {
			slog.Error("deployment failed", "deployment", id, "project", p.Name, "error", err)
		}
		d.Status, d.Error = store.Failed, store.Text(err.Error())
		s.NotifyFailure(fmt.Sprintf("deployment of %s failed", p.Name), fmt.Sprintf("%v\n\n%s", err, core.TailN(log, 4000)))
	} else {
		d.Status = store.Success
		core.Logf(log, "deployment succeeded and is now live")
	}
	d.FinishedAt = store.Now()
	if err := store.UpdateDeployment(s.DB, d); err != nil {
		slog.Error("saving a deployment", "deployment", id, "error", err)
	}
}

// expected reports whether the project is at fault, not the platform.
func expected(err error) bool {
	var (
		gitErr      *GitError
		manifestErr *manifest.Error
		buildErr    *BuildError
		renderErr   *reports.RenderError
	)
	return errors.As(err, &gitErr) || errors.As(err, &manifestErr) || errors.As(err, &buildErr) || errors.As(err, &renderErr)
}

func (s *Service) deploy(ctx context.Context, d *store.Deployment, p *store.Project, log string) error {
	d.Status = store.Building
	if err := store.UpdateDeployment(s.DB, d); err != nil {
		return err
	}
	workdir := filepath.Join(s.Cfg.BuildsDir(), strconv.FormatInt(d.ID, 10))
	defer func() {
		if err := os.RemoveAll(workdir); err != nil {
			slog.Warn("removing a build directory", "error", err)
		}
	}()
	if err := os.MkdirAll(workdir, 0o755); err != nil {
		return err
	}
	src := filepath.Join(workdir, "src")
	core.Logf(log, "cloning %s (%s)", p.GitURL, p.Branch)
	sha, subject, err := clone(ctx, s.Core, p, src)
	if err != nil {
		return err
	}
	d.CommitSHA, d.CommitMessage = store.Text(sha), store.Text(subject)
	core.Logf(log, "commit %s: %s", d.ShortSHA(), subject)
	m, err := manifest.Load(src, s.Cfg)
	if err != nil {
		return err
	}
	raw, pretty, err := encode(m)
	if err != nil {
		return err
	}
	core.Logf(log, "platform.toml:\n%s", pretty)
	if m.App != nil && m.App.ForwardAccessToken && !s.Cfg.ForwardAccessTokens {
		core.Logf(log, "note: [app] forward_access_token is set, but this server doesn't keep access tokens "+
			"(PLATFORM_FORWARD_ACCESS_TOKENS), so the app gets an empty X-Platform-Access-Token header")
	}
	image := fmt.Sprintf("%s/%s:%s-d%d", s.Cfg.ImagePrefix, p.Name, d.ShortSHA(), d.ID)
	d.ManifestJSON, d.ImageTag = store.Text(raw), store.Text(image)
	if err := store.UpdateDeployment(s.DB, d); err != nil {
		return err
	}
	file, err := prepare(s.Cfg, m.Runtime, src)
	if err != nil {
		return err
	}
	core.Logf(log, "building image %s from %s", image, file)
	if err := s.Build(ctx, p.Name, src, file, image, log); err != nil {
		return err
	}
	release := ""
	if targets := m.DeployDocs(); len(targets) > 0 {
		d.Status = store.Rendering
		if err := store.UpdateDeployment(s.DB, d); err != nil {
			return err
		}
		core.Logf(log, "rendering reports")
		if release, err = s.render(ctx, d, p, m, "deploy", log); err != nil {
			return err
		}
	}
	return s.activate(ctx, d, p, m, release, log)
}

func encode(m *manifest.Manifest) (raw, pretty string, err error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(m); err != nil {
		return "", "", err
	}
	raw = b.String()[:b.Len()-1]
	b.Reset()
	if err := json.Indent(&b, []byte(raw), "", "  "); err != nil {
		return "", "", err
	}
	return raw, b.String(), nil
}

func (s *Service) render(ctx context.Context, d *store.Deployment, p *store.Project, m *manifest.Manifest, trigger, log string) (string, error) {
	env, err := s.ProjectEnv(p.ID, m)
	if err != nil {
		return "", err
	}
	return s.reports.Render(ctx, reports.Job{
		Project: p.Name, Image: string(d.ImageTag), Docs: m.Docs, Targets: m.DeployDocs(), ReleaseID: releaseID(d), Env: env,
		LogPath: log, Trigger: trigger, Commit: string(d.CommitSHA),
	})
}

// activate makes a built deployment the live one: jobs, schedules, docs and app.
// Everything that can reasonably fail (rendering) happens before the switch; the
// steps after it are housekeeping and only logged if they fail.
func (s *Service) activate(ctx context.Context, d *store.Deployment, p *store.Project, m *manifest.Manifest, release, log string) error {
	if release == "" && len(m.DeployDocs()) > 0 {
		if release = s.reports.ReleaseDir(p.Name, releaseID(d)); release == "" {
			// rollback to a deployment whose rendered output was pruned
			core.Logf(log, "re-rendering reports for this version")
			var err error
			if release, err = s.render(ctx, d, p, m, "rollback", log); err != nil {
				return err
			}
		}
	}
	dropped, err := s.switchOver(d, p, m)
	if err != nil {
		return err
	}
	for _, name := range dropped {
		core.Logf(log, "job %s was removed from platform.toml; its schedule from the UI is dropped too", name)
	}

	step := func(what string, err error) {
		if err != nil {
			slog.Error(what+" failed", "project", p.Name, "error", err)
			core.Logf(log, "warning: %s failed: %v", what, err)
		}
	}
	s.jobs.SyncSchedules()
	if release != "" {
		step("publishing docs", s.reports.Publish(p.Name, release))
	} else if len(m.Docs) == 0 {
		step("removing docs", s.reports.Unpublish(p.Name))
	}
	step("pruning old docs", s.reports.PruneReleases(p.Name))
	if m.App != nil {
		step("restarting the app", s.apps.RestartIfRunning(ctx, p.Name))
	} else {
		step("stopping the app", s.apps.Stop(ctx, p.Name, "removed from manifest"))
		step("removing the app", store.DeleteApp(s.DB, p.ID))
	}
	step("pruning old images", s.pruneImages(ctx, p.Name))
	return nil
}

// switchOver points the project at the deployment and updates its jobs. It
// returns the jobs that disappeared together with a schedule from the UI.
func (s *Service) switchOver(d *store.Deployment, p *store.Project, m *manifest.Manifest) (dropped []string, err error) {
	timeout, err := units.ParseDuration(s.Cfg.DefaultJobTimeout)
	if err != nil {
		return nil, err
	}
	err = s.DB.Tx(func(tx *sqlx.Tx) error {
		if err := store.SetCurrentDeployment(tx, p.ID, store.ID(d.ID)); err != nil {
			return err
		}
		existing, err := store.Jobs(tx, p.ID)
		if err != nil {
			return err
		}
		take := func(match func(store.Job) bool) *store.Job {
			i := slices.IndexFunc(existing, match)
			if i < 0 {
				return nil
			}
			j := existing[i]
			existing = slices.Delete(existing, i, i+1)
			return &j
		}
		// Everything not in the manifest goes first, so a report and a job can
		// swap names.
		var save []*store.Job
		for _, spec := range m.Jobs {
			j := take(func(j store.Job) bool { return !j.IsReport() && j.Name == spec.Name })
			if j == nil {
				j = &store.Job{ProjectID: p.ID, Name: spec.Name, Kind: store.KindCommand, Enabled: true}
			}
			j.SetCommand(spec.Command)
			j.Schedule = ""
			if spec.Schedule != nil {
				j.Schedule = store.Text(*spec.Schedule)
			}
			j.TimeoutSeconds, j.Memory, j.RenderDocsAfter = spec.Timeout, spec.Memory, spec.RenderDocsAfter
			save = append(save, j)
		}
		for _, doc := range m.Docs {
			if take(func(j store.Job) bool { return j.IsReport() && string(j.DocPath) == doc.Path }) == nil {
				save = append(save, &store.Job{ProjectID: p.ID, Kind: store.KindReport, Name: "report:" + doc.Slug(),
					DocPath: store.Text(doc.Path), CommandJSON: "[]", Enabled: true, TimeoutSeconds: timeout,
					Memory: s.Cfg.DefaultJobMemory})
			}
		}
		for _, j := range existing {
			if j.IsReport() && j.ScheduleSpec != "" {
				continue // paused until the report is back, or its schedule is removed
			}
			if j.ScheduleSpec != "" {
				dropped = append(dropped, j.Name)
			}
			if err := store.DeleteJob(tx, j.ID); err != nil {
				return err
			}
		}
		for _, j := range save {
			if err := store.SaveJob(tx, j); err != nil {
				return err
			}
		}
		if m.App != nil {
			return store.AddApp(tx, p.ID)
		}
		return nil
	})
	return dropped, err
}

// Rollback makes an older successful deployment live again, in the background.
func (s *Service) Rollback(ctx context.Context, id int64) error {
	d, err := store.DeploymentByID(s.DB, id)
	if err != nil {
		return err
	}
	if d == nil || d.Status != store.Success || d.ImageTag == "" {
		return ErrImageGone
	}
	if ok, err := s.Docker.ImageExists(ctx, string(d.ImageTag)); err != nil {
		return err
	} else if !ok {
		return ErrImageGone
	}
	s.pool.Submit(func() {
		defer s.locks.Lock(projectLock(d.ProjectID))()
		log := s.DeploymentLog(id)
		core.Logf(log, "re-activating this deployment (rollback)")
		d, p, err := s.load(id)
		if err == nil {
			err = s.activate(context.Background(), d, p, d.Manifest(), "", log)
		}
		if err != nil {
			slog.Error("rollback failed", "deployment", id, "error", err)
			core.Logf(log, "rollback FAILED: %v", err)
			return
		}
		core.Logf(log, "rollback complete")
	})
	return nil
}

// pruneImages removes the images of old deployments, keeping the newest
// successful ones and the live one.
func (s *Service) pruneImages(ctx context.Context, project string) error {
	var keep []string
	p, err := store.ProjectByName(s.DB, project)
	if err != nil {
		return err
	}
	if p != nil {
		deployments, err := store.Deployments(s.DB, p.ID, -1)
		if err != nil {
			return err
		}
		kept := 0
		for _, d := range deployments {
			live := d.ID == int64(p.CurrentDeploymentID)
			recent := d.Status == store.Success && kept < s.Cfg.KeepDeployments
			if d.ImageTag != "" && (live || recent) {
				keep = append(keep, string(d.ImageTag))
			}
			if d.ImageTag != "" && recent {
				kept++
			}
		}
	}
	images, err := s.Docker.Images(ctx, project)
	if err != nil {
		return err
	}
	for _, tags := range images {
		if slices.ContainsFunc(tags, func(t string) bool { return slices.Contains(keep, t) }) {
			continue
		}
		for _, t := range tags {
			if err := s.Docker.RemoveImage(ctx, t); err != nil {
				slog.Debug("an old image is still in use", "image", t, "error", err) // retried next time
			}
		}
	}
	return nil
}

// Poll deploys projects whose branch head moved, for projects with polling
// enabled. It runs every minute.
func (s *Service) Poll(ctx context.Context) error {
	projects, err := store.Projects(s.DB)
	if err != nil {
		return err
	}
	now := store.Now()
	for _, p := range projects {
		if p.PollInterval == 0 ||
			!p.LastPolledAt.IsZero() && now.Sub(p.LastPolledAt.Time) < time.Duration(p.PollInterval)*time.Minute {
			continue
		}
		if err := store.SetLastPolled(s.DB, p.ID, now); err != nil {
			return err
		}
		last, err := store.Deployments(s.DB, p.ID, 1)
		if err != nil {
			return err
		}
		head, err := remoteHead(ctx, s.Core, &p)
		if err != nil {
			slog.Warn("polling failed", "project", p.Name, "error", err)
			continue
		}
		if head == "" || len(last) > 0 && string(last[0].CommitSHA) == head {
			continue
		}
		slog.Info("polling found a new commit", "project", p.Name, "commit", head)
		if _, _, err := s.Start(p.ID, "poll"); err != nil {
			return err
		}
	}
	return nil
}

// Delete removes everything of a project except its /data directory.
func (s *Service) Delete(ctx context.Context, projectID int64) error {
	p, err := store.ProjectByID(s.DB, projectID)
	if err != nil || p == nil {
		return err
	}
	if err := s.apps.Stop(ctx, p.Name, "project deleted"); err != nil {
		return err
	}
	for _, kind := range []string{docker.KindJob, docker.KindRender} {
		containers, err := s.Docker.List(ctx, kind, p.Name, false)
		if err != nil {
			return err
		}
		for _, c := range containers {
			if err := s.Docker.Remove(ctx, c.ID); err != nil {
				return err
			}
		}
	}
	if err := s.reports.Unpublish(p.Name); err != nil {
		return err
	}
	deployments, err := store.Deployments(s.DB, p.ID, -1)
	if err != nil {
		return err
	}
	runs, err := store.RunIDs(s.DB, p.ID)
	if err != nil {
		return err
	}
	if err := store.DeleteProject(s.DB, p.ID); err != nil {
		return err
	}
	for _, d := range deployments {
		core.RemoveLog(s.DeploymentLog(d.ID))
	}
	for _, id := range runs {
		core.RemoveLog(s.RunLog(id))
	}
	s.jobs.SyncSchedules()
	return s.pruneImages(ctx, p.Name)
}

// Reconcile cleans up after deployments that a restart interrupted.
func (s *Service) Reconcile() error {
	leftovers, err := filepath.Glob(filepath.Join(s.Cfg.BuildsDir(), "*"))
	if err != nil {
		return err
	}
	for _, dir := range leftovers {
		if err := os.RemoveAll(dir); err != nil {
			slog.Warn("removing a build directory", "error", err)
		}
	}
	return store.FailActiveDeployments(s.DB, jobs.Interrupted)
}
