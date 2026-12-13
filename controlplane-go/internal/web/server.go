// Package web is the user interface, the JSON API and the forwardAuth endpoint
// for Traefik.
package web

import (
	"bytes"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"path"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"

	"minihost/internal/apps"
	"minihost/internal/auth"
	"minihost/internal/core"
	"minihost/internal/crypt"
	"minihost/internal/deploy"
	"minihost/internal/jobs"
	"minihost/internal/reports"
	"minihost/internal/site"
	"minihost/internal/store"
)

const (
	maxFormBytes    = 1 << 20
	maxWebhookBytes = 32 << 20
)

// Server handles all requests.
type Server struct {
	*core.Core
	apps    *apps.Service
	jobs    *jobs.Service
	deploy  *deploy.Service
	reports *reports.Service
	tokens  *auth.AppTokens
	people  *auth.Directory
	signer  *crypt.Signer
	mux     *http.ServeMux

	handoffs handoffs // from a site to the projects' host names

	closing   chan struct{} // closed at shutdown: ends log streams
	closeOnce sync.Once
}

func New(c *core.Core, a *apps.Service, j *jobs.Service, d *deploy.Service, r *reports.Service) *Server {
	s := &Server{Core: c, apps: a, jobs: j, deploy: d, reports: r, tokens: auth.NewAppTokens(c), people: auth.NewDirectory(c.Cfg),
		signer: crypt.NewSigner(c.Cfg.SecretKey), mux: http.NewServeMux(), closing: make(chan struct{})}
	s.routes()
	return s
}

// Close ends the log streams, so the HTTP server can shut down.
func (s *Server) Close() { s.closeOnce.Do(func() { close(s.closing) }) }

func (s *Server) routes() {
	s.mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true}`)
	})
	s.mux.Handle("GET /static/{file}", staticFiles())
	s.authRoutes()
	s.projectHostRoutes()
	s.contentRoutes()
	s.projectRoutes()
	s.userRoutes()
	s.apiRoutes()
}

// ---- requests --------------------------------------------------------------------------

// req is one request and everything known about who sent it.
type req struct {
	s           *Server
	w           http.ResponseWriter
	r           *http.Request
	site        string
	hostProject string // whose host name this is; "" on the site's own
	session     session
	user        *store.User // nil: not logged in
}

// httpError is an error for the person (or script) that sent the request.
type httpError struct {
	status int
	msg    string
}

func (e *httpError) Error() string { return e.msg }

func fail(status int, format string, args ...any) error {
	return &httpError{status, fmt.Sprintf(format, args...)}
}

// loginRequired sends a browser to the login page and back to next.
type loginRequired struct{ next string }

func (loginRequired) Error() string { return "Login required" }

type handler func(q *req) error

// access is what a route asks for before its handler runs.
type access int

const (
	open  access = iota // anyone; the user is loaded if there is one
	login               // a logged-in user
	admin
	token // an API token; see api.go
)

// handle registers a route. Routes that change something are checked for the CSRF
// token, except for API routes: those don't accept the session cookie.
func (s *Server) handle(pattern string, need access, h handler) {
	s.mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
		s.serve(w, r, func(q *req) error {
			if need == token {
				if err := q.loadTokenUser(); err != nil {
					return err
				}
				return h(q)
			}
			if err := q.loadUser(); err != nil {
				return err
			}
			if q.user == nil && need != open {
				return loginRequired{r.URL.RequestURI()}
			}
			if need == admin && !q.user.IsAdmin {
				return fail(403, "Admin access required")
			}
			if r.Method != http.MethodGet && r.Method != http.MethodHead {
				if err := q.checkCSRF(); err != nil {
					return err
				}
			}
			return h(q)
		})
	})
}

// handleRaw registers a route without any login or CSRF check.
func (s *Server) handleRaw(pattern string, h handler) {
	s.mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) { s.serve(w, r, h) })
}

// serve runs a handler and turns its error into a response.
func (s *Server) serve(w http.ResponseWriter, r *http.Request, h handler) {
	q := &req{s: s, r: r}
	q.site, q.hostProject = site.Of(s.Cfg, r)
	var before []byte
	q.session, before = s.readSession(r)
	q.w = &headerHook{ResponseWriter: w, hook: func(h http.Header) {
		h.Add("Vary", "Cookie")
		s.writeSession(w, &q.session, before)
	}}
	defer func() {
		if p := recover(); p != nil {
			if p == http.ErrAbortHandler {
				panic(p)
			}
			slog.Error("request crashed", "method", r.Method, "path", r.URL.Path, "panic", p, "stack", string(debug.Stack()))
			q.error(fail(500, "Internal server error"))
		}
	}()
	if err := h(q); err != nil {
		q.error(err)
	}
}

// headerHook calls hook right before the response's header is sent.
type headerHook struct {
	http.ResponseWriter
	hook func(http.Header)
	done bool
}

func (w *headerHook) WriteHeader(status int) {
	if !w.done {
		w.done = true
		w.hook(w.Header())
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *headerHook) Write(b []byte) (int, error) {
	if !w.done {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(b)
}

// Unwrap lets http.ResponseController flush.
func (w *headerHook) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// On the public site, answer 404 for everything a viewer doesn't need: no admin
	// pages, API, webhooks or local password login. Projects' host names have even
	// less. And nowhere may a browser ask what only Traefik asks: the answer has
	// the viewer's access token.
	where, project := site.Of(s.Cfg, r)
	if !site.RouteAllowed(where, project, r.Method, r.URL.Path) || r.URL.Path == site.VerifyPath && site.Direct(s.Cfg, r) {
		http.Error(w, "Not found", http.StatusNotFound)
		return
	}
	protect(w.Header(), r.URL.Path)
	if s.otherHost(w, r, where, project) {
		return
	}
	if _, pattern := s.mux.Handler(r); pattern != "" {
		s.mux.ServeHTTP(w, r)
		return
	}
	s.serve(w, r, s.noRoute)
}

// protect sets the headers that keep other sites' pages from framing ours, and
// browsers from guessing. The page shown while an app starts has the app's address
// and may be in a frame, like the app itself.
func protect(h http.Header, path string) {
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "same-origin")
	if !strings.HasPrefix(path, "/apps/") && path != site.VerifyPath {
		h.Set("X-Frame-Options", "DENY")
		h.Set("Content-Security-Policy", "frame-ancestors 'none'; base-uri 'none'; object-src 'none'")
	}
}

// noRoute answers requests that no route matches.
func (s *Server) noRoute(q *req) error {
	// cleaned, because a Location of "//other.org/../login" leads to another site
	if p := path.Clean("/" + q.r.URL.Path); p != "/" && strings.HasSuffix(q.r.URL.Path, "/") {
		r := q.r.Clone(q.r.Context())
		r.URL.Path, r.URL.RawPath = p, ""
		if _, pattern := s.mux.Handler(r); pattern != "" {
			http.Redirect(q.w, q.r, r.URL.RequestURI(), http.StatusTemporaryRedirect)
			return nil
		}
	}
	probe := &statusProbe{header: http.Header{}}
	s.mux.ServeHTTP(probe, q.r)
	if probe.status == http.StatusMethodNotAllowed {
		q.w.Header().Set("Allow", probe.header.Get("Allow"))
		return fail(405, "Method Not Allowed")
	}
	return fail(404, "Not Found")
}

// statusProbe keeps only the status and header of the mux's own error answers.
type statusProbe struct {
	header http.Header
	status int
}

func (p *statusProbe) Header() http.Header         { return p.header }
func (p *statusProbe) Write(b []byte) (int, error) { return len(b), nil }
func (p *statusProbe) WriteHeader(status int)      { p.status = status }

func (q *req) wantsHTML() bool { return strings.Contains(q.r.Header.Get("Accept"), "text/html") }

var errorTitles = map[int]string{400: "Something's not right", 403: "Not allowed", 404: "Not found", 422: "Missing or invalid input"}

func (q *req) error(err error) {
	var (
		he *httpError
		lr loginRequired
	)
	if errors.As(err, &lr) {
		if q.wantsHTML() {
			_ = q.redirect(auth.LoginURL(lr.next))
			return
		}
		he = &httpError{401, lr.Error()}
	} else if !errors.As(err, &he) {
		if q.r.Context().Err() == nil { // else the browser went away, which is no error of ours
			slog.Error("request failed", "method", q.r.Method, "path", q.r.URL.Path, "error", err)
		}
		he = &httpError{500, "Internal server error"}
	}
	if !q.wantsHTML() {
		_ = q.json(he.status, map[string]any{"detail": he.msg})
		return
	}
	title, ok := errorTitles[he.status]
	if !ok {
		title = "Error"
	}
	if err := q.message(he.status, title, he.msg); err != nil {
		slog.Error("rendering an error page", "error", err)
	}
}

func (q *req) checkCSRF() error {
	supplied := q.r.Header.Get("X-CSRF-Token")
	if supplied == "" {
		supplied = q.form("csrf")
	}
	if q.session.CSRF == "" || !crypt.Equal(supplied, q.session.CSRF) {
		return fail(403, "Invalid or missing CSRF token; reload the page and try again")
	}
	return nil
}

// form returns a field of the submitted form, "" if it is missing.
func (q *req) form(name string) string {
	q.parseForm()
	return q.r.PostForm.Get(name)
}

func (q *req) formList(name string) []string {
	q.parseForm()
	return q.r.PostForm[name]
}

func (q *req) parseForm() {
	if q.r.PostForm == nil {
		q.r.Body = http.MaxBytesReader(q.w, q.r.Body, maxFormBytes)
		_ = q.r.ParseMultipartForm(maxFormBytes) // a broken body has no fields; the CSRF check fails then
	}
}

// required checks that these form fields aren't empty.
func (q *req) required(names ...string) error {
	var missing []string
	for _, n := range names {
		if q.form(n) == "" {
			missing = append(missing, n)
		}
	}
	if missing != nil {
		return fail(422, "Check these fields: %s", strings.Join(missing, ", "))
	}
	return nil
}

func truthy(s string) bool {
	switch strings.ToLower(s) {
	case "1", "true", "on", "yes", "t", "y":
		return true
	}
	return false
}

func (q *req) path(name string) string { return q.r.PathValue(name) }

// id is a number in the path; 0, which no row has, if it isn't one.
func (q *req) id() int64 {
	n, _ := strconv.ParseInt(q.r.PathValue("id"), 10, 64)
	return n
}

// hostBase is the URL this request was sent to, without a path.
func (q *req) hostBase() string {
	scheme := "http"
	if q.r.TLS != nil {
		scheme = "https"
	}
	if p := q.r.Header.Get("X-Forwarded-Proto"); p == "http" || p == "https" {
		scheme = p
	}
	return scheme + "://" + q.r.Host
}

// base is the URL that links back to us start with: that of the site the request
// came in on, also on a project's host name.
func (q *req) base() string {
	if base := q.s.siteURL(q.site); base != "" {
		return base
	}
	return q.hostBase()
}

// siteURL is the configured URL of a site; "" if there is none.
func (s *Server) siteURL(where string) string {
	if where == site.Public {
		return strings.TrimRight(s.Cfg.PublicSiteURL, "/")
	}
	return strings.TrimRight(s.Cfg.PublicURL, "/")
}

// ---- responses ---------------------------------------------------------------------------

func (q *req) redirect(to string) error {
	q.w.Header().Set("Location", to)
	q.w.WriteHeader(http.StatusSeeOther)
	return nil
}

func (q *req) json(status int, v any) error {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return err
	}
	q.w.Header().Set("Content-Type", "application/json")
	q.w.WriteHeader(status)
	_, _ = q.w.Write(b.Bytes())
	return nil
}

func (q *req) text(status int, text string) error {
	q.w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	q.w.WriteHeader(status)
	_, _ = io.WriteString(q.w, text)
	return nil
}

//go:embed static
var staticFS embed.FS

// staticFiles serves the embedded files; browsers check for a new version with
// the ETag.
func staticFiles() http.Handler {
	entries, err := staticFS.ReadDir("static")
	if err != nil {
		panic(err)
	}
	type file struct {
		data []byte
		etag string
	}
	files := map[string]file{}
	for _, e := range entries {
		data, err := staticFS.ReadFile("static/" + e.Name())
		if err != nil {
			panic(err)
		}
		files[e.Name()] = file{data, `"` + crypt.SHA256Hex(string(data))[:16] + `"`}
	}
	types := map[string]string{".css": "text/css; charset=utf-8", ".js": "text/javascript; charset=utf-8"}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := r.PathValue("file")
		f, ok := files[name]
		if !ok {
			http.Error(w, "Not Found", http.StatusNotFound)
			return
		}
		w.Header().Set("ETag", f.etag)
		w.Header().Set("Cache-Control", "no-cache")
		if r.Header.Get("If-None-Match") == f.etag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		if t := types[path.Ext(name)]; t != "" {
			w.Header().Set("Content-Type", t)
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(f.data)))
		_, _ = w.Write(f.data)
	})
}
