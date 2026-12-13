package web

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"minihost/internal/apps"
	"minihost/internal/auth"
	"minihost/internal/crypt"
	"minihost/internal/store"
)

// What viewers see: the portal, reports, the "waking up" page of apps, their
// status API, and the deploy webhook.
func (s *Server) contentRoutes() {
	s.handle("GET /{$}", login, portal)
	s.handle("GET /reports/{name}", login, reportsPage)
	s.handleRaw("GET /apps/{name}", func(q *req) error {
		http.Redirect(q.w, q.r, "/apps/"+q.path("name")+"/", http.StatusMovedPermanently)
		return nil
	})
	// No CSRF check: these requests are meant for the app.
	for _, method := range []string{"GET", "POST", "PUT", "DELETE"} {
		s.handleRaw(method+" /apps/{name}/{path...}", activator)
	}
	s.handle("GET /api/apps/{name}/status", login, appStatus)
	s.handle("POST /api/apps/{name}/start", login, appStart)
	s.handle("POST /api/apps/{name}/stop", login, appStop)
	s.handleRaw("POST /hooks/deploy/{name}", webhook)
}

// viewable loads the project in the path for someone who may open it. The answer
// for "missing" and "forbidden" is the same, so names don't leak.
func (q *req) viewable() (*store.Project, auth.Rights, error) {
	p, rights, err := q.project(q.path("name"))
	if err != nil {
		return nil, rights, err
	}
	if p == nil || !rights.View() || !auth.VisibleOn(p, q.site) {
		return nil, rights, fail(404, "No such project")
	}
	return p, rights, nil
}

// project loads a project and the user's rights; nil if it doesn't exist.
func (q *req) project(name string) (*store.Project, auth.Rights, error) {
	p, err := store.ProjectByName(q.s.DB, name)
	if err != nil || p == nil {
		return nil, auth.Rights{}, err
	}
	rights, err := auth.RightsOf(q.s.DB, q.user, p)
	return p, rights, err
}

type portalCard struct {
	*store.Project
	URL      string // what the addresses of its app and reports start with
	HasApp   bool
	AppState string
	HasDocs  bool
	Jobs     int
	Manage   bool
	Owner    string
}

func portal(q *req) error {
	projects, err := auth.VisibleProjects(q.s.DB, q.user, q.site)
	if err != nil {
		return err
	}
	var cards []portalCard
	for i := range projects {
		p := &projects[i]
		c := portalCard{Project: p, URL: q.projectURL(p.Name), HasDocs: q.s.reports.CurrentRelease(p.Name) != "", AppState: store.AppStopped}
		live, err := store.Current(q.s.DB, p)
		if err != nil {
			return err
		}
		if m := live.Manifest(); m != nil {
			c.HasApp = m.App != nil
		}
		if a, err := store.AppByProject(q.s.DB, p.ID); err != nil {
			return err
		} else if a != nil {
			c.AppState = a.State
		}
		list, err := store.Jobs(q.s.DB, p.ID)
		if err != nil {
			return err
		}
		for _, j := range list {
			if !j.IsReport() {
				c.Jobs++
			}
		}
		rights, err := auth.RightsOf(q.s.DB, q.user, p)
		if err != nil {
			return err
		}
		c.Manage = rights.Manage()
		if c.Owner, err = q.username(p.OwnerID); err != nil {
			return err
		}
		cards = append(cards, c)
	}
	return q.render(200, "portal.html", struct {
		page
		Cards     []portalCard
		CanCreate bool
	}{q.page(), cards, auth.CanCreate(q.user)})
}

func (q *req) username(id store.ID) (string, error) {
	if id == 0 {
		return "", nil
	}
	u, err := store.UserByID(q.s.DB, int64(id))
	if err != nil || u == nil {
		return "", err
	}
	return u.Username, nil
}

// reportsPage lists every report of a project with its schedule and previous
// versions.
func reportsPage(q *req) error {
	p, rights, err := q.viewable()
	if err != nil {
		return err
	}
	rows, err := q.reportRows(p)
	if err != nil {
		return err
	}
	var shown []reportRow
	for _, r := range rows {
		if r.Doc != nil || rights.Manage() {
			shown = append(shown, r)
		}
	}
	return q.render(200, "reports.html", struct {
		page
		P      *store.Project
		Rows   []reportRow
		Manage bool
	}{q.page(), p, shown, rights.Manage()})
}

// ---- apps ---------------------------------------------------------------------------

// activator is reached only while Traefik has no healthy route to the app's
// container.
func activator(q *req) error {
	if fromElsewhere(q.r.Host, q.r.Method, q.r.Header) {
		return errElsewhere
	}
	if err := q.loadUser(); err != nil {
		return err
	}
	if q.user == nil {
		return loginRequired{q.r.URL.RequestURI()}
	}
	p, rights, err := q.viewable()
	if err != nil {
		return err
	}
	if q.r.Method != http.MethodGet || strings.EqualFold(q.r.Header.Get("Upgrade"), "websocket") {
		return q.json(503, map[string]any{"state": store.AppStopped})
	}
	a, err := store.AppByProject(q.s.DB, p.ID)
	if err != nil {
		return err
	}
	// a failed app is only retried with the "Try again" button, not on every page load
	if a != nil && a.State != store.AppFailed {
		if _, err := q.s.apps.EnsureRunning(q.r.Context(), p.Name); err != nil && !errors.Is(err, apps.ErrNotAvailable) {
			return err
		}
	}
	state, errText, err := q.s.apps.Status(q.r.Context(), p.Name)
	if errors.Is(err, apps.ErrNotAvailable) {
		return q.message(404, "No app here", p.Name+" does not have a deployed app.")
	} else if err != nil {
		return err
	}
	if !rights.Manage() {
		errText = ""
	}
	return q.render(503, "wake.html", struct {
		page
		Project string
		Failed  bool
		Error   string
		Manage  bool
	}{q.page(), p.Name, state == store.AppFailed, errText, rights.Manage()})
}

func noApp(err error) error {
	if errors.Is(err, apps.ErrNotAvailable) {
		return fail(404, "No app")
	}
	return err
}

func appStatus(q *req) error {
	p, rights, err := q.viewable()
	if err != nil {
		return err
	}
	state, errText, err := q.s.apps.Status(q.r.Context(), p.Name)
	if err != nil {
		return noApp(err)
	}
	if !rights.Manage() {
		errText = ""
	}
	return q.json(200, appState{state, store.Text(errText)})
}

type appState struct {
	State string     `json:"state"`
	Error store.Text `json:"error"`
}

func appStart(q *req) error {
	p, _, err := q.viewable()
	if err != nil {
		return err
	}
	state, err := q.s.apps.EnsureRunning(q.r.Context(), p.Name)
	if err != nil {
		return noApp(err)
	}
	return q.json(200, map[string]any{"state": state})
}

func appStop(q *req) error {
	p, rights, err := q.viewable()
	if err != nil {
		return err
	}
	if !rights.Manage() {
		return fail(403, "Only the project's owners and admins can stop the app")
	}
	if err := q.s.apps.Stop(q.r.Context(), p.Name, "stopped by "+q.user.Username); err != nil {
		return err
	}
	return q.json(200, map[string]any{"state": store.AppStopped})
}

// ---- webhook -----------------------------------------------------------------------------

// validWebhook checks the secret (X-Platform-Token, GitLab) or the body's
// signature (GitHub, Gitea).
func validWebhook(h http.Header, body []byte, secret string) bool {
	for _, name := range []string{"X-Platform-Token", "X-Gitlab-Token"} {
		if supplied := h.Get(name); supplied != "" {
			return crypt.Equal(supplied, secret)
		}
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	want := hex.EncodeToString(mac.Sum(nil))
	return crypt.Equal(h.Get("X-Hub-Signature-256"), "sha256="+want) || crypt.Equal(h.Get("X-Gitea-Signature"), want)
}

func webhook(q *req) error {
	body, err := io.ReadAll(http.MaxBytesReader(q.w, q.r.Body, maxWebhookBytes))
	if err != nil {
		return fail(400, "Can't read the request body")
	}
	p, err := store.ProjectByName(q.s.DB, q.path("name"))
	if err != nil {
		return err
	}
	if p == nil || !validWebhook(q.r.Header, body, p.WebhookSecret) {
		return fail(403, "Invalid webhook signature")
	}
	var push struct{ Ref string }
	_ = json.Unmarshal(body, &push) // not every sender has a JSON body
	if push.Ref != "" && push.Ref != "refs/heads/"+p.Branch {
		return q.json(200, map[string]any{"status": "ignored", "reason": "push to " + push.Ref + ", deploying " + p.Branch})
	}
	id, started, err := q.s.deploy.Start(p.ID, "webhook")
	if err != nil {
		return err
	}
	if !started {
		return q.json(200, map[string]any{"status": "busy", "deployment": nil})
	}
	return q.json(200, map[string]any{"status": "queued", "deployment": id})
}
