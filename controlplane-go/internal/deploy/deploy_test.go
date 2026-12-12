package deploy

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"minihost/internal/apps"
	"minihost/internal/core"
	"minihost/internal/coretest"
	"minihost/internal/docker"
	"minihost/internal/docker/dockertest"
	"minihost/internal/jobs"
	"minihost/internal/reports"
	"minihost/internal/store"
)

var must = coretest.Must

const (
	fullTOML = `
runtime = "python"
[app]
entrypoint = "app.py"
[[jobs]]
name = "etl"
command = ["python", "etl.py"]
schedule = "0 2 * * *"
[[docs]]
path = "report.qmd"
`
	jobTOML = `
runtime = "python"
[[jobs]]
name = "other"
command = "true"
`
)

type fixture struct {
	*Service
	t      *testing.T
	engine *dockertest.Engine
	repo   string
	p      *store.Project
}

func setup(t *testing.T) *fixture {
	c, engine := coretest.New(t)
	engine.Run = func(ct *dockertest.Container) (string, int, bool) {
		for dir, target := range ct.Spec.Mounts {
			if target == "/out" {
				must(t, os.MkdirAll(filepath.Join(dir, "report"), 0o755))
				must(t, os.WriteFile(filepath.Join(dir, "report", "report.html"), []byte("x"), 0o644))
			}
		}
		return "", 0, ct.Spec.Kind == docker.KindApp
	}
	r := &reports.Service{Core: c}
	s := New(c, apps.New(c), jobs.New(c, r), r)
	s.Build = func(_ context.Context, _, _, _, tag, _ string) error {
		engine.AddImage(tag)
		return nil
	}
	f := &fixture{Service: s, t: t, engine: engine, repo: t.TempDir()}
	f.git("init", "-q", "-b", "main")
	f.p = coretest.Project(t, c, "sales", "")
	f.p.GitURL = f.repo
	must(t, store.UpdateProject(c.DB, f.p))
	return f
}

func (f *fixture) git(args ...string) string {
	f.t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.org"}, args...)...)
	cmd.Dir = f.repo
	out, err := cmd.CombinedOutput()
	if err != nil {
		f.t.Fatalf("git %v: %s", args, out)
	}
	return strings.TrimSpace(string(out))
}

func (f *fixture) commit(toml string) string {
	f.t.Helper()
	for name, text := range map[string]string{"platform.toml": toml, "app.py": "", "etl.py": "", "report.qmd": ""} {
		must(f.t, os.WriteFile(filepath.Join(f.repo, name), []byte(text), 0o644))
	}
	f.git("add", ".")
	f.git("commit", "-q", "--allow-empty", "-m", "change <things>")
	return f.git("rev-parse", "HEAD")
}

func (f *fixture) wait(id int64) (*store.Deployment, string) {
	f.t.Helper()
	var d *store.Deployment
	coretest.Eventually(f.t, "deployment finishes", func() bool {
		var err error
		d, err = store.DeploymentByID(f.DB, id)
		must(f.t, err)
		return d.Finished()
	})
	return d, core.Tail(f.DeploymentLog(id))
}

func (f *fixture) deploy() (*store.Deployment, string) {
	f.t.Helper()
	id, started, err := f.Start(f.p.ID, "manual")
	must(f.t, err)
	if !started {
		f.t.Fatal("not started")
	}
	return f.wait(id)
}

func (f *fixture) live() int64 {
	p, err := store.ProjectByID(f.DB, f.p.ID)
	must(f.t, err)
	return int64(p.CurrentDeploymentID)
}

func (f *fixture) jobs() map[string]store.Job {
	list, err := store.Jobs(f.DB, f.p.ID)
	must(f.t, err)
	out := map[string]store.Job{}
	for _, j := range list {
		out[j.Name] = j
	}
	return out
}

func TestDeploy(t *testing.T) {
	f := setup(t)
	sha := f.commit(fullTOML)
	d, log := f.deploy()
	if d.Status != store.Success || string(d.CommitSHA) != sha || d.CommitMessage != "change <things>" || d.FinishedAt.IsZero() ||
		string(d.ImageTag) != "platform/sales:"+sha[:12]+"-d1" || f.live() != d.ID {
		t.Fatalf("deployment = %+v\n%s", d, log)
	}
	for _, want := range []string{"cloning " + f.repo + " (main)", "commit " + sha[:12] + ": change <things>", "platform.toml:\n{\n  \"runtime\": \"python\"",
		"building image platform/sales:" + sha[:12] + "-d1 from .platform.Dockerfile", "rendering reports", "deployment succeeded and is now live"} {
		if !strings.Contains(log, want) {
			t.Errorf("log misses %q:\n%s", want, log)
		}
	}
	got := f.jobs()
	if len(got) != 2 || got["etl"].Schedule != "0 2 * * *" || got["report:report"].DocPath != "report.qmd" {
		t.Errorf("jobs = %+v", got)
	}
	if f.jobsService().NextRun(got["etl"].ID).IsZero() {
		t.Error("etl isn't scheduled")
	}
	if a, err := store.AppByProject(f.DB, f.p.ID); err != nil || a == nil || a.State != store.AppStopped {
		t.Errorf("app = %+v, %v", a, err)
	}
	if got := f.reports.CurrentRelease("sales"); got != sha[:12]+"-d1" {
		t.Errorf("release = %q", got)
	}
	if left, _ := os.ReadDir(f.Cfg.BuildsDir()); len(left) != 0 {
		t.Errorf("left in builds: %v", left)
	}
}

func (f *fixture) jobsService() *jobs.Service { return f.Service.jobs }

func TestFailuresKeepTheLiveVersion(t *testing.T) {
	f := setup(t)
	f.commit(fullTOML)
	good, _ := f.deploy()
	build := f.Build
	for name, tc := range map[string]struct {
		prepare func()
		want    string
	}{
		"manifest": {func() { f.commit("runtime = \"cobol\"\n") }, "runtime"},
		"build": {func() {
			f.commit(fullTOML)
			f.Build = func(context.Context, string, string, string, string, string) error { return &BuildError{1} }
		}, "docker build failed with exit code 1"},
		"render": {func() {
			f.engine.Run = func(*dockertest.Container) (string, int, bool) { return "", 1, false }
		}, "rendering failed (exit code 1)"},
		"git": {func() { f.p.GitURL = "/nowhere"; must(t, store.UpdateProject(f.DB, f.p)) }, "'/nowhere' does not"},
	} {
		run, url := f.engine.Run, f.p.GitURL
		tc.prepare()
		d, log := f.deploy()
		if d.Status != store.Failed || !strings.Contains(string(d.Error), tc.want) || !strings.Contains(log, "FAILED: ") {
			t.Errorf("%s: %+v\n%s", name, d, log)
		}
		f.Build, f.engine.Run, f.p.GitURL = build, run, url
		must(t, store.UpdateProject(f.DB, f.p))
	}
	if f.live() != good.ID || !strings.HasSuffix(f.reports.CurrentRelease("sales"), "-d1") {
		t.Error("a failed deployment replaced the live one")
	}
}

func TestJobSyncAndRollback(t *testing.T) {
	f := setup(t)
	f.commit(fullTOML)
	first, _ := f.deploy()
	spec := store.Text(`{"frequency":"daily","start":"2026-01-01","hour":5,"minute":0,"timezone":"UTC"}`)
	before := f.jobs()
	must(t, store.SetSchedule(f.DB, before["etl"].ID, spec))
	must(t, store.SetSchedule(f.DB, before["report:report"].ID, spec))
	must(t, store.ToggleJob(f.DB, before["etl"].ID))

	f.commit(fullTOML) // nothing changed: ids, schedules and the pause stay
	f.deploy()
	if got := f.jobs(); got["etl"].ID != before["etl"].ID || got["etl"].ScheduleSpec != spec || got["etl"].Enabled {
		t.Errorf("etl = %+v", got["etl"])
	}

	f.commit(jobTOML)
	d, log := f.deploy()
	if d.Status != store.Success || !strings.Contains(log, "job etl was removed from platform.toml; its schedule from the UI is dropped too") {
		t.Errorf("%+v\n%s", d, log)
	}
	got := f.jobs()
	if _, ok := got["report:report"]; len(got) != 2 || !ok { // the scheduled report waits for its return
		t.Errorf("jobs = %+v", got)
	}
	if !f.jobsService().NextRun(got["report:report"].ID).IsZero() {
		t.Error("a removed report is still scheduled")
	}
	if a, _ := store.AppByProject(f.DB, f.p.ID); a != nil {
		t.Error("the app is still there")
	}
	if f.reports.CurrentRelease("sales") != "" {
		t.Error("docs are still published")
	}

	must(t, f.Rollback(context.Background(), first.ID))
	coretest.Eventually(t, "rollback", func() bool { return strings.Contains(core.Tail(f.DeploymentLog(first.ID)), "rollback complete") })
	if got := f.jobs(); f.live() != first.ID || got["report:report"].ScheduleSpec != spec || got["etl"].Schedule != "0 2 * * *" {
		t.Errorf("live = %d, jobs = %+v", f.live(), got)
	}
	if !strings.Contains(core.Tail(f.DeploymentLog(first.ID)), "re-rendering reports for this version") || f.reports.CurrentRelease("sales") == "" {
		t.Error("docs weren't rendered again")
	}
	f.engine.ImageTags = nil
	if err := f.Rollback(context.Background(), first.ID); !errors.Is(err, ErrImageGone) {
		t.Errorf("err = %v", err)
	}
}

func TestImagesArePruned(t *testing.T) {
	f := setup(t)
	f.Cfg.KeepDeployments = 2
	for range 4 {
		f.commit(jobTOML)
		f.deploy()
	}
	var left []string
	for _, tags := range f.engine.ImageTags {
		left = append(left, tags[0][strings.LastIndexByte(tags[0], '-')+1:])
	}
	// While d4 was activated it wasn't a success yet, but live.
	if !slices.Equal(left, []string{"d2", "d3", "d4"}) {
		t.Errorf("left: %v", left)
	}
}

func TestOneDeploymentAtATime(t *testing.T) {
	f := setup(t)
	f.commit(jobTOML)
	block := make(chan struct{})
	f.Build = func(context.Context, string, string, string, string, string) error { <-block; return nil }
	id, started, err := f.Start(f.p.ID, "manual")
	must(t, err)
	again, startedAgain, err := f.Start(f.p.ID, "webhook")
	must(t, err)
	if !started || startedAgain || again != id {
		t.Errorf("got %d %v, %d %v", id, started, again, startedAgain)
	}
	close(block)
	f.wait(id)
}

func TestPoll(t *testing.T) {
	f := setup(t)
	ctx := context.Background()
	f.commit(jobTOML)
	list := func() []store.Deployment {
		l, err := store.Deployments(f.DB, f.p.ID, 10)
		must(t, err)
		return l
	}
	must(t, f.Poll(ctx))
	if len(list()) != 0 {
		t.Fatal("polled a project that doesn't want it")
	}
	f.p.PollInterval = 5
	must(t, store.UpdateProject(f.DB, f.p))
	must(t, f.Poll(ctx))
	if l := list(); len(l) != 1 || l[0].Trigger != "poll" {
		t.Fatalf("deployments = %+v", l)
	}
	f.wait(1)
	f.commit(jobTOML)
	must(t, f.Poll(ctx)) // not due yet
	if len(list()) != 1 {
		t.Error("polled too early")
	}
	must(t, store.SetLastPolled(f.DB, f.p.ID, store.Time{}))
	must(t, f.Poll(ctx))
	if len(list()) != 2 {
		t.Error("missed a new commit")
	}
	f.wait(2)
	must(t, store.SetLastPolled(f.DB, f.p.ID, store.Time{}))
	must(t, f.Poll(ctx))
	if len(list()) != 2 {
		t.Error("deployed the same commit again")
	}
}

func TestDelete(t *testing.T) {
	f := setup(t)
	f.commit(fullTOML)
	f.deploy()
	f.engine.Add(docker.Spec{Project: "sales", Kind: docker.KindJob}, true)
	must(t, f.Delete(context.Background(), f.p.ID))
	if p, _ := store.ProjectByID(f.DB, f.p.ID); p != nil {
		t.Error("the project is still there")
	}
	if len(f.engine.Started()) != 0 || len(f.engine.ImageTags) != 0 {
		t.Errorf("left: %v, %v", f.engine.Started(), f.engine.ImageTags)
	}
	for _, gone := range []string{filepath.Join(f.Cfg.SitesDir(), "sales"), f.DeploymentLog(1)} {
		if _, err := os.Stat(gone); err == nil {
			t.Errorf("%s is still there", gone)
		}
	}
	if _, err := os.Stat(filepath.Join(f.Cfg.DataDir(), "sales")); err != nil {
		t.Errorf("the project's data: %v", err)
	}
}

func TestReconcile(t *testing.T) {
	f := setup(t)
	d := &store.Deployment{ProjectID: f.p.ID, Status: store.Building, Trigger: "manual"}
	must(t, store.InsertDeployment(f.DB, d))
	must(t, os.MkdirAll(filepath.Join(f.Cfg.BuildsDir(), "1", "src"), 0o755))
	must(t, f.Reconcile())
	if d, _ := f.wait(d.ID); d.Status != store.Failed || d.Error != jobs.Interrupted {
		t.Errorf("deployment = %+v", d)
	}
	if left, _ := os.ReadDir(f.Cfg.BuildsDir()); len(left) != 0 {
		t.Errorf("left: %v", left)
	}
}

// ---- git and docker build ----------------------------------------------------------------

func TestGitCredentials(t *testing.T) {
	c, _ := coretest.New(t)
	p := &store.Project{GitTokenEnc: store.Text(c.Box.Encrypt("sekret")), GitUsername: "bot", SSHKeyEnc: store.Text(c.Box.Encrypt("KEY\r\nLINE\r\n"))}
	env, cleanup, err := gitEnv(c, p)
	must(t, err)
	if !slices.Contains(env, "GIT_CONFIG_VALUE_0=Authorization: Basic Ym90OnNla3JldA==") {
		t.Error("no authorization header")
	}
	ssh := env[len(env)-1]
	file := strings.Fields(ssh)[2]
	if !strings.Contains(ssh, "UserKnownHostsFile="+c.Cfg.Root+"/known_hosts") {
		t.Errorf("ssh command: %s", ssh)
	}
	key, err := os.ReadFile(file)
	must(t, err)
	info, _ := os.Stat(file)
	if string(key) != "KEY\nLINE\n" || info.Mode().Perm() != 0o600 {
		t.Errorf("key file: %q, %v", key, info.Mode())
	}
	cleanup()
	if _, err := os.Stat(file); err == nil {
		t.Error("the key file is still there")
	}
	// git really uses the header
	cmd := exec.Command("git", "config", "--get", "http.extraHeader")
	cmd.Env = env
	if out, err := cmd.Output(); err != nil || !strings.HasPrefix(string(out), "Authorization: Basic ") {
		t.Errorf("git config: %q, %v", out, err)
	}
}

func TestGitURLIsNeverAnOption(t *testing.T) {
	c, _ := coretest.New(t)
	marker := filepath.Join(t.TempDir(), "pwned")
	p := &store.Project{GitURL: "--upload-pack=touch " + marker, Branch: "main"}
	_, err := remoteHead(context.Background(), c, p)
	_, _, err2 := clone(context.Background(), c, p, filepath.Join(t.TempDir(), "x"))
	if _, statErr := os.Stat(marker); err == nil || err2 == nil || statErr == nil {
		t.Errorf("errors: %v, %v", err, err2)
	}
}

func TestDockerfilesMatchPython(t *testing.T) {
	var golden struct{ Dockerfiles map[string]string }
	raw, err := os.ReadFile("../../testdata/misc.json")
	must(t, err)
	must(t, json.Unmarshal(raw, &golden))
	c, _ := coretest.New(t)
	for key, want := range golden.Dockerfiles {
		runtime, files, _ := strings.Cut(key, ":")
		repo := t.TempDir()
		for _, f := range strings.Split(files, ",") {
			if f != "" {
				must(t, os.WriteFile(filepath.Join(repo, f), nil, 0o644))
			}
		}
		name, err := prepare(c.Cfg, runtime, repo)
		must(t, err)
		got, _ := os.ReadFile(filepath.Join(repo, name))
		if name != generatedDockerfile || strings.TrimSpace(string(got)) != strings.TrimSpace(want) {
			t.Errorf("%s: got\n%s\nwant\n%s", key, got, want)
		}
	}
}

func TestOwnDockerfileAndIgnoreFile(t *testing.T) {
	c, _ := coretest.New(t)
	repo := t.TempDir()
	must(t, os.WriteFile(filepath.Join(repo, "Dockerfile"), []byte("FROM x"), 0o644))
	must(t, os.WriteFile(filepath.Join(repo, ".dockerignore"), []byte("mine"), 0o644))
	name, err := prepare(c.Cfg, "r", repo)
	must(t, err)
	ignore, _ := os.ReadFile(filepath.Join(repo, ".dockerignore"))
	if name != "Dockerfile" || string(ignore) != "mine" {
		t.Errorf("%s, %s", name, ignore)
	}
	// a Dockerfile elsewhere isn't the repository's
	repo = t.TempDir()
	must(t, os.Symlink("/etc/hostname", filepath.Join(repo, "Dockerfile")))
	if name, err := prepare(c.Cfg, "r", repo); name != generatedDockerfile || err != nil {
		t.Error(name, err)
	}
	// a link in the repository isn't written through
	other := t.TempDir()
	target := filepath.Join(other, "victim")
	must(t, os.WriteFile(target, []byte("keep"), 0o644))
	repo = t.TempDir()
	must(t, os.Symlink(target, filepath.Join(repo, generatedDockerfile)))
	_, err = prepare(c.Cfg, "r", repo)
	must(t, err)
	if b, _ := os.ReadFile(target); string(b) != "keep" {
		t.Error("wrote through a link")
	}
}
