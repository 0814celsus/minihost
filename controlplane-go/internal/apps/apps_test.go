package apps

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"minihost/internal/core"
	"minihost/internal/coretest"
	"minihost/internal/docker"
	"minihost/internal/docker/dockertest"
	"minihost/internal/manifest"
	"minihost/internal/store"
)

var must = coretest.Must

const appManifest = `{"runtime":"python","app":{"command":null,"entrypoint":"app.py","port":8000,"memory":"1g","idle_timeout":600},"docs":[],"jobs":[],"env":{"A":"1"}}`

func setup(t *testing.T) (*Service, *dockertest.Engine, *core.Core) {
	c, engine := coretest.New(t)
	s := New(c)
	s.healthInterval = time.Millisecond
	return s, engine, c
}

func addApp(t *testing.T, c *core.Core, name string) {
	t.Helper()
	p := coretest.Project(t, c, name, appManifest)
	must(t, store.AddApp(c.DB, p.ID))
}

func wait(t *testing.T, s *Service, project, want string) string {
	t.Helper()
	var errText string
	coretest.Eventually(t, project+" is "+want, func() bool {
		state, e, err := s.Status(context.Background(), project)
		must(t, err)
		errText = e
		return state == want && !s.isStarting(project)
	})
	return errText
}

func start(t *testing.T, s *Service, project string) {
	t.Helper()
	_, err := s.EnsureRunning(context.Background(), project)
	must(t, err)
	wait(t, s, project, store.AppRunning)
}

func TestCommand(t *testing.T) {
	entry := "app/it's.R"
	cmd := command(&manifest.Manifest{Runtime: "r", App: &manifest.App{Entrypoint: &entry, Port: 3838}})
	if want := []string{"R", "-q", "-e", `shiny::runApp('app/it\'s.R', host = '0.0.0.0', port = 3838, launch.browser = FALSE)`}; !slices.Equal(cmd, want) {
		t.Errorf("R: %q", cmd)
	}
	entry = "app.py"
	cmd = command(&manifest.Manifest{Runtime: "python", App: &manifest.App{Entrypoint: &entry, Port: 8000}})
	if want := []string{"shiny", "run", "--host", "0.0.0.0", "--port", "8000", "app.py"}; !slices.Equal(cmd, want) {
		t.Errorf("Python: %q", cmd)
	}
	custom := []string{"streamlit", "run", "x.py"}
	if cmd = command(&manifest.Manifest{App: &manifest.App{Command: custom}}); !slices.Equal(cmd, custom) {
		t.Errorf("custom: %q", cmd)
	}
}

func TestTraefikLabels(t *testing.T) {
	labels := traefikLabels("sales", 3838, "net")
	for k, want := range map[string]string{
		"traefik.http.routers.app-sales.rule":                           "PathPrefix(`/apps/sales/`)",
		"traefik.http.middlewares.app-sales-strip.stripprefix.prefixes": "/apps/sales",
		"traefik.http.routers.app-sales.middlewares":                    "platform-auth@file,app-sales-strip,app-sales-headers",
		"traefik.http.services.app-sales.loadbalancer.server.port":      "3838",
		"traefik.http.routers.app-sales.entrypoints":                    "websecure",
		"traefik.http.routers.app-sales.tls":                            "true",
	} {
		if labels[k] != want {
			t.Errorf("%s = %q", k, labels[k])
		}
	}
}

func TestTrafficIgnoresNoise(t *testing.T) {
	at := func(s int64) time.Time { return time.Unix(s, 0) }
	first := traffic{}.update(1000, at(100))
	noise := first.update(1300, at(160))
	used := noise.update(1300+activityBytes, at(220))
	if !first.active.Equal(at(100)) || !noise.active.Equal(at(100)) || noise.bytes != 1300 || !used.active.Equal(at(220)) {
		t.Errorf("%v, %v, %v", first, noise, used)
	}
}

func TestLifecycle(t *testing.T) {
	ctx := context.Background()
	s, engine, c := setup(t)
	if _, err := s.EnsureRunning(ctx, "nope"); err != ErrNotAvailable {
		t.Errorf("err = %v", err)
	}
	addApp(t, c, "sales")
	p, _ := store.ProjectByName(c.DB, "sales")
	must(t, store.SetSecret(c.DB, p.ID, "A", c.Box.Encrypt("2")))

	start(t, s, "sales")
	state, err := s.EnsureRunning(ctx, "sales")
	must(t, err)
	if state != store.AppRunning || len(engine.Started()) != 1 {
		t.Errorf("state = %s, started %d", state, len(engine.Started()))
	}
	spec := engine.Started()[0]
	if spec.Image != "img" || spec.Env["A"] != "2" || spec.HealthPort != 8000 || spec.Name != "platform-app-sales" {
		t.Errorf("spec = %+v", spec)
	}
	must(t, s.RestartIfRunning(ctx, "sales"))
	wait(t, s, "sales", store.AppRunning)
	must(t, s.Stop(ctx, "sales", "test"))
	wait(t, s, "sales", store.AppStopped)
	if log, err := s.Logs(ctx, "sales"); err != nil || !strings.HasPrefix(log, "(app is stopped; last saved log ") {
		t.Errorf("log = %q, %v", log, err)
	}
	must(t, s.RestartIfRunning(ctx, "sales")) // stays stopped
	if list, _ := engine.List(ctx, docker.KindApp, "", false); len(list) != 0 {
		t.Errorf("left: %v", list)
	}
}

func TestFailedStart(t *testing.T) {
	s, engine, c := setup(t)
	addApp(t, c, "sales")
	engine.Run = func(*dockertest.Container) (string, int, bool) { return "there is no package called 'x'\n", 1, false }
	_, err := s.EnsureRunning(context.Background(), "sales")
	must(t, err)
	if got := wait(t, s, "sales", store.AppFailed); !strings.Contains(got, "did not become healthy") || !strings.Contains(got, "no package called") {
		t.Errorf("error = %q", got)
	}
}

func TestCapacity(t *testing.T) {
	s, _, c := setup(t)
	c.Cfg.MaxRunningApps = 2
	for _, name := range []string{"a", "b", "c"} {
		addApp(t, c, name)
	}
	start(t, s, "a")
	start(t, s, "b")
	s.RecordRequest("a") // so b is the least recently used one
	start(t, s, "c")
	wait(t, s, "a", store.AppRunning)
	wait(t, s, "b", store.AppStopped)
}

func TestReap(t *testing.T) {
	ctx := context.Background()
	s, engine, c := setup(t)
	for _, name := range []string{"idle", "busy", "crashed"} {
		addApp(t, c, name)
	}
	long := time.Now().Add(-time.Hour)
	add := func(project string, running bool, output string) *dockertest.Container {
		ct := engine.Add(docker.Spec{Project: project, Kind: docker.KindApp}, running)
		engine.Update(ct, func(ct *dockertest.Container) { ct.Started, ct.Output = long, output })
		must(t, store.SetAppStarted(c.DB, project, store.Text(ct.ID)))
		must(t, store.SetAppState(c.DB, project, store.AppRunning, store.Text(ct.ID), ""))
		return ct
	}
	idle, busy := add("idle", true, ""), add("busy", true, "")
	add("crashed", false, "boom\n")
	add("gone", true, "") // its project was deleted
	must(t, s.Reap(ctx))  // first look: counters are new, so nothing is idle yet
	wait(t, s, "idle", store.AppRunning)
	if got := wait(t, s, "crashed", store.AppFailed); got != "App exited.\n\nboom" {
		t.Errorf("error = %q", got)
	}
	if list, _ := engine.List(ctx, docker.KindApp, "gone", false); len(list) != 0 {
		t.Error("the app of a deleted project still runs")
	}
	s.mu.Lock()
	for id, seen := range s.seen {
		seen.active = long
		s.seen[id] = seen
	}
	s.mu.Unlock()
	engine.Update(idle, func(ct *dockertest.Container) { ct.Bytes += 100 })
	engine.Update(busy, func(ct *dockertest.Container) { ct.Bytes += 1 << 20 })
	must(t, s.Reap(ctx))
	wait(t, s, "idle", store.AppStopped)
	wait(t, s, "busy", store.AppRunning)
}

func TestReconcile(t *testing.T) {
	ctx := context.Background()
	s, engine, c := setup(t)
	for _, name := range []string{"a", "b", "c"} {
		addApp(t, c, name)
	}
	must(t, store.SetAppState(c.DB, "b", store.AppRunning, "old", ""))
	must(t, store.SetAppState(c.DB, "c", store.AppFailed, "", "why"))
	engine.Add(docker.Spec{Project: "a", Kind: docker.KindApp}, true)
	engine.Add(docker.Spec{Project: "b", Kind: docker.KindApp}, false)
	must(t, s.Reconcile(ctx))
	wait(t, s, "a", store.AppRunning)
	wait(t, s, "b", store.AppStopped)
	if got := wait(t, s, "c", store.AppFailed); got != "why" {
		t.Errorf("error = %q", got)
	}
}
