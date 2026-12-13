package web

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"minihost/internal/apps"
	"minihost/internal/auth"
	"minihost/internal/coretest"
	"minihost/internal/crypt"
	"minihost/internal/deploy"
	"minihost/internal/docker/dockertest"
	"minihost/internal/jobs"
	"minihost/internal/reports"
	"minihost/internal/store"
)

var must = coretest.Must

const testPassword = "password123"

var testHash = func() store.Text {
	h, err := crypt.HashPassword(testPassword)
	if err != nil {
		panic(err)
	}
	return store.Text(h)
}()

// platform is a whole control plane on a fake Docker.
type platform struct {
	*Server
	t      *testing.T
	docker *dockertest.Engine
}

func newPlatform(t *testing.T) *platform {
	t.Helper()
	c, engine := coretest.New(t)
	a, r := apps.New(c), &reports.Service{Core: c}
	j := jobs.New(c, r)
	d := deploy.New(c, a, j, r)
	d.Build = func(context.Context, string, string, string, string, string) error { return nil }
	s := New(c, a, j, d, r)
	p := &platform{s, t, engine}
	t.Cleanup(p.settle) // background work must not outlive the database
	return p
}

// settle waits until no deployment or run is active.
func (p *platform) settle() {
	p.t.Helper()
	coretest.Eventually(p.t, "background work ends", func() bool {
		var n int
		must(p.t, p.DB.Get(&n, `SELECT (SELECT count(*) FROM deployments WHERE status NOT IN ('success', 'failed'))
			+ (SELECT count(*) FROM runs WHERE status IN ('queued', 'running'))`))
		return n == 0
	})
}

// staying makes containers run until they are killed.
func staying(*dockertest.Container) (string, int, bool) { return "working\n", 0, true }

func (p *platform) user(name string, change ...func(u *store.User)) *store.User {
	p.t.Helper()
	u := &store.User{Username: name, PasswordHash: testHash, AuthSource: store.AuthLocal}
	for _, fn := range change {
		fn(u)
	}
	must(p.t, store.InsertUser(p.DB, u))
	return u
}

func isAdmin(u *store.User)     { u.IsAdmin = true }
func isPublisher(u *store.User) { u.IsPublisher = true }

func (p *platform) project(name, manifest string, change ...func(p *store.Project)) *store.Project {
	p.t.Helper()
	proj := coretest.Project(p.t, p.Core, name, manifest)
	p.update(proj, change...)
	return proj
}

func (p *platform) update(proj *store.Project, change ...func(p *store.Project)) {
	p.t.Helper()
	for _, fn := range change {
		fn(proj)
		must(p.t, store.UpdateProject(p.DB, proj))
	}
}

func forAll(p *store.Project)     { p.Visibility = store.VisibleToAll }
func onInternet(p *store.Project) { p.Internet = true }

func (p *platform) grant(u *store.User, proj *store.Project, role string) {
	p.t.Helper()
	must(p.t, store.SetGrant(p.DB, u.ID, proj.ID, role))
}

func (p *platform) token(u *store.User) string {
	p.t.Helper()
	plain, err := auth.CreateToken(p.DB, u.ID, "test", 0)
	must(p.t, err)
	return plain
}

// answer is a response with its body.
type answer struct {
	t      *testing.T
	Status int
	Header http.Header
	Body   string
}

func (a answer) Location() string { return a.Header.Get("Location") }

func (a answer) want(status int) answer {
	a.t.Helper()
	if a.Status != status {
		a.t.Fatalf("status %d, not %d (Location %q): %s", a.Status, status, a.Location(), a.Body)
	}
	return a
}

func (a answer) has(parts ...string) answer {
	a.t.Helper()
	for _, s := range parts {
		if !strings.Contains(a.Body, s) {
			a.t.Errorf("%q is missing in: %s", s, a.Body)
		}
	}
	return a
}

func (a answer) lacks(parts ...string) answer {
	a.t.Helper()
	for _, s := range parts {
		if strings.Contains(a.Body, s) {
			a.t.Errorf("%q should not be in: %s", s, a.Body)
		}
	}
	return a
}

func (a answer) goesTo(location string) answer {
	a.t.Helper()
	if a.Location() != location {
		a.t.Fatalf("redirected to %q, not %q (status %d): %s", a.Location(), location, a.Status, a.Body)
	}
	return a
}

func (a answer) json() map[string]any {
	a.t.Helper()
	var v map[string]any
	if err := json.Unmarshal([]byte(a.Body), &v); err != nil {
		a.t.Fatalf("%v: %s", err, a.Body)
	}
	return v
}

// at follows keys (string) and indexes (int) into decoded JSON.
func at(v any, path ...any) any {
	for _, k := range path {
		switch k := k.(type) {
		case string:
			m, _ := v.(map[string]any)
			v = m[k]
		case int:
			l, _ := v.([]any)
			if k >= len(l) {
				return nil
			}
			v = l[k]
		}
	}
	return v
}

// browser keeps cookies; it doesn't follow redirects.
type browser struct {
	p       *platform
	base    string
	cookies map[string]string
	header  http.Header // sent with every request
}

func (p *platform) browser(base string) *browser {
	return &browser{p: p, base: base, cookies: map[string]string{}, header: http.Header{"Accept": {"text/html,application/xhtml+xml"}}}
}

func (b *browser) do(method, target, contentType, body string, headers ...string) answer {
	b.p.t.Helper()
	if !strings.HasPrefix(target, "http") {
		target = b.base + target
	}
	r := httptest.NewRequest(method, target, strings.NewReader(body))
	r.Header = b.header.Clone()
	if contentType != "" {
		r.Header.Set("Content-Type", contentType)
	}
	for name, value := range b.cookies {
		r.AddCookie(&http.Cookie{Name: name, Value: value})
	}
	for i := 0; i < len(headers); i += 2 {
		r.Header.Set(headers[i], headers[i+1])
	}
	w := httptest.NewRecorder()
	b.p.ServeHTTP(w, r)
	res := w.Result()
	for _, c := range res.Cookies() {
		if c.MaxAge < 0 {
			delete(b.cookies, c.Name)
		} else {
			b.cookies[c.Name] = c.Value
		}
	}
	raw, _ := io.ReadAll(res.Body)
	return answer{b.p.t, res.StatusCode, res.Header, string(raw)}
}

func (b *browser) get(path string, headers ...string) answer {
	b.p.t.Helper()
	return b.do("GET", path, "", "", headers...)
}

var csrfField = regexp.MustCompile(`name="csrf" value="([^"]+)"`)

func (b *browser) csrf() string { return b.csrfOf(sessionCookie) }

func (b *browser) csrfOf(cookie string) string {
	b.p.t.Helper()
	r, _ := http.NewRequest("GET", b.base, nil)
	r.AddCookie(&http.Cookie{Name: cookie, Value: b.cookies[cookie]})
	s, _ := b.p.readSession(r)
	return s.CSRF
}

// post sends a form ("name", "value", ...) with the CSRF token.
func (b *browser) post(path string, fields ...string) answer {
	b.p.t.Helper()
	form := url.Values{"csrf": {b.csrf()}}
	for i := 0; i < len(fields); i += 2 {
		form.Add(fields[i], fields[i+1])
	}
	return b.do("POST", path, "application/x-www-form-urlencoded", form.Encode())
}

const home = "http://minihost.test"

// as is a browser in which name is logged in with a password.
func (p *platform) as(name string) *browser {
	p.t.Helper()
	b := p.browser(home)
	b.get("/login?local=1").want(200)
	b.post("/login", "username", name, "password", testPassword, "next", "/").want(303).goesTo("/")
	return b
}

// api is a client that sends JSON with a token.
func (p *platform) api(token string) *browser {
	b := p.browser(home)
	b.header = http.Header{"Authorization": {"Bearer " + token}}
	return b
}

func (b *browser) send(method, path, body string) answer {
	b.p.t.Helper()
	return b.do(method, path, "application/json", body)
}

const (
	emptyManifest  = `{"runtime":"r","app":null,"docs":[],"jobs":[],"env":{}}`
	reportManifest = `{"runtime":"r","app":null,"jobs":[],"env":{},"docs":[{"path":"report.qmd","render_on_deploy":true}]}`
	jobManifest    = `{"runtime":"python","app":null,"docs":[],"env":{},"jobs":[{"name":"etl","command":["python","etl.py"],` +
		`"schedule":"0 2 * * *","timeout":600,"memory":"1g","render_docs_after":false}]}`
	appManifest = `{"runtime":"r","docs":[],"jobs":[],"env":{},"app":{"entrypoint":"app.R","command":null,"port":3838,` +
		`"idle_timeout":1800,"memory":"2g","forward_access_token":false}}`
)

func (p *platform) reportJob(proj *store.Project) *store.Job {
	p.t.Helper()
	j := &store.Job{ProjectID: proj.ID, Kind: store.KindReport, Name: "report:x", DocPath: "report.qmd", CommandJSON: "[]",
		TimeoutSeconds: 600, Memory: "1g", Enabled: true}
	must(p.t, store.SaveJob(p.DB, j))
	return j
}

func (p *platform) etlJob(proj *store.Project) *store.Job {
	p.t.Helper()
	j := &store.Job{ProjectID: proj.ID, Kind: store.KindCommand, Name: "etl", Schedule: "0 2 * * *", TimeoutSeconds: 600, Memory: "1g", Enabled: true}
	j.SetCommand([]string{"python", "etl.py"})
	must(p.t, store.SaveJob(p.DB, j))
	return j
}

func (p *platform) reload(proj *store.Project) *store.Project {
	p.t.Helper()
	out, err := store.ProjectByID(p.DB, proj.ID)
	must(p.t, err)
	return out
}

func (p *platform) role(u *store.User, proj *store.Project) string {
	p.t.Helper()
	role, err := store.GrantRole(p.DB, u.ID, proj.ID)
	must(p.t, err)
	return role
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }
