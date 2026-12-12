// Package manifest parses and validates platform.toml, the per-repo project
// manifest. The validated manifest has all defaults filled in; it is stored as
// JSON on each deployment, so a rollback uses the old one.
package manifest

import (
	"errors"
	"fmt"
	"maps"
	"math"
	"os"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"

	"minihost/internal/config"
	"minihost/internal/cron"
	"minihost/internal/units"
)

const File = "platform.toml"

var (
	// NameRE is what project and job names look like.
	NameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
	// EnvKeyRE is what names of environment variables and secrets look like.
	EnvKeyRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

// Error is a problem in platform.toml, described for its author.
type Error struct{ msg string }

func (e *Error) Error() string { return e.msg }

func errorf(format string, args ...any) error { return &Error{fmt.Sprintf(format, args...)} }

// Manifest is a validated platform.toml.
type Manifest struct {
	Runtime string            `json:"runtime"` // r | python
	App     *App              `json:"app"`
	Docs    []Doc             `json:"docs"`
	Jobs    []Job             `json:"jobs"`
	Env     map[string]string `json:"env"`
}

// App is the [app] table.
type App struct {
	Entrypoint  *string  `json:"entrypoint"`
	Command     []string `json:"command"`
	Port        int      `json:"port"`
	IdleTimeout int      `json:"idle_timeout"` // seconds
	Memory      string   `json:"memory"`
	// ForwardAccessToken sends the viewer's single sign-on access token to the
	// app in X-Platform-Access-Token.
	ForwardAccessToken bool `json:"forward_access_token"`
}

// Job is a [[jobs]] entry.
type Job struct {
	Name            string   `json:"name"`
	Command         []string `json:"command"`
	Schedule        *string  `json:"schedule"`
	Timeout         int      `json:"timeout"` // seconds
	Memory          string   `json:"memory"`
	RenderDocsAfter bool     `json:"render_docs_after"`
}

// DeployDocs are the reports rendered at deploy time.
func (m *Manifest) DeployDocs() []Doc {
	var out []Doc
	for _, d := range m.Docs {
		if d.RenderOnDeploy {
			out = append(out, d)
		}
	}
	return out
}

// Doc returns the report with this path, nil if there is none.
func (m *Manifest) Doc(path string) *Doc {
	if m == nil {
		return nil
	}
	for i := range m.Docs {
		if m.Docs[i].Path == path {
			return &m.Docs[i]
		}
	}
	return nil
}

type table = map[string]any

func checkKeys(t table, where string, allowed ...string) error {
	var unknown []string
	for k := range t {
		if !slices.Contains(allowed, k) {
			unknown = append(unknown, k)
		}
	}
	if len(unknown) == 0 {
		return nil
	}
	slices.Sort(unknown)
	return errorf("%s: unknown key(s) %s", where, strings.Join(unknown, ", "))
}

func relPath(value any, where string) (string, error) {
	s, ok := value.(string)
	s = strings.TrimSpace(s)
	if !ok || s == "" {
		return "", errorf("%s: must be a non-empty relative path", where)
	}
	if strings.HasPrefix(s, "/") || slices.Contains(strings.Split(s, "/"), "..") {
		return "", errorf("%s: must be relative to the repo root without '..' ('%s')", where, value)
	}
	return path.Clean(s), nil
}

func command(value any, where string) ([]string, error) {
	switch v := value.(type) {
	case string:
		if strings.TrimSpace(v) != "" {
			return []string{"sh", "-c", v}, nil
		}
	case []any:
		out := make([]string, 0, len(v))
		for _, x := range v {
			if s, ok := x.(string); ok {
				out = append(out, s)
			}
		}
		if len(v) > 0 && len(out) == len(v) {
			return out, nil
		}
	}
	return nil, errorf("%s: must be a non-empty string or list of strings", where)
}

func duration(t table, key, def, where string) (int, error) {
	value, ok := t[key]
	if !ok {
		value = def
	}
	switch value.(type) {
	case string, int64:
	default:
		return 0, errorf("%s: must be a duration such as \"30m\" or a number of seconds", where)
	}
	n, err := units.ParseDuration(fmt.Sprint(value))
	if err != nil {
		return 0, errorf("%s: %v", where, err)
	}
	return n, nil
}

func memory(t table, key, def, where string) (string, error) {
	value, ok := t[key]
	if !ok {
		value = def
	}
	s, err := units.ParseMemory(fmt.Sprint(value))
	if err != nil {
		return "", errorf("%s: %v", where, err)
	}
	return s, nil
}

func boolean(t table, key string, def bool, where string) (bool, error) {
	value, ok := t[key]
	if !ok {
		return def, nil
	}
	b, ok := value.(bool)
	if !ok {
		return false, errorf("%s: must be true or false", where)
	}
	return b, nil
}

// tables reads an array of tables. A single table is accepted if single is set.
func tables(value any, name string, single bool) ([]table, error) {
	switch v := value.(type) {
	case nil:
		return nil, nil
	case []table:
		return v, nil
	case table:
		if single {
			return []table{v}, nil
		}
	case []any:
		out := make([]table, 0, len(v))
		for i, x := range v {
			t, ok := x.(table)
			if !ok {
				return nil, errorf("[[%s]] #%d: must be a table", name, i+1)
			}
			out = append(out, t)
		}
		return out, nil
	}
	return nil, errorf("[[%s]] must be an array of tables", name)
}

// envValue writes a TOML scalar the way it should appear in the environment.
func envValue(value any) (string, bool) {
	switch v := value.(type) {
	case string:
		return v, true
	case bool:
		return strconv.FormatBool(v), true
	case int64:
		return strconv.FormatInt(v, 10), true
	case float64:
		switch {
		case math.IsNaN(v):
			return "nan", true
		case math.IsInf(v, 0):
			return strings.TrimPrefix(strings.ToLower(strconv.FormatFloat(v, 'g', -1, 64)), "+"), true
		}
		if a := math.Abs(v); a != 0 && (a < 1e-4 || a >= 1e16) {
			return strconv.FormatFloat(v, 'e', -1, 64), true
		}
		s := strconv.FormatFloat(v, 'f', -1, 64)
		if !strings.Contains(s, ".") {
			s += ".0"
		}
		return s, true
	}
	return "", false
}

// Parse validates the text of a platform.toml. Whether the files it names exist
// is checked by Load.
func Parse(text string, cfg *config.Config) (*Manifest, error) {
	var raw table
	if _, err := toml.Decode(text, &raw); err != nil {
		msg := err.Error()
		var perr toml.ParseError
		if errors.As(err, &perr) {
			msg = strings.TrimPrefix(perr.Error(), "toml: ")
		}
		return nil, errorf("%s is not valid TOML: %s", File, msg)
	}
	return validate(raw, cfg)
}

func validate(raw table, cfg *config.Config) (*Manifest, error) {
	if err := checkKeys(raw, File, "name", "runtime", "app", "docs", "jobs", "env"); err != nil {
		return nil, err
	}
	m := &Manifest{Docs: []Doc{}, Jobs: []Job{}, Env: map[string]string{}}
	m.Runtime, _ = raw["runtime"].(string)
	if m.Runtime != "r" && m.Runtime != "python" {
		return nil, errorf("runtime: must be \"r\" or \"python\"")
	}
	for _, step := range []func(*Manifest, table, *config.Config) error{readApp, readDocs, readJobs, readEnv} {
		if err := step(m, raw, cfg); err != nil {
			return nil, err
		}
	}
	if m.App == nil && len(m.Docs) == 0 && len(m.Jobs) == 0 {
		return nil, errorf("platform.toml declares nothing to run: add [app], [[docs]] or [[jobs]]")
	}
	return m, nil
}

func readApp(m *Manifest, raw table, cfg *config.Config) (err error) {
	value, ok := raw["app"]
	if !ok {
		return nil
	}
	t, ok := value.(table)
	if !ok {
		return errorf("[app] must be a table")
	}
	if err := checkKeys(t, "[app]", "entrypoint", "command", "port", "idle_timeout", "memory",
		"forward_access_token"); err != nil {
		return err
	}
	entrypoint, hasEntrypoint := t["entrypoint"]
	cmd, hasCommand := t["command"]
	if !hasEntrypoint && !hasCommand {
		return errorf("[app]: set either entrypoint (Shiny) or command")
	}
	app := &App{Port: 3838}
	if value, ok := t["port"]; ok {
		port, ok := value.(int64)
		if !ok || port < 1 || port > 65535 {
			return errorf("[app] port: must be an integer between 1 and 65535")
		}
		app.Port = int(port)
	}
	if hasEntrypoint {
		p, err := relPath(entrypoint, "[app] entrypoint")
		if err != nil {
			return err
		}
		app.Entrypoint = &p
	}
	if hasCommand {
		if app.Command, err = command(cmd, "[app] command"); err != nil {
			return err
		}
	}
	if app.IdleTimeout, err = duration(t, "idle_timeout", cfg.DefaultIdleTimeout, "[app] idle_timeout"); err != nil {
		return err
	}
	if app.Memory, err = memory(t, "memory", cfg.DefaultAppMemory, "[app] memory"); err != nil {
		return err
	}
	if app.ForwardAccessToken, err = boolean(t, "forward_access_token", false, "[app] forward_access_token"); err != nil {
		return err
	}
	m.App = app
	return nil
}

func readDocs(m *Manifest, raw table, _ *config.Config) error {
	docs, err := tables(raw["docs"], "docs", true)
	if err != nil {
		return err
	}
	slugs := map[string]string{}
	for i, t := range docs {
		where := fmt.Sprintf("[[docs]] #%d", i+1)
		if err := checkKeys(t, where, "path", "render_on_deploy"); err != nil {
			return err
		}
		var d Doc
		if d.Path, err = relPath(t["path"], where+" path"); err != nil {
			return err
		}
		kind, err := d.Kind()
		if err != nil {
			return errorf("%s path: use a .qmd, .md, .Rmd, .ipynb or marimo .py file, or a Quarto project directory ('%s')",
				where, d.Path)
		}
		if kind == RMarkdown && m.Runtime != "r" {
			return errorf("%s: R Markdown (%s) needs runtime = \"r\"", where, d.Path)
		}
		if kind == Marimo && m.Runtime != "python" {
			return errorf("%s: marimo notebooks (%s) need runtime = \"python\"", where, d.Path)
		}
		if other, ok := slugs[d.Slug()]; ok {
			return errorf("%s: '%s' and '%s' would publish to the same folder; rename one", where, d.Path, other)
		}
		slugs[d.Slug()] = d.Path
		if d.RenderOnDeploy, err = boolean(t, "render_on_deploy", true, where+" render_on_deploy"); err != nil {
			return err
		}
		m.Docs = append(m.Docs, d)
	}
	return nil
}

func readJobs(m *Manifest, raw table, cfg *config.Config) error {
	jobs, err := tables(raw["jobs"], "jobs", false)
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	for i, t := range jobs {
		where := fmt.Sprintf("[[jobs]] #%d", i+1)
		if err := checkKeys(t, where, "name", "command", "schedule", "timeout", "memory", "render_docs_after"); err != nil {
			return err
		}
		var j Job
		j.Name, _ = t["name"].(string)
		if !NameRE.MatchString(j.Name) {
			return errorf("%s name: lowercase letters, digits and dashes only", where)
		}
		if seen[j.Name] {
			return errorf("%s: duplicate job name '%s'", where, j.Name)
		}
		seen[j.Name] = true
		cmd, ok := t["command"]
		if !ok {
			return errorf("%s (%s): command is required", where, j.Name)
		}
		if value, ok := t["schedule"]; ok {
			expr, ok := value.(string)
			if !ok {
				return errorf("%s (%s) schedule: must be a cron string", where, j.Name)
			}
			if _, err := cron.Parse(expr, cfg.Location()); err != nil {
				return errorf("invalid cron schedule '%s': %v", expr, err)
			}
			j.Schedule = &expr
		}
		if j.Command, err = command(cmd, where+" command"); err != nil {
			return err
		}
		if j.Timeout, err = duration(t, "timeout", cfg.DefaultJobTimeout, where+" timeout"); err != nil {
			return err
		}
		if j.Memory, err = memory(t, "memory", cfg.DefaultJobMemory, where+" memory"); err != nil {
			return err
		}
		if j.RenderDocsAfter, err = boolean(t, "render_docs_after", false, where+" render_docs_after"); err != nil {
			return err
		}
		m.Jobs = append(m.Jobs, j)
	}
	return nil
}

func readEnv(m *Manifest, raw table, _ *config.Config) error {
	value, ok := raw["env"]
	if !ok {
		return nil
	}
	env, ok := value.(table)
	if !ok {
		return errorf("[env] must be a table")
	}
	for _, k := range slices.Sorted(maps.Keys(env)) {
		if !EnvKeyRE.MatchString(k) {
			return errorf("[env]: invalid variable name '%s'", k)
		}
		if m.Env[k], ok = envValue(env[k]); !ok {
			return errorf("[env] %s: must be a scalar value", k)
		}
	}
	return nil
}

// Load reads and validates platform.toml in a checked-out repository and checks
// that the files it names exist. Symbolic links only count if they stay inside the
// repository: its author must not get to see the control plane's own files.
func Load(dir string, cfg *config.Config) (*Manifest, error) {
	repo, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer repo.Close()
	text, err := repo.ReadFile(File)
	if errors.Is(err, os.ErrNotExist) {
		return nil, errorf("%s not found in repository root", File)
	} else if err != nil {
		return nil, err
	}
	m, err := Parse(string(text), cfg)
	if err != nil {
		return nil, err
	}
	if m.App != nil && m.App.Entrypoint != nil {
		if _, err := repo.Stat(*m.App.Entrypoint); err != nil {
			return nil, errorf("[app] entrypoint '%s' does not exist in the repo", *m.App.Entrypoint)
		}
	}
	for _, d := range m.Docs {
		info, err := repo.Stat(d.Path)
		if err != nil {
			return nil, errorf("[[docs]] path '%s' does not exist in the repo", d.Path)
		}
		if info.IsDir() != d.IsDir() {
			return nil, errorf("[[docs]] path '%s': expected a file with a known extension or a Quarto project directory", d.Path)
		}
		if kind, _ := d.Kind(); kind == Marimo {
			src, err := repo.ReadFile(d.Path)
			if err != nil {
				return nil, err
			}
			if !strings.Contains(string(src), "marimo.App") {
				return nil, errorf("[[docs]] path '%s' is a .py file but not a marimo notebook", d.Path)
			}
		}
	}
	return m, nil
}
