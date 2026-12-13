// Package apps runs Shiny (or other web) apps that start on demand and stop when
// idle.
//
// Routing: a running app container carries Traefik labels that route
// /apps/<project>/ to it. Traefik ignores containers whose Docker health check is
// not yet "healthy", so while an app starts (or after it was stopped) requests
// fall through to the control plane, which serves the "waking up" page.
//
// Idleness: an app is idle when neither its network counters changed nor a
// forwardAuth check for it happened within its idle timeout.
package apps

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"minihost/internal/core"
	"minihost/internal/docker"
	"minihost/internal/manifest"
	"minihost/internal/store"
)

const (
	containerPrefix = "platform-app-"
	startTimeout    = 180 * time.Second
	errorLines      = 30
	// activityBytes per reaper interval is the traffic below which it is
	// background noise (ARP/IPv6 neighbor discovery on the bridge, websocket pings
	// of an idle tab), not a user.
	activityBytes = 4096
)

// ErrNotAvailable means the project has no deployed app.
var ErrNotAvailable = errors.New("no deployed app")

// traffic is a container's network counter at the last check and when it last
// changed by more than noise.
type traffic struct {
	bytes  uint64
	active time.Time
}

// Service starts, stops and watches apps.
type Service struct {
	*core.Core
	locks core.Locks // one per project: starting and stopping

	mu          sync.Mutex
	starting    map[string]bool
	lastRequest map[string]time.Time // by project
	seen        map[string]traffic   // by container id

	healthInterval time.Duration // between health checks of a starting app
}

func New(c *core.Core) *Service {
	return &Service{Core: c, starting: map[string]bool{}, lastRequest: map[string]time.Time{},
		seen: map[string]traffic{}, healthInterval: time.Second}
}

// RecordRequest notes that someone is using the app.
func (s *Service) RecordRequest(project string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastRequest[project] = time.Now()
}

func (s *Service) isStarting(project string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.starting[project]
}

func rString(s string) string {
	return "'" + strings.NewReplacer(`\`, `\\`, "'", `\'`).Replace(s) + "'"
}

func command(m *manifest.Manifest) []string {
	a := m.App
	if len(a.Command) > 0 {
		return a.Command
	}
	if m.Runtime == "r" {
		return []string{"R", "-q", "-e", fmt.Sprintf("shiny::runApp(%s, host = '0.0.0.0', port = %d, launch.browser = FALSE)",
			rString(*a.Entrypoint), a.Port)}
	}
	return []string{"shiny", "run", "--host", "0.0.0.0", "--port", strconv.Itoa(a.Port), *a.Entrypoint}
}

// traefikLabels sets up the app's route. The header that is removed would let an
// app's service worker take over the pages of all apps in a viewer's browser,
// instead of only its own.
func traefikLabels(project string, port int, network string) map[string]string {
	r := "app-" + project
	return map[string]string{
		"traefik.enable":                                                "true",
		"traefik.docker.network":                                        network,
		"traefik.http.routers." + r + ".rule":                           "PathPrefix(`/apps/" + project + "/`)",
		"traefik.http.routers." + r + ".entrypoints":                    "websecure",
		"traefik.http.routers." + r + ".tls":                            "true",
		"traefik.http.routers." + r + ".priority":                       "100",
		"traefik.http.routers." + r + ".middlewares":                    "platform-auth@file," + r + "-strip," + r + "-headers",
		"traefik.http.middlewares." + r + "-strip.stripprefix.prefixes": "/apps/" + project,
		"traefik.http.middlewares." + r + "-headers.headers.customresponseheaders.Service-Worker-Allowed": "",
		"traefik.http.services." + r + ".loadbalancer.server.port":                                        strconv.Itoa(port),
	}
}

// saveLogs keeps a container's output before it is removed and returns its last
// lines.
func (s *Service) saveLogs(ctx context.Context, project, id string) string {
	data, err := s.Docker.Logs(ctx, id, 0)
	if err != nil {
		return ""
	}
	if err := s.SaveAppLog(project, data); err != nil {
		slog.Warn("saving an app log", "app", project, "error", err)
	}
	lines := strings.Split(strings.TrimRight(strings.ToValidUTF8(string(data), "�"), "\n"), "\n")
	return strings.Join(lines[max(0, len(lines)-errorLines):], "\n")
}

// remove saves a container's output and removes it.
func (s *Service) remove(ctx context.Context, project, id string) (lastLines string, err error) {
	lastLines = s.saveLogs(ctx, project, id)
	s.mu.Lock()
	delete(s.seen, id)
	s.mu.Unlock()
	return lastLines, s.Docker.Remove(ctx, id)
}

func (s *Service) setState(project, state string, container, errText store.Text) {
	if err := store.SetAppState(s.DB, project, state, container, errText); err != nil {
		slog.Error("saving the state of an app", "app", project, "error", err)
	}
}

// live loads a project with its live deployment and manifest; ErrNotAvailable if
// that has no app.
func (s *Service) live(project string) (*store.Project, *store.Deployment, *manifest.Manifest, error) {
	p, err := store.ProjectByName(s.DB, project)
	if err != nil {
		return nil, nil, nil, err
	}
	if p == nil {
		return nil, nil, nil, ErrNotAvailable
	}
	d, err := store.Current(s.DB, p)
	if err != nil {
		return nil, nil, nil, err
	}
	m := d.Manifest()
	if m == nil || m.App == nil {
		return nil, nil, nil, ErrNotAvailable
	}
	return p, d, m, nil
}

// EnsureRunning starts the app in the background if needed and returns its state.
func (s *Service) EnsureRunning(ctx context.Context, project string) (string, error) {
	p, _, _, err := s.live(project)
	if err != nil {
		return "", err
	}
	a, err := store.AppByProject(s.DB, p.ID)
	if err != nil {
		return "", err
	}
	if a == nil {
		return "", ErrNotAvailable
	}
	if a.State == store.AppRunning {
		running, err := s.Docker.List(ctx, docker.KindApp, project, true)
		if err != nil {
			return "", err
		}
		if len(running) > 0 {
			return store.AppRunning, nil
		}
	}
	s.mu.Lock()
	already := s.starting[project]
	s.starting[project] = true
	s.mu.Unlock()
	if already {
		return store.AppStarting, nil
	}
	s.setState(project, store.AppStarting, "", "")
	core.Go("start "+project, func() {
		defer func() {
			s.mu.Lock()
			delete(s.starting, project)
			s.mu.Unlock()
		}()
		if err := s.start(context.Background(), project); err != nil {
			slog.Warn("app failed to start", "app", project, "error", err)
			s.setState(project, store.AppFailed, "", store.Text(err.Error()))
		}
	})
	return store.AppStarting, nil
}

// start replaces the app's container and waits until it is healthy. Its error is
// shown on the app's page.
func (s *Service) start(ctx context.Context, project string) error {
	defer s.locks.Lock(project)()
	p, d, m, err := s.live(project)
	if err != nil {
		return err
	}
	env, err := s.ProjectEnv(p.ID, m)
	if err != nil {
		return err
	}
	old, err := s.Docker.List(ctx, docker.KindApp, project, false)
	if err != nil {
		return err
	}
	for _, c := range old {
		if err := s.Docker.Remove(ctx, c.ID); err != nil {
			return err
		}
	}
	if err := s.makeRoom(ctx, project); err != nil {
		return err
	}
	data, err := s.DataDir(project)
	if err != nil {
		return err
	}
	id, err := s.Docker.Start(ctx, docker.Spec{
		Name: containerPrefix + project, Project: project, Kind: docker.KindApp,
		Labels: traefikLabels(project, m.App.Port, s.Cfg.DockerNetwork),
		Image:  string(d.ImageTag), Command: command(m), Env: env, Mounts: map[string]string{data: "/data"},
		Memory: m.App.Memory, CPUs: s.Cfg.AppCPUs, HealthPort: m.App.Port,
	})
	if err != nil {
		return err
	}
	if err := store.SetAppStarted(s.DB, project, store.Text(id)); err != nil {
		return err
	}
	s.RecordRequest(project)
	for deadline := time.Now().Add(startTimeout); time.Now().Before(deadline); time.Sleep(s.healthInterval) {
		health, err := s.Docker.Health(ctx, id)
		if err != nil {
			return err
		}
		if health == docker.Healthy {
			s.setState(project, store.AppRunning, store.Text(id), "")
			slog.Info("app is running", "app", project)
			return nil
		}
		if health == docker.Exited || health == docker.Unhealthy {
			break
		}
	}
	lines, err := s.remove(ctx, project, id)
	if err != nil {
		slog.Warn("removing an app that didn't start", "app", project, "error", err)
	}
	return fmt.Errorf("App did not become healthy.\n\n%s", lines)
}

// Stop stops the app and saves its log.
func (s *Service) Stop(ctx context.Context, project, reason string) error {
	defer s.locks.Lock(project)()
	containers, err := s.Docker.List(ctx, docker.KindApp, project, false)
	if err != nil {
		return err
	}
	for _, c := range containers {
		if _, err := s.remove(ctx, project, c.ID); err != nil {
			return err
		}
	}
	s.setState(project, store.AppStopped, "", "")
	slog.Info("app stopped", "app", project, "reason", reason)
	return nil
}

// RestartIfRunning replaces a running app with the image of a new deployment.
func (s *Service) RestartIfRunning(ctx context.Context, project string) error {
	running, err := s.Docker.List(ctx, docker.KindApp, project, true)
	if err != nil || len(running) == 0 {
		return err
	}
	if err := s.Stop(ctx, project, "redeploy"); err != nil {
		return err
	}
	_, err = s.EnsureRunning(ctx, project)
	return err
}

// lastActive is when someone last used the app, as far as we know.
func (s *Service) lastActive(c docker.Container) time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return latest(s.seen[c.ID].active, s.lastRequest[c.Project()])
}

func latest(times ...time.Time) time.Time {
	return slices.MaxFunc(times, time.Time.Compare)
}

// makeRoom stops the least recently used apps if another one would be too many.
func (s *Service) makeRoom(ctx context.Context, exclude string) error {
	running, err := s.Docker.List(ctx, docker.KindApp, "", true)
	if err != nil {
		return err
	}
	running = slices.DeleteFunc(running, func(c docker.Container) bool { return c.Project() == exclude })
	excess := len(running) + 1 - s.Cfg.MaxRunningApps
	if excess <= 0 {
		return nil
	}
	slices.SortFunc(running, func(a, b docker.Container) int { return s.lastActive(a).Compare(s.lastActive(b)) })
	for _, c := range running[:min(excess, len(running))] {
		if s.isStarting(c.Project()) {
			continue // its lock is held; two starting apps must not wait for each other
		}
		if err := s.Stop(ctx, c.Project(), "capacity"); err != nil {
			return err
		}
	}
	return nil
}

// Status returns the state and, if it failed, the error. An app that runs but
// isn't healthy yet is "starting".
func (s *Service) Status(ctx context.Context, project string) (state, errText string, err error) {
	p, err := store.ProjectByName(s.DB, project)
	if err != nil {
		return "", "", err
	}
	if p == nil {
		return "", "", ErrNotAvailable
	}
	a, err := store.AppByProject(s.DB, p.ID)
	if err != nil {
		return "", "", err
	}
	if a == nil {
		return "", "", ErrNotAvailable
	}
	if s.isStarting(project) {
		return store.AppStarting, "", nil
	}
	if a.State == store.AppRunning {
		running, err := s.Docker.List(ctx, docker.KindApp, project, true)
		if err != nil {
			return "", "", err
		}
		if len(running) == 0 {
			return store.AppStopped, "", nil
		}
		if health, err := s.Docker.Health(ctx, running[0].ID); err == nil && health != docker.Healthy {
			return store.AppStarting, "", nil
		}
	}
	return a.State, string(a.Error), nil
}

// Logs returns the output of the running app, else the last saved log.
func (s *Service) Logs(ctx context.Context, project string) (string, error) {
	running, err := s.Docker.List(ctx, docker.KindApp, project, true)
	if err != nil {
		return "", err
	}
	if len(running) > 0 {
		data, err := s.Docker.Logs(ctx, running[0].ID, 1000)
		return strings.ToValidUTF8(string(data), "�"), err
	}
	if file := s.LastAppLog(project); file != "" {
		name := file[strings.LastIndexByte(file, '/')+1:]
		return fmt.Sprintf("(app is stopped; last saved log %s)\n\n%s", name, core.Tail(file)), nil
	}
	return "(no logs yet)", nil
}

func (t traffic) update(bytes uint64, now time.Time) traffic {
	if t.active.IsZero() || bytes >= t.bytes+activityBytes {
		return traffic{bytes, now}
	}
	return traffic{bytes, t.active}
}

// Reap stops idle apps and cleans up apps whose process died. It runs periodically.
func (s *Service) Reap(ctx context.Context) error {
	projects, err := store.Projects(s.DB)
	if err != nil {
		return err
	}
	timeouts := map[string]time.Duration{}
	for _, p := range projects {
		d, err := store.Current(s.DB, &p)
		if err != nil {
			return err
		}
		if m := d.Manifest(); m != nil && m.App != nil {
			timeouts[p.Name] = time.Duration(m.App.IdleTimeout) * time.Second
		}
	}
	containers, err := s.Docker.List(ctx, docker.KindApp, "", false)
	if err != nil {
		return err
	}
	for _, c := range containers {
		if s.isStarting(c.Project()) {
			continue
		}
		timeout, wanted := timeouts[c.Project()]
		if err := s.reapOne(ctx, c, timeout, wanted); err != nil {
			slog.Warn("checking an app", "app", c.Project(), "error", err)
		}
	}
	return nil
}

func (s *Service) reapOne(ctx context.Context, c docker.Container, timeout time.Duration, wanted bool) error {
	project := c.Project()
	if !c.Running {
		lines, err := s.remove(ctx, project, c.ID)
		s.setState(project, store.AppFailed, "", store.Text("App exited.\n\n"+lines))
		return err
	}
	if !wanted { // project deleted or app removed from the manifest
		return s.Stop(ctx, project, "removed")
	}
	bytes, err := s.Docker.NetworkBytes(ctx, c.ID)
	if docker.IsNotFound(err) {
		return nil
	} else if err != nil {
		return err
	}
	now := time.Now()
	s.mu.Lock()
	s.seen[c.ID] = s.seen[c.ID].update(bytes, now)
	s.mu.Unlock()
	started, err := s.Docker.StartedAt(ctx, c.ID)
	if err != nil {
		started = now
	}
	last := latest(s.lastActive(c), started)
	if err := store.SetAppActivity(s.DB, project, store.Time{Time: last}); err != nil {
		return err
	}
	if now.Sub(last) > timeout {
		return s.Stop(ctx, project, "idle")
	}
	return nil
}

// Reconcile brings the states in the database in line with the containers that
// actually exist, after a restart of the control plane.
func (s *Service) Reconcile(ctx context.Context) error {
	containers, err := s.Docker.List(ctx, docker.KindApp, "", false)
	if err != nil {
		return err
	}
	running := map[string]string{}
	for _, c := range containers {
		if c.Running {
			running[c.Project()] = c.ID
		} else if _, err := s.remove(ctx, c.Project(), c.ID); err != nil {
			return err
		}
	}
	states, err := store.AppStates(s.DB)
	if err != nil {
		return err
	}
	for _, a := range states {
		if id, ok := running[a.Project]; ok {
			s.setState(a.Project, store.AppRunning, store.Text(id), "")
		} else if a.State == store.AppRunning || a.State == store.AppStarting {
			s.setState(a.Project, store.AppStopped, "", "")
		}
	}
	if len(running) > 0 {
		slog.Info("found running apps", "apps", slices.Sorted(maps.Keys(running)))
	}
	return nil
}
