package web

import (
	"errors"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"

	"minihost/internal/apps"
	"minihost/internal/auth"
	"minihost/internal/core"
	"minihost/internal/crypt"
	"minihost/internal/deploy"
	"minihost/internal/manifest"
	"minihost/internal/reports"
	"minihost/internal/schedule"
	"minihost/internal/sharing"
	"minihost/internal/store"
)

// Managing projects: settings, deployments, jobs, runs, secrets, sharing,
// schedules and the app.
//
// Access is decided per project (auth.Rights): admins manage everything; owners
// and co-owners manage their projects; deploying additionally needs the publisher
// role.
func (s *Server) projectRoutes() {
	for pattern, h := range map[string]handler{
		"GET /projects/new":                          newProjectForm,
		"POST /projects":                             createProject,
		"GET /projects/{name}":                       projectPage,
		"GET /projects/{name}/partials/app":          appPartial,
		"POST /projects/{name}/settings":             updateSettings,
		"POST /projects/{name}/deploy":               deployProject,
		"POST /projects/{name}/webhook/rotate":       rotateWebhook,
		"POST /projects/{name}/delete":               deleteProject,
		"POST /projects/{name}/secrets":              setSecret,
		"POST /projects/{name}/secrets/{key}/delete": deleteSecret,
		"GET /projects/{name}/share/search":          shareSearch,
		"POST /projects/{name}/share":                share,
		"POST /projects/{name}/share/remove":         unshare,
		"POST /projects/{name}/visibility":           setVisibility,
		"POST /projects/{name}/internet":             setInternet,
		"POST /projects/{name}/owner":                setOwner,
		"POST /projects/{name}/app/start":            startApp,
		"POST /projects/{name}/app/stop":             stopApp,
		"GET /projects/{name}/app/logs":              appLogs,
		"GET /deployments/{id}":                      deploymentPage,
		"GET /deployments/{id}/log":                  deploymentLog,
		"POST /deployments/{id}/activate":            activateDeployment,
		"GET /jobs/{id}":                             jobPage,
		"POST /jobs/{id}/run":                        runJob,
		"POST /jobs/{id}/toggle":                     toggleJob,
		"GET /runs/{id}":                             runPage,
		"GET /runs/{id}/log":                         runLog,
		"POST /runs/{id}/cancel":                     cancelRun,
		"GET /schedules/{id}":                        scheduleForm,
		"POST /schedules/{id}":                       saveSchedule,
		"POST /schedules/{id}/preview":               previewSchedule,
		"POST /schedules/{id}/delete":                deleteSchedule,
	} {
		s.handle(pattern, login, h)
	}
}

// need is a right and what to say to someone who lacks it.
type need struct {
	has    func(auth.Rights) bool
	denied string
}

var (
	toManage = need{auth.Rights.Manage, "Only the project's owners and admins can do that."}
	toDeploy = need{auth.Rights.Deploy, "Deploying needs the publisher role and ownership of the project."}
	toDelete = need{auth.Rights.Delete, "Only the project's owner (with the publisher role) or an admin can delete it."}
)

func (n need) check(r auth.Rights) error {
	if !r.View() {
		return fail(404, "No such project")
	}
	if !n.has(r) {
		return fail(403, "%s", n.denied)
	}
	return nil
}

// managed loads the project in the path for someone with the right to n.
func (q *req) managed(n need) (*store.Project, auth.Rights, error) {
	p, rights, err := q.project(q.path("name"))
	if err != nil {
		return nil, rights, err
	}
	return p, rights, n.check(rights)
}

// rightsOn checks the user's right to n on the project of some other object.
func (q *req) rightsOn(projectID int64, n need) (*store.Project, auth.Rights, error) {
	p, err := store.ProjectByID(q.s.DB, projectID)
	if err != nil {
		return nil, auth.Rights{}, err
	}
	if p == nil {
		return nil, auth.Rights{}, fail(404, "No such project")
	}
	rights, err := auth.RightsOf(q.s.DB, q.user, p)
	if err != nil {
		return nil, rights, err
	}
	return p, rights, n.check(rights)
}

func (q *req) deployment(n need) (*store.Deployment, *store.Project, error) {
	d, err := store.DeploymentByID(q.s.DB, q.id())
	if err != nil {
		return nil, nil, err
	}
	if d == nil {
		return nil, nil, fail(404, "No such deployment")
	}
	p, _, err := q.rightsOn(d.ProjectID, n)
	return d, p, err
}

func (q *req) job() (*store.Job, *store.Project, error) {
	j, err := store.JobByID(q.s.DB, q.id())
	if err != nil {
		return nil, nil, err
	}
	if j == nil {
		return nil, nil, fail(404, "No such job or report")
	}
	p, _, err := q.rightsOn(j.ProjectID, toManage)
	return j, p, err
}

func (q *req) run() (*store.Run, *store.Job, *store.Project, error) {
	r, err := store.RunByID(q.s.DB, q.id())
	if err != nil {
		return nil, nil, nil, err
	}
	if r == nil {
		return nil, nil, nil, fail(404, "No such run")
	}
	j, err := store.JobByID(q.s.DB, r.JobID)
	if err != nil {
		return nil, nil, nil, err
	}
	if j == nil {
		return nil, nil, nil, fail(404, "No such run")
	}
	p, _, err := q.rightsOn(j.ProjectID, toManage)
	return r, j, p, err
}

// ---- creating and changing projects --------------------------------------------------------

// settings is what the project form and the API can set.
type settings struct {
	Description, GitURL, Branch, GitUsername, GitToken, SSHKey, Visibility, PollInterval string
}

func (q *req) settingsForm() settings {
	return settings{Description: q.form("description"), GitURL: q.form("git_url"), Branch: q.form("branch"),
		GitUsername: q.form("git_username"), GitToken: q.form("git_token"), SSHKey: q.form("ssh_key"),
		Visibility: q.form("visibility"), PollInterval: q.form("poll_interval")}
}

// apply puts the settings into p. Empty credentials leave the stored ones alone.
func (s settings) apply(p *store.Project, box *crypt.Box) error {
	trim := strings.TrimSpace
	if trim(s.GitURL) == "" {
		return fail(400, "Git URL is required")
	}
	if s.Visibility != store.VisibleToAll && s.Visibility != store.Restricted {
		return fail(400, "Invalid visibility")
	}
	poll := 0
	if text := trim(s.PollInterval); text != "" {
		var err error
		if poll, err = strconv.Atoi(text); err != nil {
			return fail(400, "Poll interval must be a whole number of minutes")
		}
		if poll < 1 {
			return fail(400, "Poll interval must be at least 1 minute")
		}
	}
	p.Description, p.GitURL, p.Branch, p.GitUsername = trim(s.Description), trim(s.GitURL), trim(s.Branch), store.Text(trim(s.GitUsername))
	p.Visibility, p.PollInterval = s.Visibility, store.ID(poll)
	if p.Branch == "" {
		p.Branch = "main"
	}
	if t := trim(s.GitToken); t != "" {
		p.GitTokenEnc = store.Text(box.Encrypt(t))
	}
	if k := trim(s.SSHKey); k != "" {
		p.SSHKeyEnc = store.Text(box.Encrypt(k))
	}
	return nil
}

// projectForm is the data of the fields that creating and changing a project share.
type projectForm struct {
	Settings       settings
	HasToken       bool
	HasKey         bool
	ShowVisibility bool
}

func formFor(p *store.Project) projectForm {
	s := settings{Description: p.Description, GitURL: p.GitURL, Branch: p.Branch, GitUsername: string(p.GitUsername), Visibility: p.Visibility}
	if p.PollInterval != 0 {
		s.PollInterval = strconv.FormatInt(int64(p.PollInterval), 10)
	}
	return projectForm{Settings: s, HasToken: p.GitTokenEnc != "", HasKey: p.SSHKeyEnc != ""}
}

func (q *req) newProjectPage(status int, name string, s settings, errText string) error {
	s.GitToken, s.SSHKey = "", ""
	return q.render(status, "project_new.html", struct {
		page
		Name, Error string
		Form        projectForm
	}{q.page(), name, errText, projectForm{Settings: s, ShowVisibility: true}})
}

var errNotCreator = &httpError{403, "Creating projects needs the publisher role."}

func newProjectForm(q *req) error {
	if !auth.CanCreate(q.user) {
		return errNotCreator
	}
	return q.newProjectPage(200, "", settings{Branch: "main"}, "")
}

// errNameTaken is returned by addProject.
var errNameTaken = errors.New("name taken")

// addProject creates a project owned by the current user.
func (q *req) addProject(name string, s settings) (*store.Project, error) {
	p := &store.Project{Name: name, WebhookSecret: crypt.RandomHex(20), OwnerID: store.ID(q.user.ID)}
	if err := s.apply(p, q.s.Box); err != nil {
		return nil, err
	}
	return p, q.s.DB.Tx(func(tx *sqlx.Tx) error {
		if old, err := store.ProjectByName(tx, name); err != nil {
			return err
		} else if old != nil {
			return errNameTaken
		}
		return store.InsertProject(tx, p)
	})
}

func createProject(q *req) error {
	if !auth.CanCreate(q.user) {
		return errNotCreator
	}
	if err := q.required("name", "git_url"); err != nil {
		return err
	}
	name, s := strings.ToLower(strings.TrimSpace(q.form("name"))), q.settingsForm()
	if s.Visibility == "" {
		s.Visibility = store.Restricted
	}
	if s.Branch == "" {
		s.Branch = "main"
	}
	if !manifest.NameRE.MatchString(name) {
		return q.newProjectPage(400, name, s, "Name: lowercase letters, digits and dashes; must start with a letter or digit.")
	}
	p, err := q.addProject(name, s)
	var invalid *httpError
	switch {
	case errors.Is(err, errNameTaken):
		return q.newProjectPage(400, name, s, "A project called "+name+" already exists.")
	case errors.As(err, &invalid):
		return q.newProjectPage(400, name, s, invalid.msg)
	case err != nil:
		return err
	}
	if truthy(q.form("deploy_now")) {
		return q.startDeployment(p)
	}
	return q.redirect("/projects/" + name)
}

func (q *req) startDeployment(p *store.Project) error {
	id, _, err := q.s.deploy.Start(p.ID, "manual")
	if err != nil {
		return err
	}
	return q.redirect("/deployments/" + strconv.FormatInt(id, 10))
}

// changeProject runs change on the project in the path, in a transaction, and
// saves it.
func (q *req) changeProject(n need, change func(tx *sqlx.Tx, p *store.Project) error) (*store.Project, error) {
	p, _, err := q.managed(n)
	if err != nil {
		return nil, err
	}
	err = q.s.DB.Tx(func(tx *sqlx.Tx) error {
		if p, err = store.ProjectByID(tx, p.ID); err != nil {
			return err
		}
		if p == nil {
			return fail(404, "No such project")
		}
		if err := change(tx, p); err != nil {
			return err
		}
		return store.UpdateProject(tx, p)
	})
	return p, err
}

func updateSettings(q *req) error {
	if err := q.required("git_url"); err != nil {
		return err
	}
	p, err := q.changeProject(toDeploy, func(_ *sqlx.Tx, p *store.Project) error {
		if truthy(q.form("clear_credentials")) {
			p.GitTokenEnc, p.SSHKeyEnc = "", ""
		}
		s := q.settingsForm()
		s.Visibility = p.Visibility
		return s.apply(p, q.s.Box)
	})
	if err != nil {
		return err
	}
	return q.redirect("/projects/" + p.Name + "#settings")
}

func deployProject(q *req) error {
	p, _, err := q.managed(toDeploy)
	if err != nil {
		return err
	}
	return q.startDeployment(p)
}

func rotateWebhook(q *req) error {
	p, err := q.changeProject(toDeploy, func(_ *sqlx.Tx, p *store.Project) error {
		p.WebhookSecret = crypt.RandomHex(20)
		return nil
	})
	if err != nil {
		return err
	}
	return q.redirect("/projects/" + p.Name + "#deploy-triggers")
}

func deleteProject(q *req) error {
	p, _, err := q.managed(toDelete)
	if err != nil {
		return err
	}
	if q.form("confirm") != p.Name {
		return fail(400, "Type the project name to confirm deletion")
	}
	if err := q.s.deploy.Delete(q.r.Context(), p.ID); err != nil {
		return err
	}
	return q.redirect("/")
}

// ---- the project page -------------------------------------------------------------------------

// reportRow is everything the project and reports pages show about one report.
type reportRow struct {
	Job       *store.Job
	Doc       *manifest.Doc // nil: not in the live version
	Path      string
	Type      string
	Slug      string
	Last      *store.Run
	Schedule  string
	Next      time.Time
	LatestURL string // "" if it isn't published
	Versions  []reports.Version
}

func (q *req) reportRows(p *store.Project) ([]reportRow, error) {
	live, err := store.Current(q.s.DB, p)
	if err != nil {
		return nil, err
	}
	m := live.Manifest()
	list, err := store.Jobs(q.s.DB, p.ID)
	if err != nil {
		return nil, err
	}
	var rows []reportRow
	for i := range list {
		j := &list[i]
		if !j.IsReport() {
			continue
		}
		d := manifest.Doc{Path: string(j.DocPath)}
		r := reportRow{Job: j, Doc: m.Doc(d.Path), Path: d.Path, Type: d.KindLabel(), Slug: d.Slug(), Next: q.s.jobs.NextRun(j.ID),
			Versions: q.s.reports.Versions(p.Name, d)}
		if spec := j.Spec(); spec != nil {
			r.Schedule = spec.Describe()
		}
		if r.Doc != nil && q.s.reports.Published(p.Name, d) {
			r.LatestURL = q.projectURL(p.Name) + reports.LatestURL(p.Name, d)
		}
		for i := range r.Versions {
			r.Versions[i].URL = q.projectURL(p.Name) + r.Versions[i].URL
		}
		if r.Last, err = store.LastRun(q.s.DB, j.ID); err != nil {
			return nil, err
		}
		rows = append(rows, r)
	}
	return rows, nil
}

type jobRow struct {
	*store.Job
	Last *store.Run
	Next time.Time
}

func (q *req) jobRows(p *store.Project) ([]jobRow, error) {
	list, err := store.Jobs(q.s.DB, p.ID)
	if err != nil {
		return nil, err
	}
	var rows []jobRow
	for i := range list {
		if j := &list[i]; !j.IsReport() {
			last, err := store.LastRun(q.s.DB, j.ID)
			if err != nil {
				return nil, err
			}
			rows = append(rows, jobRow{j, last, q.s.jobs.NextRun(j.ID)})
		}
	}
	return rows, nil
}

// appView is the data of the app's status, which is also refreshed on its own.
type appView struct {
	Project      string
	State        string
	Error        string
	LastActivity store.Time
	URL          string
}

func (q *req) appView(p *store.Project) (appView, error) {
	v := appView{Project: p.Name, State: "none", URL: q.projectURL(p.Name) + "/apps/" + p.Name + "/"}
	a, err := store.AppByProject(q.s.DB, p.ID)
	if err != nil || a == nil {
		return v, err
	}
	v.LastActivity = a.LastActivity
	state, errText, err := q.s.apps.Status(q.r.Context(), p.Name)
	if errors.Is(err, apps.ErrNotAvailable) {
		return v, nil
	}
	v.State, v.Error = state, errText
	return v, err
}

type projectPageData struct {
	page
	P             *store.Project
	Live          *store.Deployment
	Manifest      *manifest.Manifest // of the live version
	DataDir       string
	App           appView
	ForwardTokens bool
	Reports       []reportRow
	HasDocs       bool
	Jobs          []jobRow
	Deployments   []store.Deployment
	Deploying     bool
	Rights        auth.Rights
	Members       []sharing.Member
	HasOwner      bool
	ShareError    string
	SharedWith    string
	Invited       bool
	AllUsers      []store.User
	SearchFails   bool   // the Keycloak realm can't be searched
	PublicURL     string // of the public site; "" if there is none
	Secrets       []store.Secret
	WebhookURL    string
	Form          projectForm
}

// OwnedBy reports whether u owns the project.
func (v projectPageData) OwnedBy(u store.User) bool { return int64(v.P.OwnerID) == u.ID }

func projectPage(q *req) error {
	p, rights, err := q.managed(toManage)
	if err != nil {
		return err
	}
	db, query := q.s.DB, q.r.URL.Query()
	v := projectPageData{page: q.page(), P: p, Rights: rights, DataDir: filepath.Join(q.s.Cfg.DataDir(), p.Name), HasOwner: p.OwnerID != 0,
		ForwardTokens: q.s.Cfg.ForwardAccessTokens, HasDocs: q.s.reports.CurrentRelease(p.Name) != "",
		ShareError: query.Get("share_error"), WebhookURL: q.hostBase() + "/hooks/deploy/" + p.Name, Form: formFor(p),
		SearchFails: q.s.people.RealmSearchFails(q.r.Context())}
	if q.s.Cfg.PublicSiteEnabled() {
		v.PublicURL = q.s.Cfg.PublicSiteURL
	}
	if shared := query.Get("shared"); shared != "" {
		v.SharedWith = shared
		if i := strings.LastIndexByte(shared, ':'); i >= 0 {
			v.SharedWith, v.Invited = shared[:i], shared[i+1:] == sharing.Invited
		}
	}
	var errs [9]error
	v.Live, errs[0] = store.Current(db, p)
	v.Manifest = v.Live.Manifest()
	v.App, errs[1] = q.appView(p)
	v.Reports, errs[2] = q.reportRows(p)
	v.Jobs, errs[3] = q.jobRows(p)
	v.Deployments, errs[4] = store.Deployments(db, p.ID, 15)
	v.Members, errs[5] = sharing.Members(db, p)
	v.Secrets, errs[6] = store.Secrets(db, p.ID)
	active, err := store.ActiveDeployment(db, p.ID)
	v.Deploying, errs[7] = active != nil, err
	if q.user.IsAdmin {
		v.AllUsers, errs[8] = store.Users(db)
	}
	if err := errors.Join(errs[:]...); err != nil {
		return err
	}
	return q.render(200, "project.html", v)
}

func appPartial(q *req) error {
	p, _, err := q.managed(toManage)
	if err != nil {
		return err
	}
	v, err := q.appView(p)
	if err != nil {
		return err
	}
	return q.renderPart("app_status", v)
}

// ---- secrets -------------------------------------------------------------------------------------

func (q *req) saveSecret(p *store.Project, key, value string) error {
	if !manifest.EnvKeyRE.MatchString(key) {
		return fail(400, "Secret names must be valid environment variable names")
	}
	return store.SetSecret(q.s.DB, p.ID, key, q.s.Box.Encrypt(value))
}

func setSecret(q *req) error {
	p, _, err := q.managed(toManage)
	if err != nil {
		return err
	}
	if err := q.required("key", "value"); err != nil {
		return err
	}
	if err := q.saveSecret(p, strings.TrimSpace(q.form("key")), q.form("value")); err != nil {
		return err
	}
	return q.redirect("/projects/" + p.Name + "#secrets")
}

func deleteSecret(q *req) error {
	p, _, err := q.managed(toManage)
	if err != nil {
		return err
	}
	if err := store.DeleteSecret(q.s.DB, p.ID, q.path("key")); err != nil {
		return err
	}
	return q.redirect("/projects/" + p.Name + "#secrets")
}

// ---- sharing ---------------------------------------------------------------------------------------

func (q *req) backToSharing(p *store.Project, query string) error {
	return q.redirect("/projects/" + p.Name + query + "#sharing")
}

// shareSearch answers with the <option>s for the share box. htmx sends the box's
// own value as who; q is accepted too.
func shareSearch(q *req) error {
	p, _, err := q.managed(toManage)
	if err != nil {
		return err
	}
	text := q.r.URL.Query().Get("q")
	if text == "" {
		text = q.r.URL.Query().Get("who")
	}
	people, err := q.s.people.Search(q.r.Context(), q.s.DB, text, 10, p.Internet && q.s.Cfg.PublicSiteEnabled())
	if err != nil {
		return err
	}
	members, err := sharing.Members(q.s.DB, p)
	if err != nil {
		return err
	}
	people = slices.DeleteFunc(people, func(x auth.Person) bool { return sharing.Contains(members, x.Who) })
	return q.renderPart("share_options", people)
}

// grantAccess shares a project in a transaction.
func (q *req) grantAccess(p *store.Project, who, role string) (result string, err error) {
	err = q.s.DB.Tx(func(tx *sqlx.Tx) error {
		result, err = sharing.Share(tx, p, who, role, q.user)
		return err
	})
	return result, err
}

func share(q *req) error {
	p, _, err := q.managed(toManage)
	if err != nil {
		return err
	}
	if err := q.required("who"); err != nil {
		return err
	}
	role := q.form("role")
	if role == "" {
		role = store.RoleViewer
	}
	result, err := q.grantAccess(p, q.form("who"), role)
	var refused sharing.Error
	if errors.As(err, &refused) {
		return q.backToSharing(p, "?share_error="+auth.Quote(refused.Error()))
	} else if err != nil {
		return err
	}
	return q.backToSharing(p, "?shared="+auth.Quote(strings.TrimSpace(q.form("who"))+":"+result))
}

func unshare(q *req) error {
	p, _, err := q.managed(toManage)
	if err != nil {
		return err
	}
	if err := q.required("who"); err != nil {
		return err
	}
	if _, err := sharing.Unshare(q.s.DB, p, q.form("who")); err != nil {
		return err
	}
	return q.backToSharing(p, "")
}

func setVisibility(q *req) error {
	v := q.form("visibility")
	p, err := q.changeProject(toManage, func(_ *sqlx.Tx, p *store.Project) error {
		if v != store.VisibleToAll && v != store.Restricted {
			return fail(400, "Invalid visibility")
		}
		p.Visibility = v
		return nil
	})
	if err != nil {
		return err
	}
	return q.backToSharing(p, "")
}

// setInternet makes the project reachable on the public site. Switching it off
// keeps the shares of people from the internet but locks them out.
func setInternet(q *req) error {
	p, err := q.changeProject(toManage, func(_ *sqlx.Tx, p *store.Project) error {
		if !q.user.IsAdmin {
			return fail(403, "Only admins can make a project reachable from the internet.")
		}
		if !q.s.Cfg.PublicSiteEnabled() {
			return fail(400, "The public site isn't configured.")
		}
		p.Internet = q.form("internet") == "on"
		return nil
	})
	if err != nil {
		return err
	}
	return q.backToSharing(p, "")
}

func setOwner(q *req) error {
	p, err := q.changeProject(toManage, func(tx *sqlx.Tx, p *store.Project) error {
		if !q.user.IsAdmin {
			return fail(403, "Only admins can change a project's owner.")
		}
		id, _ := strconv.ParseInt(q.form("user_id"), 10, 64)
		owner, err := store.UserByID(tx, id)
		if err != nil {
			return err
		}
		old := p.OwnerID
		p.OwnerID = 0
		if owner != nil {
			p.OwnerID = store.ID(owner.ID)
			if _, err := store.DeleteGrant(tx, owner.ID, p.ID); err != nil {
				return err
			}
		}
		if old == 0 || old == p.OwnerID {
			return nil
		}
		role, err := store.GrantRole(tx, int64(old), p.ID)
		if err != nil || role != "" {
			return err
		}
		return store.SetGrant(tx, int64(old), p.ID, store.RoleCoowner) // the old owner keeps access
	})
	if err != nil {
		return err
	}
	return q.backToSharing(p, "")
}

// ---- the app -----------------------------------------------------------------------------------------

func startApp(q *req) error {
	p, _, err := q.managed(toManage)
	if err != nil {
		return err
	}
	if _, err := q.s.apps.EnsureRunning(q.r.Context(), p.Name); errors.Is(err, apps.ErrNotAvailable) {
		return fail(400, "This project has no deployed app")
	} else if err != nil {
		return err
	}
	return q.redirect("/projects/" + p.Name + "#app")
}

func stopApp(q *req) error {
	p, _, err := q.managed(toManage)
	if err != nil {
		return err
	}
	if err := q.s.apps.Stop(q.r.Context(), p.Name, "stopped by "+q.user.Username); err != nil {
		return err
	}
	return q.redirect("/projects/" + p.Name + "#app")
}

func appLogs(q *req) error {
	p, _, err := q.managed(toManage)
	if err != nil {
		return err
	}
	text, err := q.s.apps.Logs(q.r.Context(), p.Name)
	if err != nil {
		return err
	}
	return q.text(200, text)
}

// ---- deployments ----------------------------------------------------------------------------------------

// logView is the data of the "log" part: the text of a finished log, or where to
// stream a growing one from.
type logView struct {
	Finished  bool
	Text      string
	StreamURL string
}

func deploymentPage(q *req) error {
	d, p, err := q.deployment(toManage)
	if err != nil {
		return err
	}
	v := logView{Finished: d.Finished(), StreamURL: q.r.URL.Path + "/log"}
	if v.Finished {
		v.Text = core.Tail(q.s.DeploymentLog(d.ID))
	}
	return q.render(200, "deployment.html", struct {
		page
		D    *store.Deployment
		P    *store.Project
		Live bool
		Log  logView
	}{q.page(), d, p, int64(p.CurrentDeploymentID) == d.ID, v})
}

func deploymentLog(q *req) error {
	d, _, err := q.deployment(toManage)
	if err != nil {
		return err
	}
	return q.streamLog(q.s.DeploymentLog(d.ID), func() (bool, error) {
		d, err := store.DeploymentByID(q.s.DB, d.ID)
		return d == nil || d.Finished(), err
	})
}

func activateDeployment(q *req) error {
	d, p, err := q.deployment(toDeploy)
	if err != nil {
		return err
	}
	if err := q.s.deploy.Rollback(q.r.Context(), d.ID); errors.Is(err, deploy.ErrImageGone) {
		return fail(400, "%v", err)
	} else if err != nil {
		return err
	}
	return q.redirect("/projects/" + p.Name + "#deployments")
}

// ---- jobs and runs -------------------------------------------------------------------------------------------

func jobPage(q *req) error {
	j, p, err := q.job()
	if err != nil {
		return err
	}
	runs, err := store.Runs(q.s.DB, j.ID, -1)
	if err != nil {
		return err
	}
	return q.render(200, "job.html", struct {
		page
		J    *store.Job
		P    *store.Project
		Next time.Time
		Runs []store.Run
	}{q.page(), j, p, q.s.jobs.NextRun(j.ID), runs})
}

var errNotDeployed = errors.New("no live deployment")

// startRun starts a job and returns the run, or the one that is active already.
func (q *req) startRun(jobID int64, trigger string) (*store.Run, error) {
	id, err := q.s.jobs.Enqueue(jobID, trigger)
	if err != nil {
		return nil, err
	}
	var r *store.Run
	if id != 0 {
		r, err = store.RunByID(q.s.DB, id)
	} else {
		r, err = store.ActiveRun(q.s.DB, jobID)
	}
	if err == nil && r == nil {
		err = errNotDeployed
	}
	return r, err
}

func runJob(q *req) error {
	j, _, err := q.job()
	if err != nil {
		return err
	}
	r, err := q.startRun(j.ID, "manual")
	if errors.Is(err, errNotDeployed) {
		return fail(400, "The project has no active deployment")
	} else if err != nil {
		return err
	}
	return q.redirect("/runs/" + strconv.FormatInt(r.ID, 10))
}

func toggleJob(q *req) error {
	j, p, err := q.job()
	if err != nil {
		return err
	}
	if err := store.ToggleJob(q.s.DB, j.ID); err != nil {
		return err
	}
	q.s.jobs.SyncSchedules()
	return q.redirect("/projects/" + p.Name + "#" + j.Section())
}

func runPage(q *req) error {
	r, j, p, err := q.run()
	if err != nil {
		return err
	}
	v := logView{Finished: r.Finished(), StreamURL: q.r.URL.Path + "/log"}
	if v.Finished {
		v.Text = core.Tail(q.s.RunLog(r.ID))
	}
	return q.render(200, "run.html", struct {
		page
		R   *store.Run
		J   *store.Job
		P   *store.Project
		Log logView
	}{q.page(), r, j, p, v})
}

func runLog(q *req) error {
	r, _, _, err := q.run()
	if err != nil {
		return err
	}
	return q.streamLog(q.s.RunLog(r.ID), func() (bool, error) {
		r, err := store.RunByID(q.s.DB, r.ID)
		return r == nil || r.Finished(), err
	})
}

func cancelRun(q *req) error {
	r, _, _, err := q.run()
	if err != nil {
		return err
	}
	if err := q.s.jobs.Cancel(q.r.Context(), r.ID); err != nil {
		return err
	}
	return q.redirect("/runs/" + strconv.FormatInt(r.ID, 10))
}

// ---- calendar schedules (reports and jobs) --------------------------------------------------------------------

// preview is the data of the "schedule_preview" part.
type preview struct {
	Error    string
	Describe string
	Warning  string
	Runs     []time.Time
}

func previewOf(s *schedule.Spec) preview {
	return preview{Describe: s.Describe(), Warning: s.Warning(), Runs: s.NextRuns(5, time.Now())}
}

func (q *req) schedulePage(status int, j *store.Job, p *store.Project, errText string) error {
	spec := j.Spec()
	if spec == nil {
		spec = schedule.Default(q.s.Cfg.Timezone, q.s.Cfg.Location())
	}
	v := struct {
		page
		J         *store.Job
		P         *store.Project
		DocType   string
		Spec      *schedule.Spec
		Error     string
		Preview   preview
		Timezones []string
		Weekdays  []string
		Minutes   []int
	}{page: q.page(), J: j, P: p, Spec: spec, Error: errText, Timezones: schedule.Timezones(), Weekdays: schedule.WeekdayNames,
		Minutes: schedule.Minutes}
	if j.IsReport() {
		v.DocType = manifest.Doc{Path: string(j.DocPath)}.KindLabel()
	}
	if v.Preview = previewOf(spec); errText != "" {
		v.Preview = preview{Error: errText}
	}
	return q.render(status, "schedule.html", v)
}

func (q *req) parseSchedule() (*schedule.Spec, error) {
	return schedule.Parse(schedule.Form{Frequency: q.form("frequency"), Start: q.form("start"), Hour: q.form("hour"),
		Minute: q.form("minute"), Timezone: q.form("timezone"), Weekdays: q.formList("weekdays"), MonthDay: q.form("month_day")})
}

func scheduleForm(q *req) error {
	j, p, err := q.job()
	if err != nil {
		return err
	}
	return q.schedulePage(200, j, p, "")
}

// setSpec saves a job's calendar schedule; nil removes it: the job falls back to
// its cron line from platform.toml, if any.
func (q *req) setSpec(jobID int64, spec *schedule.Spec) error {
	text := store.Text("")
	if spec != nil {
		text = store.Text(spec.JSON())
	}
	if err := store.SetSchedule(q.s.DB, jobID, text); err != nil {
		return err
	}
	q.s.jobs.SyncSchedules()
	return nil
}

func saveSchedule(q *req) error {
	j, p, err := q.job()
	if err != nil {
		return err
	}
	spec, err := q.parseSchedule()
	if err != nil {
		return q.schedulePage(400, j, p, err.Error())
	}
	if err := q.setSpec(j.ID, spec); err != nil {
		return err
	}
	return q.redirect("/projects/" + p.Name + "#" + j.Section())
}

func previewSchedule(q *req) error {
	if _, _, err := q.job(); err != nil {
		return err
	}
	spec, err := q.parseSchedule()
	if err != nil {
		return q.renderPart("schedule_preview", preview{Error: err.Error()})
	}
	return q.renderPart("schedule_preview", previewOf(spec))
}

func deleteSchedule(q *req) error {
	j, p, err := q.job()
	if err != nil {
		return err
	}
	if j.IsReport() {
		live, err := store.Current(q.s.DB, p)
		if err != nil {
			return err
		}
		if live.Manifest().Doc(string(j.DocPath)) == nil { // gone from platform.toml: only its schedule kept it here
			if err := store.DeleteJob(q.s.DB, j.ID); err != nil {
				return err
			}
		}
	}
	if err := q.setSpec(j.ID, nil); err != nil {
		return err
	}
	return q.redirect("/projects/" + p.Name + "#" + j.Section())
}
