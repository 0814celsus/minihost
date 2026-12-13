package web

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jmoiron/sqlx"

	"minihost/internal/apps"
	"minihost/internal/auth"
	"minihost/internal/manifest"
	"minihost/internal/schedule"
	"minihost/internal/sharing"
	"minihost/internal/store"
)

// The JSON API for scripts and Claude Code (bearer-token auth).
//
// Same rules as the web UI: admins manage everything, owners and co-owners their
// projects; creating projects and deploying need the publisher (or admin) role.
//
//	GET    /api/v1/me
//	POST   /api/v1/validate                          body: platform.toml text
//	GET    /api/v1/projects
//	POST   /api/v1/projects                          {name, git_url, branch?, visibility?, description?}
//	GET    /api/v1/projects/{name}
//	PATCH  /api/v1/projects/{name}                   {git_url?, branch?, visibility?, description?, poll_interval_minutes?}
//	POST   /api/v1/projects/{name}/deploy
//	GET    /api/v1/projects/{name}/app               {state, error}
//	POST   /api/v1/projects/{name}/app/start         wake the app (state: starting/running)
//	POST   /api/v1/projects/{name}/app/stop
//	GET    /api/v1/projects/{name}/app/logs          text
//	GET    /api/v1/deployments/{id}
//	GET    /api/v1/deployments/{id}/log?offset=N     text; headers X-Log-Offset, X-Finished
//	POST   /api/v1/jobs/{id}/run
//	GET    /api/v1/runs/{id}
//	GET    /api/v1/runs/{id}/log?offset=N
//	PUT    /api/v1/projects/{name}/secrets/{key}     {value}
//	DELETE /api/v1/projects/{name}/secrets/{key}
//	GET    /api/v1/projects/{name}/sharing           owner, co-owners, viewers, pending invites
//	PUT    /api/v1/projects/{name}/access/{who}      {role: viewer|coowner}; unknown people are invited;
//	                                                 who = extern:<e-mail> for people from the internet
//	DELETE /api/v1/projects/{name}/access/{who}
//	PUT    /api/v1/jobs/{id}/schedule                {frequency, start, hour, minute?, timezone?, weekdays?, month_day?}
//	DELETE /api/v1/jobs/{id}/schedule                a job falls back to its platform.toml cron
//	       (/api/v1/reports/{id}/schedule is the same; job ids of reports are listed per project)
func (s *Server) apiRoutes() {
	for pattern, h := range map[string]handler{
		"GET /me":                               apiMe,
		"POST /validate":                        apiValidate,
		"GET /projects":                         apiProjects,
		"POST /projects":                        apiCreateProject,
		"GET /projects/{name}":                  apiGetProject,
		"PATCH /projects/{name}":                apiUpdateProject,
		"POST /projects/{name}/deploy":          apiDeploy,
		"GET /projects/{name}/app":              apiAppStatus,
		"POST /projects/{name}/app/start":       apiAppStart,
		"POST /projects/{name}/app/stop":        apiAppStop,
		"GET /projects/{name}/app/logs":         apiAppLogs,
		"GET /deployments/{id}":                 apiDeployment,
		"GET /deployments/{id}/log":             apiDeploymentLog,
		"POST /jobs/{id}/run":                   apiRunJob,
		"GET /runs/{id}":                        apiRun,
		"GET /runs/{id}/log":                    apiRunLog,
		"PUT /projects/{name}/secrets/{key}":    apiSetSecret,
		"DELETE /projects/{name}/secrets/{key}": apiDeleteSecret,
		"GET /projects/{name}/sharing":          apiSharing,
		"PUT /projects/{name}/access/{who}":     apiGrant,
		"DELETE /projects/{name}/access/{who}":  apiRevoke,
		"PUT /jobs/{id}/schedule":               apiSetSchedule,
		"PUT /reports/{id}/schedule":            apiSetSchedule,
		"DELETE /jobs/{id}/schedule":            apiDeleteSchedule,
		"DELETE /reports/{id}/schedule":         apiDeleteSchedule,
	} {
		method, path, _ := strings.Cut(pattern, " ")
		s.handle(method+" /api/v1"+path, token, h)
	}
}

// loadTokenUser authenticates an API request. Session cookies are deliberately
// not accepted, so API routes need no CSRF protection.
func (q *req) loadTokenUser() error {
	scheme, plain, _ := strings.Cut(q.r.Header.Get("Authorization"), " ")
	if strings.EqualFold(scheme, "bearer") && plain != "" {
		u, err := auth.UserForToken(q.s.DB, strings.TrimSpace(plain))
		if err != nil {
			return err
		}
		q.user = u
	}
	if q.user == nil {
		return fail(401, "Missing, invalid or expired API token")
	}
	return nil
}

// ---- request bodies ------------------------------------------------------------------------

type body map[string]any

// body reads the JSON object a request came with.
func (q *req) body() (body, error) {
	dec := json.NewDecoder(http.MaxBytesReader(q.w, q.r.Body, maxFormBytes))
	dec.UseNumber() // keep numbers as they were written
	var b body
	if err := dec.Decode(&b); err != nil && !errors.Is(err, io.EOF) || b == nil && err == nil {
		return nil, fail(422, "Send a JSON object")
	}
	return b, nil
}

// str returns a field as text; def if it is missing or null.
func (b body) str(key, def string) string {
	switch v := b[key].(type) {
	case nil:
		return def
	case string:
		return v
	default:
		return fmt.Sprint(v)
	}
}

func (b body) has(keys ...string) bool {
	for _, k := range keys {
		if _, ok := b[k]; ok {
			return true
		}
	}
	return false
}

// ---- what is sent back ------------------------------------------------------------------------

type object = map[string]any

func text(s string) store.Text { return store.Text(s) } // "" becomes null

// localTime is null for the zero time.
func localTime(t time.Time) store.Text {
	if t.IsZero() {
		return ""
	}
	return store.Text(t.Format("2006-01-02T15:04:05-07:00"))
}

func (q *req) deploymentJSON(d *store.Deployment, project string) any {
	if d == nil {
		return nil
	}
	return object{"id": d.ID, "project": project, "status": d.Status, "trigger": d.Trigger, "finished": d.Finished(),
		"commit": d.CommitSHA, "message": d.CommitMessage, "image": d.ImageTag, "error": d.Error, "created_at": d.CreatedAt,
		"finished_at": d.FinishedAt, "page": fmt.Sprintf("%s/deployments/%d", q.base(), d.ID),
		"log": fmt.Sprintf("%s/api/v1/deployments/%d/log", q.base(), d.ID)}
}

func (q *req) runJSON(r *store.Run, j *store.Job) any {
	if r == nil {
		return nil
	}
	return object{"id": r.ID, "job_id": j.ID, "job": j.Label(), "kind": j.Kind, "status": r.Status, "finished": r.Finished(),
		"trigger": r.Trigger, "exit_code": r.ExitCode, "error": r.Error, "created_at": r.CreatedAt, "started_at": r.StartedAt,
		"finished_at": r.FinishedAt, "page": fmt.Sprintf("%s/runs/%d", q.base(), r.ID),
		"log": fmt.Sprintf("%s/api/v1/runs/%d/log", q.base(), r.ID)}
}

// projectJSON describes a project; everything about it if full.
func (q *req) projectJSON(p *store.Project, rights auth.Rights, full bool) (object, error) {
	base := q.base()
	live, err := store.Current(q.s.DB, p)
	if err != nil {
		return nil, err
	}
	active, err := store.ActiveDeployment(q.s.DB, p.ID)
	if err != nil {
		return nil, err
	}
	m := live.Manifest()
	if m == nil {
		m = &manifest.Manifest{}
	}
	link := func(exists bool, address string) store.Text {
		if !exists {
			return ""
		}
		if strings.HasPrefix(address, "/") {
			address = base + address
		}
		return text(address)
	}
	out := object{"name": p.Name, "description": p.Description, "git_url": p.GitURL, "branch": p.Branch, "visibility": p.Visibility,
		"poll_interval_minutes": p.PollInterval, "live": q.deploymentJSON(live, p.Name), "deploying": q.deploymentJSON(active, p.Name),
		"role": rights.Role,
		"urls": object{
			"manage":  base + "/projects/" + p.Name,
			"app":     link(m.App != nil, q.projectURL(p.Name)+"/apps/"+p.Name+"/"),
			"docs":    link(q.s.reports.CurrentRelease(p.Name) != "", q.projectURL(p.Name)+"/docs/"+p.Name+"/"),
			"reports": link(len(m.Docs) > 0, "/reports/"+p.Name),
		}}
	if !full {
		return out, nil
	}

	out["manifest"], out["app"] = nil, nil
	if live != nil && live.ManifestJSON != "" {
		out["manifest"] = json.RawMessage(live.ManifestJSON)
	}
	if m.App != nil {
		state, _, err := q.s.apps.Status(q.r.Context(), p.Name)
		if err != nil && !errors.Is(err, apps.ErrNotAvailable) {
			return nil, err
		}
		out["app"] = object{"state": text(state)}
	}
	jobRows, err := q.jobRows(p)
	if err != nil {
		return nil, err
	}
	jobsJSON := []object{}
	for _, j := range jobRows {
		calendar, source := "", ""
		if spec := j.Spec(); spec != nil {
			calendar, source = spec.Describe(), "ui"
		} else if j.Schedule != "" {
			source = "platform.toml"
		}
		jobsJSON = append(jobsJSON, object{"id": j.ID, "name": j.Name, "schedule": j.Schedule, "calendar_schedule": text(calendar),
			"schedule_source": text(source), "enabled": j.Enabled, "next_run": localTime(j.Next), "last_run": q.runJSON(j.Last, j.Job)})
	}
	reportRows, err := q.reportRows(p)
	if err != nil {
		return nil, err
	}
	reportsJSON := []object{}
	for _, r := range reportRows {
		reportsJSON = append(reportsJSON, object{"job_id": r.Job.ID, "path": r.Path, "type": r.Type, "in_live_version": r.Doc != nil,
			"schedule": text(r.Schedule), "schedule_enabled": r.Job.Enabled, "next_run": localTime(r.Next),
			"latest_url": link(r.LatestURL != "", r.LatestURL), "versions": len(r.Versions), "last_run": q.runJSON(r.Last, r.Job)})
	}
	secrets, err := store.Secrets(q.s.DB, p.ID)
	if err != nil {
		return nil, err
	}
	keys := []string{}
	for _, s := range secrets {
		keys = append(keys, s.Key)
	}
	owner, err := q.username(p.OwnerID)
	if err != nil {
		return nil, err
	}
	members, err := sharing.Members(q.s.DB, p)
	if err != nil {
		return nil, err
	}
	out["jobs"], out["reports"], out["secrets"], out["owner"], out["members"] = jobsJSON, reportsJSON, keys, text(owner), members
	out["can_deploy"] = rights.Deploy()
	out["webhook"] = object{"url": base + "/hooks/deploy/" + p.Name, "header": "X-Platform-Token"}
	return out, nil
}

func (q *req) sendProject(status int, p *store.Project) error {
	rights, err := auth.RightsOf(q.s.DB, q.user, p)
	if err != nil {
		return err
	}
	out, err := q.projectJSON(p, rights, true)
	if err != nil {
		return err
	}
	return q.json(status, out)
}

// sendLog sends a log from ?offset= on. X-Log-Offset is where to continue.
func (q *req) sendLog(path string, finished bool) error {
	offset, _ := strconv.ParseInt(q.r.URL.Query().Get("offset"), 10, 64)
	content, next := readLog(path, max(offset, 0), apiLogChunk, finished)
	q.w.Header().Set("X-Log-Offset", strconv.FormatInt(next, 10))
	q.w.Header().Set("X-Finished", strconv.FormatBool(finished))
	return q.text(200, content)
}

// ---- routes -----------------------------------------------------------------------------------

func apiMe(q *req) error {
	u := q.user
	return q.json(200, object{"username": u.Username, "is_admin": u.IsAdmin, "is_publisher": u.IsPublisher,
		"can_create_projects": auth.CanCreate(u), "auth_source": u.AuthSource, "timezone": q.s.Cfg.Timezone})
}

var errNotCreatorAPI = &httpError{403, "Creating projects needs the admin or publisher role"}

// apiValidate checks the text of a platform.toml. File paths are checked at
// deploy time.
func apiValidate(q *req) error {
	if !auth.CanCreate(q.user) {
		return errNotCreatorAPI
	}
	raw, err := io.ReadAll(http.MaxBytesReader(q.w, q.r.Body, maxFormBytes))
	if err != nil {
		return fail(413, "platform.toml is too large")
	}
	if !utf8.Valid(raw) {
		return q.json(422, object{"ok": false, "error": "platform.toml is not valid TOML: it isn't UTF-8 text"})
	}
	m, err := manifest.Parse(string(raw), q.s.Cfg)
	if err != nil {
		return q.json(422, object{"ok": false, "error": err.Error()})
	}
	return q.json(200, object{"ok": true, "manifest": m})
}

// apiProjects lists the projects the caller can manage.
func apiProjects(q *req) error {
	projects, err := store.Projects(q.s.DB)
	if err != nil {
		return err
	}
	out := []object{}
	for i := range projects {
		rights, err := auth.RightsOf(q.s.DB, q.user, &projects[i])
		if err != nil {
			return err
		}
		if !rights.Manage() {
			continue
		}
		p, err := q.projectJSON(&projects[i], rights, false)
		if err != nil {
			return err
		}
		out = append(out, p)
	}
	return q.json(200, out)
}

func apiCreateProject(q *req) error {
	if !auth.CanCreate(q.user) {
		return errNotCreatorAPI
	}
	b, err := q.body()
	if err != nil {
		return err
	}
	name := strings.ToLower(strings.TrimSpace(b.str("name", "")))
	if !manifest.NameRE.MatchString(name) {
		return fail(400, "name: lowercase letters, digits and dashes; must start with a letter or digit")
	}
	p, err := q.addProject(name, settings{Description: b.str("description", ""), GitURL: b.str("git_url", ""), Branch: b.str("branch", "main"),
		Visibility: b.str("visibility", store.Restricted), PollInterval: pollText(b.str("poll_interval_minutes", ""))})
	if errors.Is(err, errNameTaken) {
		return fail(409, "A project called %s already exists", name)
	} else if err != nil {
		return err
	}
	return q.sendProject(201, p)
}

// pollText makes 0 mean "off", like null.
func pollText(s string) string {
	if s == "0" || s == "false" {
		return ""
	}
	return s
}

func apiGetProject(q *req) error {
	p, _, err := q.managed(toManage)
	if err != nil {
		return err
	}
	return q.sendProject(200, p)
}

func apiUpdateProject(q *req) error {
	b, err := q.body()
	if err != nil {
		return err
	}
	n := toManage
	if b.has("git_url", "branch", "poll_interval_minutes") { // where the code comes from
		n = toDeploy
	}
	p, err := q.changeProject(n, func(_ *sqlx.Tx, p *store.Project) error {
		s := formFor(p).Settings
		s.Description, s.GitURL = b.str("description", s.Description), b.str("git_url", s.GitURL)
		s.Branch, s.Visibility = b.str("branch", s.Branch), b.str("visibility", s.Visibility)
		if b.has("poll_interval_minutes") {
			s.PollInterval = pollText(b.str("poll_interval_minutes", ""))
		}
		return s.apply(p, q.s.Box)
	})
	if err != nil {
		return err
	}
	return q.sendProject(200, p)
}

func apiDeploy(q *req) error {
	p, _, err := q.managed(toDeploy)
	if err != nil {
		return err
	}
	id, started, err := q.s.deploy.Start(p.ID, "api")
	if err != nil {
		return err
	}
	d, err := store.DeploymentByID(q.s.DB, id)
	if err != nil {
		return err
	}
	return q.json(202, object{"already_running": !started, "deployment": q.deploymentJSON(d, p.Name)})
}

// managedApp is managed for a project with an app.
func (q *req) managedApp() (*store.Project, error) {
	p, _, err := q.managed(toManage)
	if err != nil {
		return nil, err
	}
	a, err := store.AppByProject(q.s.DB, p.ID)
	if err == nil && a == nil {
		err = fail(404, "%s has no deployed app", p.Name)
	}
	return p, err
}

func apiAppStatus(q *req) error {
	p, err := q.managedApp()
	if err != nil {
		return err
	}
	state, errText, err := q.s.apps.Status(q.r.Context(), p.Name)
	if err != nil {
		return noApp(err)
	}
	return q.json(200, appState{state, text(errText)})
}

func apiAppStart(q *req) error {
	p, err := q.managedApp()
	if err != nil {
		return err
	}
	state, err := q.s.apps.EnsureRunning(q.r.Context(), p.Name)
	if err != nil {
		return noApp(err)
	}
	return q.json(200, object{"state": state})
}

func apiAppStop(q *req) error {
	p, err := q.managedApp()
	if err != nil {
		return err
	}
	if err := q.s.apps.Stop(q.r.Context(), p.Name, "stopped via API"); err != nil {
		return err
	}
	return q.json(200, object{"state": store.AppStopped})
}

func apiAppLogs(q *req) error {
	p, err := q.managedApp()
	if err != nil {
		return err
	}
	logs, err := q.s.apps.Logs(q.r.Context(), p.Name)
	if err != nil {
		return err
	}
	return q.text(200, logs)
}

func apiDeployment(q *req) error {
	d, p, err := q.deployment(toManage)
	if err != nil {
		return err
	}
	return q.json(200, q.deploymentJSON(d, p.Name))
}

func apiDeploymentLog(q *req) error {
	d, _, err := q.deployment(toManage)
	if err != nil {
		return err
	}
	return q.sendLog(q.s.DeploymentLog(d.ID), d.Finished())
}

func apiRunJob(q *req) error {
	j, _, err := q.job()
	if err != nil {
		return err
	}
	r, err := q.startRun(j.ID, "api")
	if errors.Is(err, errNotDeployed) {
		return fail(409, "The project has no live deployment")
	} else if err != nil {
		return err
	}
	return q.json(202, q.runJSON(r, j))
}

func apiRun(q *req) error {
	r, j, _, err := q.run()
	if err != nil {
		return err
	}
	return q.json(200, q.runJSON(r, j))
}

func apiRunLog(q *req) error {
	r, _, _, err := q.run()
	if err != nil {
		return err
	}
	return q.sendLog(q.s.RunLog(r.ID), r.Finished())
}

func apiSetSecret(q *req) error {
	p, _, err := q.managed(toManage)
	if err != nil {
		return err
	}
	b, err := q.body()
	if err != nil {
		return err
	}
	value, ok := b["value"].(string)
	if !ok {
		return fail(400, `Send {"value": "..."}`)
	}
	key := q.path("key")
	if err := q.saveSecret(p, key, value); err != nil {
		return err
	}
	return q.json(200, object{"ok": true, "key": key, "note": "applies to new job runs, renders and app starts"})
}

func apiDeleteSecret(q *req) error {
	p, _, err := q.managed(toManage)
	if err != nil {
		return err
	}
	if err := store.DeleteSecret(q.s.DB, p.ID, q.path("key")); err != nil {
		return err
	}
	return q.json(200, object{"ok": true})
}

func apiSharing(q *req) error {
	p, _, err := q.managed(toManage)
	if err != nil {
		return err
	}
	members, err := sharing.Members(q.s.DB, p)
	if err != nil {
		return err
	}
	return q.json(200, object{"visibility": p.Visibility, "internet": p.Internet, "members": members})
}

// apiGrant shares with a user (username or e-mail) as viewer or co-owner. Unknown
// people get an invite that turns into access at their first login.
func apiGrant(q *req) error {
	p, _, err := q.managed(toManage)
	if err != nil {
		return err
	}
	b, err := q.body()
	if err != nil {
		return err
	}
	result, err := q.grantAccess(p, q.path("who"), b.str("role", store.RoleViewer))
	var refused sharing.Error
	if errors.As(err, &refused) {
		return fail(400, "%s", refused)
	} else if err != nil {
		return err
	}
	return q.json(200, object{"ok": true, "result": result})
}

func apiRevoke(q *req) error {
	p, _, err := q.managed(toManage)
	if err != nil {
		return err
	}
	removed, err := sharing.Unshare(q.s.DB, p, q.path("who"))
	if err != nil {
		return err
	}
	return q.json(200, object{"ok": true, "removed": removed})
}

func apiSetSchedule(q *req) error {
	j, _, err := q.job()
	if err != nil {
		return err
	}
	b, err := q.body()
	if err != nil {
		return err
	}
	f := schedule.Form{Frequency: b.str("frequency", ""), Start: b.str("start", ""), Hour: b.str("hour", ""), Minute: b.str("minute", ""),
		Timezone: b.str("timezone", q.s.Cfg.Timezone), MonthDay: b.str("month_day", "")}
	days, _ := b["weekdays"].([]any)
	for _, d := range days {
		f.Weekdays = append(f.Weekdays, fmt.Sprint(d))
	}
	spec, err := schedule.Parse(f)
	if err != nil {
		return fail(400, "%v", err)
	}
	if err := q.setSpec(j.ID, spec); err != nil {
		return err
	}
	next := []store.Text{}
	for _, t := range spec.NextRuns(5, time.Now()) {
		next = append(next, localTime(t))
	}
	return q.json(200, object{"ok": true, "schedule": spec.Describe(), "warning": text(spec.Warning()), "next_runs": next})
}

func apiDeleteSchedule(q *req) error {
	j, _, err := q.job()
	if err != nil {
		return err
	}
	if err := q.setSpec(j.ID, nil); err != nil {
		return err
	}
	now := "not scheduled"
	if !j.IsReport() && j.Schedule != "" {
		now = "platform.toml cron " + string(j.Schedule)
	}
	return q.json(200, object{"ok": true, "now": now})
}
