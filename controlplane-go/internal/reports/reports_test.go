package reports

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"minihost/internal/coretest"
	"minihost/internal/docker/dockertest"
	"minihost/internal/manifest"
)

var must = coretest.Must

func docs(paths ...string) []manifest.Doc {
	var out []manifest.Doc
	for _, p := range paths {
		out = append(out, manifest.Doc{Path: p, RenderOnDeploy: true})
	}
	return out
}

func TestScriptMatchesPython(t *testing.T) {
	var golden struct {
		Docs   []string
		Script string
	}
	raw, err := os.ReadFile("../../testdata/misc.json")
	must(t, err)
	must(t, json.Unmarshal(raw, &golden))
	if got := renderScript(docs(golden.Docs...)); got != golden.Script {
		t.Errorf("got:\n%s\n\nwant:\n%s", got, golden.Script)
	}
}

// setup returns a service whose render containers write each target's entry file.
func setup(t *testing.T, all []manifest.Doc) (*Service, *[]string) {
	c, engine := coretest.New(t)
	var scripts []string
	engine.Run = func(ct *dockertest.Container) (string, int, bool) {
		script := ct.Spec.Command[2]
		scripts = append(scripts, script)
		for dir, target := range ct.Spec.Mounts {
			if target != "/out" {
				continue
			}
			for _, d := range all {
				if regexp.MustCompile(`/out/` + regexp.QuoteMeta(d.Slug()) + `\b`).MatchString(script) {
					must(t, os.MkdirAll(filepath.Join(dir, d.Slug()), 0o755))
					must(t, os.WriteFile(filepath.Join(dir, d.Slug(), d.EntryFile()), []byte("rendered "+strconv.Itoa(len(scripts))), 0o644))
				}
			}
		}
		return "", 0, false
	}
	return &Service{c}, &scripts
}

func read(t *testing.T, parts ...string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(parts...))
	must(t, err)
	return string(b)
}

func TestRenderOneReportKeepsTheOthers(t *testing.T) {
	many := docs("reports/Sales Q1.qmd", "monthly.Rmd", "site")
	s, scripts := setup(t, many)
	job := Job{Project: "p", Image: "img", Docs: many, Targets: many, ReleaseID: "r1", LogPath: filepath.Join(t.TempDir(), "log"), Trigger: "deploy", Commit: "abc"}
	first, err := s.Render(context.Background(), job)
	must(t, err)
	if s.Published("p", many[1]) {
		t.Error("published before Publish")
	}
	must(t, s.Publish("p", first))
	job.Targets, job.ReleaseID, job.Trigger, job.RunID = many[1:2], "r2", "schedule", 7
	second, err := s.Render(context.Background(), job)
	must(t, err)
	if last := (*scripts)[1]; !strings.Contains(last, "monthly.Rmd") || strings.Contains(last, "Sales") {
		t.Errorf("script = %s", last)
	}
	if got := read(t, second, "monthly", "monthly.html"); got != "rendered 2" {
		t.Errorf("monthly: %q", got)
	}
	if got := read(t, second, "reports-sales-q1", "Sales Q1.html"); got != "rendered 1" {
		t.Errorf("sales: %q", got)
	}
	if index := read(t, second, "index.html"); !strings.Contains(index, indexMarker) || !strings.Contains(index, `href="monthly/monthly.html"`) {
		t.Errorf("index: %s", index)
	}
	if got := s.CurrentRelease("p"); got != "r1" || !s.Published("p", many[1]) {
		t.Errorf("current = %q", got)
	}
}

func TestHistory(t *testing.T) {
	one := docs("report.qmd")
	s, _ := setup(t, one)
	s.Cfg.KeepReportVersions = 2
	for i := range 3 {
		_, err := s.Render(context.Background(), Job{Project: "p", Docs: one, Targets: one, ReleaseID: "r" + strconv.Itoa(i),
			LogPath: filepath.Join(t.TempDir(), "log"), Trigger: "schedule", RunID: int64(i + 1), Commit: "0123456789abcdef"})
		must(t, err)
	}
	v := s.Versions("p", one[0])
	if len(v) != 2 || v[0].RunID != 3 || v[1].RunID != 2 {
		t.Fatalf("versions = %+v", v)
	}
	if v[0].Trigger != "schedule" || v[0].Commit != "0123456789ab" || time.Since(v[0].RenderedAt) > time.Minute ||
		!strings.HasPrefix(v[0].URL, "/docs/p/_history/report/") || !strings.HasSuffix(v[0].URL, "-r3/report.html") {
		t.Errorf("version = %+v", v[0])
	}
}

// A render runs project code, which can leave anything in /out. The control plane
// writes there afterwards as root, and the static container serves it.
func TestRenderedLinksLeadNowhere(t *testing.T) {
	one := docs("report.qmd")
	c, engine := coretest.New(t)
	s := &Service{c}
	elsewhere := t.TempDir()
	victim, missing := filepath.Join(elsewhere, "platform.sqlite"), filepath.Join(elsewhere, "new")
	must(t, os.WriteFile(victim, []byte("keep"), 0o644))
	render := func(id string, leave func(out string)) (string, error) {
		engine.Run = func(ct *dockertest.Container) (string, int, bool) {
			for dir, target := range ct.Spec.Mounts {
				if target == "/out" {
					leave(dir)
				}
			}
			return "", 0, false
		}
		return s.Render(context.Background(), Job{Project: "p", Docs: one, Targets: one, ReleaseID: id,
			LogPath: filepath.Join(c.Cfg.Root, id+".log"), Trigger: "deploy", Commit: "abc"})
	}
	link := func(target string, at ...string) { must(t, os.Symlink(target, filepath.Join(at...))) }

	release, err := render("r1", func(out string) {
		must(t, os.MkdirAll(filepath.Join(out, "report", "files"), 0o755))
		must(t, os.WriteFile(filepath.Join(out, "report", "report.html"), []byte("fine"), 0o644))
		link(victim, out, "report", "_meta.json")
		link(missing, out, "index.html")
		link("/srv/sites/other/current", out, "report", "other") // means something to the static container
		link("../../../../../other/current", out, "report", "relative")
		link("relative", out, "report", "chain")
		link("../report.html", out, "report", "files", "same.html")
		must(t, syscall.Mkfifo(filepath.Join(out, "report", "pipe"), 0o644))
	})
	must(t, err)
	if got := read(t, victim); got != "keep" {
		t.Errorf("overwrote a file: %s", got)
	}
	if _, err := os.Lstat(missing); err == nil {
		t.Error("created a file elsewhere")
	}
	if got := read(t, release, "index.html"); !strings.Contains(got, "url=report/report.html") {
		t.Errorf("index: %s", got)
	}
	if got := read(t, release, "report", "files", "same.html"); got != "fine" {
		t.Errorf("lost a link within the report: %s", got)
	}
	for _, name := range []string{"other", "relative", "chain", "pipe", "_meta.json"} {
		if _, err := os.Lstat(filepath.Join(release, "report", name)); err == nil {
			t.Errorf("%s is still there", name)
		}
	}
	if log := read(t, c.Cfg.Root, "r1.log"); !strings.Contains(log, "left out 6 entries") {
		t.Errorf("log: %s", log)
	}
	if v := s.Versions("p", one[0]); len(v) != 1 {
		t.Errorf("versions = %+v", v)
	}

	// the report's whole directory is a link
	for id, target := range map[string]string{"r2": elsewhere, "r3": "real"} {
		if _, err := render(id, func(out string) {
			must(t, os.Mkdir(filepath.Join(out, "real"), 0o755))
			link(target, out, "report")
		}); err == nil || s.ReleaseDir("p", id) != "" {
			t.Errorf("%s: %v", id, err)
		}
	}
	if entries, _ := os.ReadDir(elsewhere); len(entries) != 1 {
		t.Errorf("wrote to another directory: %v", entries)
	}
}

func TestFailedRenderLeavesNoRelease(t *testing.T) {
	one := docs("report.qmd")
	c, engine := coretest.New(t)
	s := &Service{c}
	job := Job{Project: "p", Docs: one, Targets: one, ReleaseID: "bad", LogPath: filepath.Join(t.TempDir(), "log")}
	engine.Run = func(*dockertest.Container) (string, int, bool) { return "", 1, false }
	_, err := s.Render(context.Background(), job)
	var re *RenderError
	if !errors.As(err, &re) || err.Error() != "rendering failed (exit code 1)" {
		t.Errorf("err = %v", err)
	}
	engine.Run = func(*dockertest.Container) (string, int, bool) { return "", 0, true }
	job.Timeout = 10 * time.Millisecond
	_, err = s.Render(context.Background(), job)
	if !errors.As(err, &re) || !re.TimedOut {
		t.Errorf("err = %v", err)
	}
	if s.ReleaseDir("p", "bad") != "" {
		t.Error("the failed release is still there")
	}
}

func TestIndex(t *testing.T) {
	dir, one := t.TempDir(), docs("report.qmd")
	must(t, writeIndex(dir, "p", one))
	if got := read(t, dir, "index.html"); !strings.Contains(got, "url=report/report.html") {
		t.Errorf("index: %s", got)
	}
	must(t, os.WriteFile(filepath.Join(dir, "index.html"), []byte("my website"), 0o644))
	must(t, writeIndex(dir, "p", one))
	if got := read(t, dir, "index.html"); got != "my website" {
		t.Errorf("replaced the project's own index: %s", got)
	}
}

func TestPublishAndPrune(t *testing.T) {
	c, _ := coretest.New(t)
	c.Cfg.KeepDeployments = 2
	s := &Service{c}
	dir := s.releasesDir("p")
	for i := range 4 {
		r := filepath.Join(dir, "r"+strconv.Itoa(i))
		must(t, os.MkdirAll(r, 0o755))
		must(t, os.Chtimes(r, time.Unix(int64(i), 0), time.Unix(int64(i), 0)))
	}
	for _, id := range []string{"r0", "r3", "r0"} {
		must(t, s.Publish("p", filepath.Join(dir, id)))
	}
	if link, _ := os.Readlink(filepath.Join(c.Cfg.SitesDir(), "p", "current")); link != "releases/r0" {
		t.Errorf("current -> %q", link)
	}
	must(t, s.PruneReleases("p"))
	entries, _ := os.ReadDir(dir)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if !slices.Equal(names, []string{"r0", "r2", "r3"}) {
		t.Errorf("left: %v", names)
	}
}
