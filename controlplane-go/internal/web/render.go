package web

import (
	"bytes"
	"embed"
	"fmt"
	"html/template"
	"io/fs"
	"strings"
	"time"

	"minihost/internal/site"
	"minihost/internal/store"
	"minihost/internal/units"
)

//go:embed templates/*.html
var templateFS embed.FS

// templates maps a page's file name to the page within base.html. Files that
// start with "_" are parts used by several pages; those that define a part of the
// same name can be rendered on their own.
var templates = parseTemplates()

func parseTemplates() map[string]*template.Template {
	base := template.Must(template.New("").Funcs(funcs).ParseFS(templateFS, "templates/base.html", "templates/_*.html"))
	out := map[string]*template.Template{}
	files, err := fs.Glob(templateFS, "templates/[a-z]*.html")
	if err != nil {
		panic(err)
	}
	for _, f := range files {
		if name := strings.TrimPrefix(f, "templates/"); name != "base.html" {
			out[name] = template.Must(template.Must(base.Clone()).ParseFS(templateFS, f))
		}
	}
	out["parts"] = base
	return out
}

// button is the data of the "button" part: a form with nothing but a button.
type button struct{ CSRF, Action, Label, Class, Confirm string }

var funcs = template.FuncMap{
	"button": func(csrf, action, label, class, confirm string) button {
		return button{csrf, action, label, class, confirm}
	},
	"badge": func(status string) template.HTML {
		s := template.HTMLEscapeString(status)
		return template.HTML(`<span class="badge s-` + s + `">` + strings.ReplaceAll(s, "_", " ") + `</span>`)
	},
	"ago": func(t store.Time) string {
		if t.IsZero() {
			return "never"
		}
		d := time.Since(t.Time)
		if d < 0 {
			return "in " + units.Format(-d)
		}
		return units.Format(d) + " ago"
	},
	"ts": func(t store.Time) string {
		if t.IsZero() {
			return "–"
		}
		return t.UTC().Format("2006-01-02 15:04:05") + " UTC"
	},
	"took": func(start, end store.Time) string {
		if start.IsZero() {
			return "–"
		}
		if end.IsZero() {
			end = store.Now()
		}
		return units.Format(end.Sub(start.Time))
	},
	"seconds": units.FormatSeconds,
	"join":    func(words []string, sep string) string { return strings.Join(words, sep) },
	"plural": func(n int) string {
		if n == 1 {
			return ""
		}
		return "s"
	},
	"upto": func(from, to int) []int {
		var out []int
		for i := from; i <= to; i++ {
			out = append(out, i)
		}
		return out
	},
	"shorten": shorten,
	"prefix":  func(s string, n int) string { return s[:min(n, len(s))] },
}

// shorten cuts a text at a word boundary to about n characters.
func shorten(text store.Text, n int) string {
	r := []rune(string(text))
	if len(r) <= n+5 {
		return string(text)
	}
	cut := string(r[:n-3])
	if i := strings.LastIndexByte(cut, ' '); i >= 0 {
		cut = cut[:i]
	}
	return cut + "..."
}

// page is what every page needs; the data of each page embeds it.
type page struct {
	User       *store.User
	CSRF       string
	PublicSite bool
	Path       string
	// Main starts the addresses of the control plane's pages: "" except on a
	// project's host name.
	Main string
}

func (q *req) page() page {
	p := page{User: q.user, CSRF: q.csrf(), PublicSite: q.site == site.Public, Path: q.r.URL.Path}
	if q.hostProject != "" {
		p.Main = q.base()
	}
	return p
}

// UsersPage reports whether the "Users" entry of the menu is the current one.
func (p page) UsersPage() bool { return strings.HasPrefix(p.Path, "/users") }

func (q *req) render(status int, name string, data any) error {
	return q.execute(status, templates[name], "base.html", data)
}

// renderPart renders a part on its own, for htmx.
func (q *req) renderPart(name string, data any) error {
	return q.execute(200, templates["parts"], name, data)
}

func (q *req) execute(status int, t *template.Template, name string, data any) error {
	if t == nil {
		return fmt.Errorf("no such template: %s", name)
	}
	var b bytes.Buffer
	if err := t.ExecuteTemplate(&b, name, data); err != nil {
		return err
	}
	q.w.Header().Set("Content-Type", "text/html; charset=utf-8")
	q.w.WriteHeader(status)
	_, _ = q.w.Write(b.Bytes())
	return nil
}

func (q *req) message(status int, title, text string) error {
	return q.render(status, "message.html", struct {
		page
		Title, Message string
	}{q.page(), title, text})
}
