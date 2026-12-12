// Package reports renders a project's reports in its image, publishes them
// atomically and keeps a browsable history of previous renders.
//
// Layout on disk (served by the static container):
//
//	sites/<p>/releases/<id>/<slug>/     rendered output, one folder per report so
//	                                    URLs stay stable when reports are added
//	sites/<p>/current -> releases/<id>  /docs/<p>/            (swapped atomically)
//	sites/<p>/history/<slug>/<stamp>/   /docs/<p>/_history/<slug>/<stamp>/
package reports

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"minihost/internal/core"
	"minihost/internal/docker"
	"minihost/internal/manifest"
	"minihost/internal/units"
)

const indexMarker = "<!-- platform-index -->"

// RenderError means the render itself failed or took too long.
type RenderError struct {
	Reason   string
	TimedOut bool
}

func (e *RenderError) Error() string { return "rendering failed (" + e.Reason + ")" }

// Service renders and publishes reports.
type Service struct{ *core.Core }

// LatestURL is where the current version of a report is served.
func LatestURL(project string, d manifest.Doc) string {
	return "/docs/" + project + "/" + d.Slug() + "/" + d.EntryFile()
}

// ---- rendering ---------------------------------------------------------------------

func rString(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
}

// shellQuote quotes s for sh, leaving harmless words as they are.
func shellQuote(s string) string {
	safe := s != "" && !strings.ContainsFunc(s, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("_@%+=:,./-", r))
	})
	if safe {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'"'"'`) + "'"
}

// renderCommand is the shell command that renders one report into out.
func renderCommand(d manifest.Doc, out string) string {
	src, q := "/app/"+d.Path, shellQuote
	switch kind, _ := d.Kind(); kind {
	case manifest.Jupyter:
		return fmt.Sprintf("quarto render %s --execute --output-dir %s", q(src), q(out))
	case manifest.RMarkdown:
		expr := fmt.Sprintf("rmarkdown::render(%s, output_dir = %s, intermediates_dir = tempdir(), quiet = TRUE)",
			rString(src), rString(out))
		return fmt.Sprintf("mkdir -p %s && Rscript -e %s", q(out), q(expr))
	case manifest.Marimo: // run from the notebook's folder so relative paths work
		return fmt.Sprintf("mkdir -p %s && (cd %s && marimo export html %s -o %s --no-include-code)",
			q(out), q(path.Dir(src)), q(path.Base(src)), q(out+"/"+d.EntryFile()))
	default:
		return fmt.Sprintf("quarto render %s --output-dir %s", q(src), q(out))
	}
}

func renderScript(targets []manifest.Doc) string {
	lines := []string{"set -e"}
	for _, d := range targets {
		lines = append(lines, "echo "+shellQuote("[miniHost] rendering "+d.Path+" ("+d.KindLabel()+")"),
			renderCommand(d, "/out/"+d.Slug()))
	}
	return strings.Join(lines, "\n")
}

// Job describes one render.
type Job struct {
	Project   string
	Image     string
	Docs      []manifest.Doc // all reports of the project
	Targets   []manifest.Doc // the ones to render now
	ReleaseID string
	Env       map[string]string
	LogPath   string
	Trigger   string
	Commit    string
	RunID     int64                  // 0 at a deployment
	Timeout   time.Duration          // 0 = the default job timeout
	OnStart   func(container string) // optional
}

// Render renders the targets into a new release (not yet published) and returns
// its directory. Reports that aren't targets are carried over from the live
// release, so one report can be refreshed on its own schedule without touching
// the others.
func (s *Service) Render(ctx context.Context, job Job) (dir string, err error) {
	release := filepath.Join(s.releasesDir(job.Project), job.ReleaseID)
	if err := os.RemoveAll(release); err != nil {
		return "", err
	}
	if err := os.MkdirAll(release, 0o755); err != nil {
		return "", err
	}
	defer func() {
		if err != nil {
			_ = os.RemoveAll(release)
		}
	}()
	if live := s.CurrentReleaseDir(job.Project); live != "" {
		for _, d := range job.Docs {
			src := filepath.Join(live, d.Slug())
			if slices.Contains(job.Targets, d) || !isDir(src) {
				continue
			}
			if err := copyTree(src, filepath.Join(release, d.Slug())); err != nil {
				return "", fmt.Errorf("carrying over %s: %w", d.Path, err)
			}
		}
	}
	if err := os.Chown(release, s.Cfg.ContainerUID, s.Cfg.ContainerUID); err != nil {
		return "", err
	}
	data, err := s.DataDir(job.Project)
	if err != nil {
		return "", err
	}
	if job.Timeout == 0 {
		secs, err := units.ParseDuration(s.Cfg.DefaultJobTimeout)
		if err != nil {
			return "", err
		}
		job.Timeout = time.Duration(secs) * time.Second
	}
	out, err := core.OpenLog(job.LogPath)
	if err != nil {
		return "", err
	}
	defer out.Close()

	id, err := s.Docker.Start(ctx, docker.Spec{
		Project: job.Project, Kind: docker.KindRender, Image: job.Image,
		Command: []string{"sh", "-c", renderScript(job.Targets)}, Env: job.Env,
		Mounts: map[string]string{data: "/data", release: "/out"},
		Memory: s.Cfg.DefaultJobMemory, CPUs: s.Cfg.JobCPUs,
	})
	if err != nil {
		return "", err
	}
	if job.OnStart != nil {
		job.OnStart(id)
	}
	result, err := docker.RunToEnd(ctx, s.Docker, id, out, time.Now().Add(job.Timeout), time.Time{})
	if err != nil {
		return "", err
	}
	if !result.OK() {
		e := &RenderError{TimedOut: result.TimedOut}
		switch {
		case result.TimedOut:
			e.Reason = "timed out"
		case result.ExitCode == nil:
			e.Reason = "the container disappeared"
		default:
			e.Reason = fmt.Sprintf("exit code %d", *result.ExitCode)
		}
		return "", e
	}
	removed, err := settle(release)
	if err != nil {
		return "", err
	}
	if len(removed) > 0 {
		core.Logf(job.LogPath, "note: left out %d entries that aren't files or that link to something outside the reports, e.g. %s",
			len(removed), removed[0])
	}
	if err := writeIndex(release, job.Project, job.Docs); err != nil {
		return "", err
	}
	for _, d := range job.Targets {
		if err := s.snapshot(release, d, job); err != nil {
			return "", fmt.Errorf("keeping a version of %s: %w", d.Path, err)
		}
	}
	return release, nil
}

// settle makes what a render container left behind safe to read, copy and serve.
// Project code wrote it, and both the control plane (which is root) and the static
// container (which has all projects' reports) would follow its symbolic links
// anywhere. So links are only kept if they stay inside the release, and nothing
// else that isn't a file or a directory. It returns what it removed.
func settle(release string) (removed []string, err error) {
	root, err := os.OpenRoot(release)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	err = filepath.WalkDir(release, func(p string, e fs.DirEntry, err error) error {
		if err != nil || e.IsDir() || e.Type().IsRegular() {
			return err
		}
		rel, err := filepath.Rel(release, p)
		if err != nil {
			return err
		}
		if e.Type()&fs.ModeSymlink != 0 {
			if _, err := root.Stat(rel); err == nil {
				return nil
			}
		}
		removed = append(removed, rel)
		return root.Remove(rel)
	})
	return removed, err
}

// replaceFile writes a new file, instead of following a link that may be there.
func replaceFile(name, text string) error {
	if err := os.RemoveAll(name); err != nil {
		return err
	}
	return os.WriteFile(name, []byte(text), 0o644)
}

// ownIndex reports whether the index page is one that a render produced.
func ownIndex(index string) bool {
	f, err := os.Open(index)
	if err != nil {
		return false
	}
	defer f.Close()
	start := make([]byte, 1024) // ours has the marker right at the beginning
	n, _ := io.ReadFull(f, start)
	return !strings.Contains(string(start[:n]), indexMarker)
}

// writeIndex adds an index page unless the render produced its own (e.g. a
// Quarto website).
func writeIndex(release, project string, docs []manifest.Doc) error {
	index := filepath.Join(release, "index.html")
	if ownIndex(index) {
		return nil
	}
	esc := html.EscapeString
	var body strings.Builder
	if len(docs) == 1 {
		target := esc(docs[0].Slug() + "/" + docs[0].EntryFile())
		fmt.Fprintf(&body, `<meta http-equiv="refresh" content="0; url=%s"><a href="%[1]s">%[1]s</a>`, target)
	} else {
		fmt.Fprintf(&body, "<h1>%s</h1><ul>", esc(project))
		for _, d := range docs {
			if isDir(filepath.Join(release, d.Slug())) {
				fmt.Fprintf(&body, `<li><a href="%s/%s">%s</a></li>`, esc(d.Slug()), esc(d.EntryFile()), esc(d.Path))
			}
		}
		body.WriteString("</ul>")
	}
	page := fmt.Sprintf(`<!doctype html>%s<html><head><meta charset="utf-8"><title>%s</title></head><body>%s</body></html>`+"\n",
		indexMarker, esc(project), body.String())
	return replaceFile(index, page)
}

// ---- publishing ----------------------------------------------------------------------

func (s *Service) projectDir(project string) string {
	return filepath.Join(s.Cfg.SitesDir(), project)
}

func (s *Service) releasesDir(project string) string {
	return filepath.Join(s.projectDir(project), "releases")
}

// CurrentRelease is the id of the published release, "" if there is none.
func (s *Service) CurrentRelease(project string) string {
	target, err := os.Readlink(filepath.Join(s.projectDir(project), "current"))
	if err != nil {
		return ""
	}
	return filepath.Base(target)
}

// CurrentReleaseDir is the directory of the published release, "" if there is none.
func (s *Service) CurrentReleaseDir(project string) string {
	if id := s.CurrentRelease(project); id != "" {
		return filepath.Join(s.releasesDir(project), id)
	}
	return ""
}

// ReleaseDir is where the release with this id is, "" if it doesn't exist.
func (s *Service) ReleaseDir(project, id string) string {
	if dir := filepath.Join(s.releasesDir(project), id); isDir(dir) {
		return dir
	}
	return ""
}

// Published reports whether the live release has this report.
func (s *Service) Published(project string, d manifest.Doc) bool {
	live := s.CurrentReleaseDir(project)
	if live == "" {
		return false
	}
	_, err := os.Stat(filepath.Join(live, d.Slug(), d.EntryFile()))
	return err == nil
}

// Publish atomically makes the release the one that is served.
func (s *Service) Publish(project, release string) error {
	base := s.projectDir(project)
	tmp := filepath.Join(base, fmt.Sprintf(".current-%d", time.Now().UnixNano()))
	if err := os.Symlink(filepath.Join("releases", filepath.Base(release)), tmp); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(base, "current"))
}

// PruneReleases deletes all but the newest releases. The live one always stays.
func (s *Service) PruneReleases(project string) error {
	entries, err := os.ReadDir(s.releasesDir(project))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	modified := map[string]time.Time{}
	var ids []string
	for _, e := range entries {
		if info, err := e.Info(); err == nil {
			modified[e.Name()] = info.ModTime()
			ids = append(ids, e.Name())
		}
	}
	slices.SortFunc(ids, func(a, b string) int { return modified[b].Compare(modified[a]) })
	current := s.CurrentRelease(project)
	for i, id := range ids {
		if i >= s.Cfg.KeepDeployments && id != current {
			err = errors.Join(err, os.RemoveAll(filepath.Join(s.releasesDir(project), id)))
		}
	}
	return err
}

// Unpublish removes everything that was ever rendered for the project.
func (s *Service) Unpublish(project string) error { return os.RemoveAll(s.projectDir(project)) }

// ---- history ------------------------------------------------------------------------------

const timestamp = "2006-01-02T15:04:05-07:00"

type meta struct {
	RenderedAt string `json:"rendered_at"`
	Trigger    string `json:"trigger"`
	Commit     string `json:"commit"`
	RunID      *int64 `json:"run_id"`
	Entry      string `json:"entry"`
}

// Version is a previous render of a report.
type Version struct {
	RenderedAt time.Time
	Trigger    string
	Commit     string
	RunID      int64 // 0 if it was rendered at a deployment
	URL        string
}

func (s *Service) historyDir(project string, d manifest.Doc) string {
	return filepath.Join(s.projectDir(project), "history", d.Slug())
}

func (s *Service) snapshot(release string, d manifest.Doc, job Job) error {
	now := time.Now().In(s.Cfg.Location())
	stamp := now.Format("20060102-150405")
	m := meta{RenderedAt: now.Format(timestamp), Trigger: job.Trigger, Commit: job.Commit[:min(12, len(job.Commit))],
		Entry: d.EntryFile()}
	if job.RunID != 0 {
		stamp += fmt.Sprintf("-r%d", job.RunID)
		m.RunID = &job.RunID
	}
	dir := s.historyDir(job.Project, d)
	dest := filepath.Join(dir, stamp)
	if err := os.RemoveAll(dest); err != nil {
		return err
	}
	src := filepath.Join(release, d.Slug())
	if info, err := os.Lstat(src); err != nil {
		return err
	} else if !info.IsDir() {
		return errors.New("the render replaced its output directory with something else")
	}
	if err := copyTree(src, dest); err != nil {
		return err
	}
	raw, err := json.Marshal(m)
	if err != nil {
		return err
	}
	if err := replaceFile(filepath.Join(dest, "_meta.json"), string(raw)); err != nil {
		return err
	}
	for i, name := range versionNames(dir) {
		if i >= s.Cfg.KeepReportVersions {
			err = errors.Join(err, os.RemoveAll(filepath.Join(dir, name)))
		}
	}
	return err
}

// versionNames lists the directories of a report's history, newest first.
func versionNames(dir string) []string {
	entries, _ := os.ReadDir(dir) // sorted by name, which starts with the time
	names := make([]string, 0, len(entries))
	for _, e := range slices.Backward(entries) {
		names = append(names, e.Name())
	}
	return names
}

// Versions lists the previous renders of a report, newest first.
func (s *Service) Versions(project string, d manifest.Doc) []Version {
	dir := s.historyDir(project, d)
	var out []Version
	for _, name := range versionNames(dir) {
		raw, err := os.ReadFile(filepath.Join(dir, name, "_meta.json"))
		if err != nil {
			continue
		}
		var m meta
		if json.Unmarshal(raw, &m) != nil {
			continue
		}
		at, err := time.Parse(timestamp, m.RenderedAt)
		if err != nil {
			continue
		}
		v := Version{RenderedAt: at, Trigger: m.Trigger, Commit: m.Commit,
			URL: "/docs/" + project + "/_history/" + d.Slug() + "/" + name + "/" + m.Entry}
		if m.RunID != nil {
			v.RunID = *m.RunID
		}
		out = append(out, v)
	}
	return out
}

// ---- files ------------------------------------------------------------------------------------

func isDir(p string) bool {
	info, err := os.Stat(p)
	return err == nil && info.IsDir()
}

// copyTree copies a directory. Symbolic links stay links, and modification times
// are kept, so browsers' caches stay valid for reports that are carried over.
func copyTree(src, dst string) error {
	return filepath.WalkDir(src, func(p string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		switch {
		case e.IsDir():
			return os.MkdirAll(target, 0o755)
		case e.Type()&fs.ModeSymlink != 0:
			link, err := os.Readlink(p)
			if err != nil {
				return err
			}
			return os.Symlink(link, target)
		case !e.Type().IsRegular():
			return nil
		}
		return copyFile(p, target)
	})
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, info.Mode().Perm())
	if err != nil {
		return err
	}
	if _, err := out.ReadFrom(in); err != nil {
		return errors.Join(err, out.Close())
	}
	if err := out.Close(); err != nil {
		return err
	}
	return os.Chtimes(dst, info.ModTime(), info.ModTime())
}
