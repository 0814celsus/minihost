package web

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"minihost/internal/coretest"
	"minihost/internal/store"
)

// salesTeam is a project with people in every role. cora is a co-owner, cpub a
// co-owner who is a publisher too.
func salesTeam(p *platform) (*store.Project, map[string]*store.User) {
	users := map[string]*store.User{"admin": p.user("admin", isAdmin), "pat": p.user("pat", isPublisher), "cora": p.user("cora"),
		"cpub": p.user("cpub", isPublisher), "vic": p.user("vic"), "out": p.user("out")}
	proj := p.project("sales", emptyManifest, func(x *store.Project) { x.OwnerID = store.ID(users["pat"].ID) })
	p.grant(users["cora"], proj, store.RoleCoowner)
	p.grant(users["cpub"], proj, store.RoleCoowner)
	p.grant(users["vic"], proj, store.RoleViewer)
	return proj, users
}

func TestPermissionMatrix(t *testing.T) {
	for _, c := range []struct {
		who            string
		page           int
		deploy, remove bool
	}{
		{"admin", 200, true, true},
		{"pat", 200, true, true},
		{"cpub", 200, true, false},
		{"cora", 200, false, false},
		{"vic", 403, false, false},
		{"out", 404, false, false}, // the project looks nonexistent
	} {
		t.Run(c.who, func(t *testing.T) {
			p := newPlatform(t)
			salesTeam(p)
			b := p.as(c.who)
			b.get("/projects/sales").want(c.page)
			if got := b.post("/projects/sales/settings", "git_url", "/y.git"); (got.Status == 303) != c.deploy {
				t.Errorf("settings: %d", got.Status)
			}
			if got := b.post("/projects/sales/deploy"); (got.Status == 303) != c.deploy {
				t.Errorf("deploy: %d", got.Status)
			}
			p.settle()
			if got := b.post("/projects/sales/delete", "confirm", "sales"); (got.Status == 303) != c.remove {
				t.Errorf("delete: %d", got.Status)
			}
		})
	}
}

// Every route that shows or changes something about a project refuses strangers
// and viewers.
func TestManagementRoutesNeedRights(t *testing.T) {
	p := newPlatform(t)
	proj, _ := salesTeam(p)
	j := p.etlJob(proj)
	run := &store.Run{JobID: j.ID, Status: store.Success, Trigger: "manual"}
	must(t, store.InsertRun(p.DB, run))
	job, r, d := itoa(j.ID), itoa(run.ID), itoa(int64(proj.CurrentDeploymentID))
	vic, out, anyone := p.as("vic"), p.as("out"), p.browser(home)
	anyone.get("/login")
	for _, route := range []string{
		"GET /projects/sales/partials/app", "POST /projects/sales/webhook/rotate", "POST /projects/sales/secrets", "POST /projects/sales/secrets/X/delete",
		"GET /projects/sales/share/search", "POST /projects/sales/share", "POST /projects/sales/share/remove", "POST /projects/sales/visibility",
		"POST /projects/sales/internet", "POST /projects/sales/owner", "POST /projects/sales/app/start", "POST /projects/sales/app/stop",
		"GET /projects/sales/app/logs", "GET /deployments/" + d, "GET /deployments/" + d + "/log", "POST /deployments/" + d + "/activate",
		"GET /jobs/" + job, "POST /jobs/" + job + "/run", "POST /jobs/" + job + "/toggle", "GET /runs/" + r, "GET /runs/" + r + "/log",
		"POST /runs/" + r + "/cancel", "GET /schedules/" + job, "POST /schedules/" + job, "POST /schedules/" + job + "/preview",
		"POST /schedules/" + job + "/delete",
	} {
		method, path, _ := strings.Cut(route, " ")
		send := func(b *browser) answer {
			if method == "GET" {
				return b.get(path)
			}
			return b.post(path)
		}
		if got := send(vic).Status; got != 403 {
			t.Errorf("%s as a viewer: %d", route, got)
		}
		if got := send(out).Status; got != 404 {
			t.Errorf("%s as a stranger: %d", route, got)
		}
		if got := send(anyone); got.Status != 303 || !strings.HasPrefix(got.Location(), "/login?next=") {
			t.Errorf("%s without a login: %d", route, got.Status)
		}
		if method == "POST" {
			if got := p.as("admin").do("POST", path, "", "").Status; got != 403 {
				t.Errorf("%s without a CSRF token: %d", route, got)
			}
		}
	}
	for _, path := range []string{"/jobs/99", "/runs/99", "/deployments/99", "/schedules/99", "/jobs/abc", "/projects/nope"} {
		p.as("admin").get(path).want(404)
	}
}

func TestProjectPageShowsOnlyAllowedControls(t *testing.T) {
	p := newPlatform(t)
	salesTeam(p)
	p.as("cora").get("/projects/sales").want(200).has(`id="sharing"`, "you are a co-owner").
		lacks("Deploy latest", `id="settings"`, "Delete project", "hooksecret")
	p.as("pat").get("/projects/sales").want(200).has("Deploy latest", "Delete project", "you are the owner", "hooksecret").lacks("Change owner")
	p.as("admin").get("/projects/sales").want(200).has("Change owner", "you are an admin")
}

func TestPortal(t *testing.T) {
	p := newPlatform(t)
	vic := p.user("vic")
	p.user("admin", isAdmin)
	p.grant(vic, p.project("granted", appManifest), store.RoleViewer)
	p.project("everyone", "", forAll)
	p.project("secretproj", "")
	p.as("vic").get("/").want(200).has("granted", "everyone", `href="/apps/granted/"`, "2 projects").lacks("secretproj", "New project", "/projects/granted")
	b := p.as("admin")
	b.get("/").want(200).has("secretproj", "New project", `href="/projects/granted"`)
	b.get("/projects/secretproj").want(200).has("not deployed yet")
}

func TestCreateProject(t *testing.T) {
	p := newPlatform(t)
	pat := p.user("pat", isPublisher)
	p.user("vic")
	vic := p.as("vic")
	vic.get("/projects/new").want(403)
	vic.post("/projects", "name", "x", "git_url", "/x.git").want(403)

	b := p.as("pat")
	b.get("/projects/new").want(200).has(`name="git_url"`, `value="main"`)
	b.post("/projects", "name", "Bad Name", "git_url", "/x.git").want(400).has("lowercase", `value="/x.git"`, `name="branch" value="main"`)
	b.post("/projects", "name", "good").want(422)
	b.post("/projects", "name", "good", "git_url", "/x.git", "poll_interval", "0").want(400).has("at least 1 minute")
	b.post("/projects", "name", "good", "git_url", "/x.git", "git_token", "t0ken", "poll_interval", "5").want(303).goesTo("/projects/good")
	b.post("/projects", "name", "good", "git_url", "/x.git").want(400).has("already exists")
	b.get("/projects/good").want(200).has("every 5 min", "stored – leave empty to keep").lacks("t0ken")

	proj, err := store.ProjectByName(p.DB, "good")
	must(t, err)
	if int64(proj.OwnerID) != pat.ID || proj.Visibility != store.Restricted || proj.Branch != "main" {
		t.Errorf("%+v", proj)
	}
	if plain, err := p.Box.Decrypt(string(proj.GitTokenEnc)); err != nil || plain != "t0ken" {
		t.Error(plain, err)
	}
	b.post("/projects/good/settings", "git_url", "/y.git").want(303)
	if after := p.reload(proj); after.GitTokenEnc != proj.GitTokenEnc || after.GitURL != "/y.git" || after.PollInterval != 0 {
		t.Errorf("%+v", after)
	}
	b.post("/projects/good/settings", "git_url", "/y.git", "clear_credentials", "true").want(303)
	if after := p.reload(proj); after.GitTokenEnc != "" {
		t.Error("the token is still there")
	}
	b.post("/projects/good/webhook/rotate").want(303)
	if after := p.reload(proj); after.WebhookSecret == proj.WebhookSecret {
		t.Error("the secret didn't change")
	}
	b.post("/projects/good/delete", "confirm", "god").want(400)
	b.post("/projects/good/delete", "confirm", "good").want(303).goesTo("/")
	b.get("/projects/good").want(404)
}

func TestSecrets(t *testing.T) {
	p := newPlatform(t)
	p.user("admin", isAdmin)
	proj := p.project("sales", "")
	b := p.as("admin")
	b.post("/projects/sales/secrets", "key", "bad-key", "value", "x").want(400).has("environment variable")
	b.post("/projects/sales/secrets", "key", "API_KEY", "value", " s3cret ").want(303).goesTo("/projects/sales#secrets")
	list, err := store.Secrets(p.DB, proj.ID)
	must(t, err)
	if plain, err := p.Box.Decrypt(list[0].ValueEnc); err != nil || plain != " s3cret " {
		t.Errorf("%q %v", plain, err)
	}
	b.get("/projects/sales").want(200).has("API_KEY").lacks("s3cret")
	b.post("/projects/sales/secrets/API_KEY/delete").want(303)
	b.get("/projects/sales").want(200).lacks("API_KEY")
}

// ---- sharing ----------------------------------------------------------------------------

func TestSharing(t *testing.T) {
	p := newPlatform(t)
	proj, users := salesTeam(p)
	b := p.as("cora")
	b.post("/projects/sales/share", "who", "out", "role", "viewer").want(303).goesTo("/projects/sales?shared=out%3Agranted#sharing")
	b.get("/projects/sales?shared=out%3Agranted").want(200).has("Shared with out.")
	b.post("/projects/sales/share", "who", "OUT", "role", "coowner").want(303)
	if got := p.role(users["out"], proj); got != store.RoleCoowner {
		t.Error(got)
	}
	b.post("/projects/sales/share/remove", "who", "out").want(303)
	if got := p.role(users["out"], proj); got != "" {
		t.Error(got)
	}
	refused := b.post("/projects/sales/share", "who", "pat", "role", "viewer").want(303)
	u, err := url.Parse(refused.Location())
	must(t, err)
	if got := u.Query().Get("share_error"); got != "pat owns this project already." {
		t.Error(got)
	}
	b.get(refused.Location()).want(200).has("pat owns this project already.")

	b.post("/projects/sales/share", "who", "Newbie", "role", "coowner").want(303).goesTo("/projects/sales?shared=Newbie%3Ainvited#sharing")
	b.get("/projects/sales").want(200).has("newbie", "invited, gets access at first login")
	admin := p.as("admin")
	admin.post("/users", "username", "newbie", "password", testPassword).want(303)
	newbie, err := store.UserByName(p.DB, "newbie")
	must(t, err)
	if got := p.role(newbie, proj); got != store.RoleCoowner {
		t.Errorf("the invite wasn't claimed: %q", got)
	}
	b.get("/projects/sales").want(200).lacks("invited, gets access at first login")
}

func TestVisibilityAndOwner(t *testing.T) {
	p := newPlatform(t)
	proj, users := salesTeam(p)
	out := p.as("out")
	out.get("/reports/sales").want(404)
	pat := p.as("pat")
	pat.post("/projects/sales/visibility", "visibility", "world").want(400)
	pat.post("/projects/sales/visibility", "visibility", "all_users").want(303)
	out.get("/reports/sales").want(200)
	pat.post("/projects/sales/owner", "user_id", itoa(users["cora"].ID)).want(403)
	p.as("admin").post("/projects/sales/owner", "user_id", itoa(users["cora"].ID)).want(303)
	if got := p.reload(proj); int64(got.OwnerID) != users["cora"].ID {
		t.Errorf("owner %d", got.OwnerID)
	}
	if got := p.role(users["cora"], proj); got != "" {
		t.Errorf("the owner still has a grant: %s", got)
	}
	if got := p.role(users["pat"], proj); got != store.RoleCoowner {
		t.Errorf("the old owner has the role %q", got)
	}
	p.as("admin").post("/projects/sales/owner", "user_id", "").want(303)
	if got := p.reload(proj); got.OwnerID != 0 {
		t.Errorf("owner %d", got.OwnerID)
	}
	p.as("admin").get("/projects/sales").want(200).has("No owner")
}

func TestShareSearchInAccounts(t *testing.T) {
	p := newPlatform(t)
	salesTeam(p)
	p.user("anna", func(u *store.User) { u.Email = "anna@x.org" })
	b := p.as("pat")
	b.get("/projects/sales/share/search?who=an").want(200).has(`value="anna"`, "anna@x.org")
	b.get("/projects/sales/share/search?q=vic").want(200).lacks(`value="vic"`) // a member already
	b.get("/projects/sales").want(200).lacks("hx-vals", "Searching the Keycloak realm")
}

// ---- forwardAuth -----------------------------------------------------------------------------

func (b *browser) verify(uri string, headers ...string) answer {
	b.p.t.Helper()
	return b.get("/auth/verify", append([]string{"X-Forwarded-Uri", uri}, headers...)...)
}

func TestForwardAuth(t *testing.T) {
	p := newPlatform(t)
	p.user("admin", isAdmin)
	vic := p.user("vic")
	sales := p.project("sales", "")
	p.project("open", "", forAll)

	anyone := p.browser(home)
	anyone.verify("/apps/sales/?tab=2").want(302).goesTo("/login?next=%2Fapps%2Fsales%2F%3Ftab%3D2")
	anyone.verify("/docs/sales/", "X-Forwarded-Host", "platform.internal", "X-Forwarded-Proto", "https").want(302).
		goesTo("https://platform.internal/login?next=%2Fdocs%2Fsales%2F")
	if got := anyone.verify("/docs/sales/", "Accept", "application/json", "X-Platform-User", "root").want(401).Header; got.Get("X-Platform-User") != "" {
		t.Error("a name for someone who isn't logged in")
	}

	b := p.as("vic")
	b.verify("/apps/sales/").want(403)
	b.verify("/docs/nope/").want(403) // doesn't tell that it is missing
	b.verify("/docs/open/report.html").want(200)
	p.grant(vic, sales, store.RoleViewer)
	h := b.verify("/apps/sales/session/abc").want(200).Header
	if h.Get("X-Platform-User") != "vic" {
		t.Error(h)
	}
	// sent even when empty, so Traefik replaces a header the client has set
	for _, name := range []string{"X-Platform-Email", "X-Platform-Access-Token"} {
		if v := h.Values(name); len(v) != 1 || v[0] != "" {
			t.Errorf("%s: %q", name, v)
		}
	}
	vic.Email = "vic@example.org"
	must(t, store.UpdateUser(p.DB, vic))
	if got := b.verify("/apps/sales/").Header.Get("X-Platform-Email"); got != "vic@example.org" {
		t.Error(got)
	}

	admin := p.as("admin")
	admin.verify("/docs/sales/").want(200)
	admin.verify("/docs/nope/").want(404)
	admin.verify("/docs/sales/report.html?v=1.2&p=../x").want(200)
	for _, uri := range []string{"", "/", "/static/x", "/appsales/", "/docs", "/apps/", "/docs/sales/../other/x", "/docs/sales/%2e%2e/other/",
		"/docs/sales%2f..%2fother/", "/apps/sales/./x", `/docs/sales\..\x`, "/docs/sales/.."} {
		if got := admin.verify(uri).Status; got != 403 {
			t.Errorf("%q: %d", uri, got)
		}
	}
}

// ---- apps ------------------------------------------------------------------------------------------

func TestAppWakesUp(t *testing.T) {
	p := newPlatform(t)
	p.user("admin", isAdmin)
	vic := p.user("vic")
	proj := p.project("shiny", appManifest)
	must(t, store.AddApp(p.DB, proj.ID))
	p.grant(vic, proj, store.RoleViewer)
	p.docker.AddImage("img")

	b := p.as("vic")
	p.browser(home).get("/apps/shiny/x").want(303).goesTo("/login?next=%2Fapps%2Fshiny%2Fx")
	b.get("/apps/shiny").want(301).goesTo("/apps/shiny/")
	b.get("/api/apps/shiny/status").want(200).has(`"state":"stopped"`)
	b.do("POST", "/apps/shiny/x", "", "").want(503).has(`"state":"stopped"`)
	if n := len(p.docker.Started()); n != 0 {
		t.Fatalf("%d containers", n)
	}
	b.get("/apps/shiny/").want(503).has("Starting shiny")
	coretest.Eventually(t, "the app runs", func() bool { return strings.Contains(b.get("/api/apps/shiny/status").Body, `"running"`) })
	if n := len(p.docker.Started()); n != 1 {
		t.Errorf("%d containers", n)
	}
	b.post("/api/apps/shiny/stop").want(403)
	p.as("admin").get("/projects/shiny").want(200).has("Shiny app <code>app.R</code>", "port 3838", "s-running")
	p.as("admin").get("/projects/shiny/partials/app").want(200).has("/api/apps/shiny/stop").lacks("<html")
	p.as("admin").post("/api/apps/shiny/stop").want(200)
	b.get("/api/apps/shiny/status").want(200).has(`"state":"stopped"`)
	b.do("POST", "/api/apps/shiny/start", "", "").want(403) // no CSRF token
	b.do("POST", "/api/apps/shiny/start", "", "", "X-CSRF-Token", b.csrf()).want(200).has(`"state"`)
	coretest.Eventually(t, "the app runs", func() bool { return strings.Contains(b.get("/api/apps/shiny/status").Body, `"running"`) })
	p.as("admin").get("/projects/shiny/app/logs").want(200)
	p.as("admin").post("/projects/shiny/app/stop").want(303).goesTo("/projects/shiny#app")
}

func TestFailedAppShowsItsErrorToManagersOnly(t *testing.T) {
	p := newPlatform(t)
	p.user("admin", isAdmin)
	p.user("vic")
	proj := p.project("shiny", appManifest, forAll)
	must(t, store.AddApp(p.DB, proj.ID))
	must(t, store.SetAppState(p.DB, "shiny", store.AppFailed, "", "no package called <dplyr>"))
	p.as("vic").get("/apps/shiny/").want(503).has("shiny couldn't start", "Try again").lacks("dplyr", "Full logs")
	p.as("admin").get("/apps/shiny/").want(503).has("no package called &lt;dplyr&gt;", "Full logs")
	p.as("vic").get("/api/apps/shiny/status").want(200).has(`"error":null`)
	if n := len(p.docker.Started()); n != 0 {
		t.Error("a failed app was started by a page load")
	}
}

func TestNoApp(t *testing.T) {
	p := newPlatform(t)
	p.user("admin", isAdmin)
	p.project("sales", emptyManifest)
	b := p.as("admin")
	b.get("/apps/sales/").want(404).has("No app here")
	b.get("/apps/nope/").want(404)
	b.get("/api/apps/sales/status").want(404)
	b.post("/projects/sales/app/start").want(400).has("no deployed app")
}

// ---- deployments, jobs and runs ---------------------------------------------------------------------

func TestDeploymentPages(t *testing.T) {
	p := newPlatform(t)
	p.user("admin", isAdmin)
	proj := p.project("sales", emptyManifest)
	b := p.as("admin")
	to := b.post("/projects/sales/deploy").want(303).Location()
	coretest.Eventually(t, "the deployment fails", func() bool { return strings.Contains(b.get(to).Body, `</h1><span class="badge s-failed">`) })
	page := b.get(to).want(200).has("Deployment #", `class="error"`, "nowhere.git", `<pre class="log"`)
	if !regexp.MustCompile(`<h1>Deployment #\d+</h1><span class="badge s-failed"`).MatchString(page.Body) {
		t.Error(page.Body)
	}
	stream := b.get(to + "/log").want(200).has("event: done")
	if got := stream.Header.Get("Content-Type"); got != "text/event-stream; charset=utf-8" {
		t.Error(got)
	}

	old := &store.Deployment{ProjectID: proj.ID, Status: store.Success, Trigger: "manual", CommitSHA: "0ld", ImageTag: "old", ManifestJSON: store.Text(emptyManifest)}
	must(t, store.InsertDeployment(p.DB, old))
	activate := "/deployments/" + itoa(old.ID) + "/activate"
	b.get("/projects/sales").want(200).has(activate, "Roll back to this")
	b.post(activate).want(400).has("image")
	p.docker.AddImage("old")
	b.post(activate).want(303).goesTo("/projects/sales#deployments")
	coretest.Eventually(t, "the rollback", func() bool { return strings.Contains(b.get("/deployments/"+itoa(old.ID)).Body, "rollback complete") })
	if got := int64(p.reload(proj).CurrentDeploymentID); got != old.ID {
		t.Errorf("live: %d", got)
	}
}

func TestRunAJob(t *testing.T) {
	p := newPlatform(t)
	p.user("admin", isAdmin)
	proj := p.project("sales", jobManifest)
	j := p.etlJob(proj)
	p.docker.AddImage("img")
	p.docker.Run = staying
	b := p.as("admin")
	page := "/jobs/" + itoa(j.ID)
	b.get("/projects/sales").want(200).has(`<a href="`+page+`"><strong>etl</strong>`, "<code>0 2 * * *</code>")
	b.get(page).want(200).has("python etl.py", "No runs yet", "Pause schedule")

	to := b.post(page + "/run").want(303).Location()
	b.post(page + "/run").want(303).goesTo(to) // one at a time
	coretest.Eventually(t, "the job runs", func() bool { return strings.Contains(b.get(to).Body, "Stop run") })
	b.get(to).want(200).has("new EventSource(", to[len("/runs"):]+`/log"`)
	b.post(to + "/cancel").want(303).goesTo(to)
	coretest.Eventually(t, "the run ends", func() bool { return strings.Contains(b.get(to).Body, "Run again") })
	b.get(to).want(200).has("etl · run #")
	b.get(page).want(200).lacks("No runs yet")

	b.post(page + "/toggle").want(303).goesTo("/projects/sales#jobs")
	b.get(page).want(200).has("Resume schedule")
	p.project("empty", "")
	must(t, store.SetCurrentDeployment(p.DB, proj.ID, 0))
	b.post(page + "/run").want(400).has("no active deployment")
}

func TestLogStream(t *testing.T) {
	p := newPlatform(t)
	p.user("admin", isAdmin)
	proj := p.project("sales", jobManifest)
	run := &store.Run{JobID: p.etlJob(proj).ID, Status: store.Running, Trigger: "manual"}
	must(t, store.InsertRun(p.DB, run))
	path := p.RunLog(run.ID)
	must(t, os.WriteFile(path, []byte("first\nhalf \xc3"), 0o644))
	b := p.as("admin")

	srv := httptest.NewServer(p)
	defer srv.Close()
	get := func(last string) (*http.Response, func(want string)) {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		t.Cleanup(cancel)
		r, _ := http.NewRequestWithContext(ctx, "GET", srv.URL+"/runs/"+itoa(run.ID)+"/log", nil)
		r.AddCookie(&http.Cookie{Name: sessionCookie, Value: b.cookies[sessionCookie]})
		if last != "" {
			r.Header.Set("Last-Event-ID", last)
		}
		res, err := http.DefaultClient.Do(r)
		must(t, err)
		return res, func(want string) {
			t.Helper()
			buf := make([]byte, len(want))
			for n := 0; n < len(buf); {
				m, err := res.Body.Read(buf[n:])
				if n += m; err != nil && n < len(buf) {
					t.Fatalf("%q: %v", buf[:n], err)
				}
			}
			if string(buf) != want {
				t.Fatalf("got %q, not %q", buf, want)
			}
		}
	}
	_, expect := get("")
	expect("id: 11\ndata: \"first\\nhalf \"\n\n") // the half character waits for its other half
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	must(t, err)
	_, _ = f.WriteString("\xa4\n")
	must(t, f.Close())
	expect("id: 14\ndata: \"ä\\n\"\n\n")
	_, resumed := get("11")
	resumed("id: 14\ndata: \"ä\\n\"\n\n")
	must(t, store.FinishRun(p.DB, run.ID, store.Success, nil, ""))
	expect("event: done\ndata: {}\n\n")
	resumed("event: done\ndata: {}\n\n")

}

// ---- schedules ------------------------------------------------------------------------------------------

func TestReportSchedule(t *testing.T) {
	p := newPlatform(t)
	p.user("admin", isAdmin)
	vic := p.user("vic")
	proj := p.project("sales", reportManifest)
	p.grant(vic, proj, store.RoleViewer)
	j := p.reportJob(proj)
	page := "/schedules/" + itoa(j.ID)
	form := func(change ...string) []string {
		return append([]string{"frequency", "weekly", "start", "2026-10-12", "hour", "7", "minute", "15", "timezone", "Europe/Vienna"}, change...)
	}
	b := p.as("admin")
	b.get(page).want(200).has(`type="date"`, "Every day at 06:00", "Schedule a report", `<option selected>UTC</option>`, `value="daily" checked`)
	ok := b.post(page+"/preview", form("weekdays", "0", "weekdays", "4")...).want(200).has("Every Monday and Friday at 07:15 (Europe/Vienna)")
	if n := strings.Count(ok.Body, "<li>"); n != 5 {
		t.Errorf("%d runs", n)
	}
	b.post(page+"/preview", form()...).want(200).has("Pick at least one weekday", `class="error"`)
	b.post(page, form("frequency", "x")...).want(400)
	b.post(page, append(form(), "weekdays", "0", "weekdays", "4")...).want(303).goesTo("/projects/sales#reports")
	b.get("/projects/sales").want(200).has("Every Monday and Friday at 07:15", "Edit schedule", "report.qmd", "next ")
	b.get(page).want(200).has(`name="weekdays" value="4" checked`, `value="weekly" checked`, "Remove schedule")

	viewer := p.as("vic")
	viewer.get("/reports/sales").want(200).has("report.qmd", "Not rendered yet", "Every Monday and Friday")
	viewer.get(page).want(403)
	b.post(page + "/delete").want(303).goesTo("/projects/sales#reports")
	after, err := store.JobByID(p.DB, j.ID)
	must(t, err)
	if after == nil || after.ScheduleSpec != "" {
		t.Errorf("%+v", after)
	}
	// a report that is gone from platform.toml goes with its schedule
	must(t, store.SetCurrentDeployment(p.DB, proj.ID, 0))
	b.post(page + "/delete").want(303)
	if gone, err := store.JobByID(p.DB, j.ID); err != nil || gone != nil {
		t.Error(gone, err)
	}
}

func TestJobSchedule(t *testing.T) {
	p := newPlatform(t)
	p.user("admin", isAdmin)
	j := p.etlJob(p.project("sales", jobManifest))
	page := "/schedules/" + itoa(j.ID)
	b := p.as("admin")
	b.get(page).want(200).has("Schedule a job", "<code>0 2 * * *</code>")
	b.post(page, "frequency", "weekly", "start", "2026-10-12", "hour", "5", "minute", "45", "timezone", "Europe/Vienna", "weekdays", "1", "weekdays", "3").
		want(303).goesTo("/projects/sales#jobs")
	b.get("/projects/sales").want(200).has("Every Tuesday and Thursday at 05:45", "replaces <code>0 2 * * *</code>")
	b.get(page).want(200).has("Use the platform.toml schedule")
	b.post(page, "frequency", "monthly", "start", "2026-10-12", "hour", "5", "minute", "45", "timezone", "Europe/Vienna", "month_day", "last").want(303)
	b.get(page).want(200).has(`<option value="last" selected>`)
	b.post(page + "/delete").want(303)
	after, err := store.JobByID(p.DB, j.ID)
	must(t, err)
	if after.ScheduleSpec != "" || after.Schedule != "0 2 * * *" {
		t.Errorf("%+v", after)
	}
}

// ---- webhook --------------------------------------------------------------------------------------------------

func TestWebhook(t *testing.T) {
	p := newPlatform(t)
	proj := p.project("sales", "")
	b := p.browser(home)
	const path = "/hooks/deploy/sales"
	body := func(ref string) string { return `{"ref": "refs/heads/` + ref + `"}` }
	sign := func(body string) string {
		mac := hmac.New(sha256.New, []byte("hooksecret"))
		mac.Write([]byte(body))
		return hex.EncodeToString(mac.Sum(nil))
	}
	settled := func() (n int) {
		p.settle()
		list, err := store.Deployments(p.DB, proj.ID, 50)
		must(t, err)
		for _, d := range list {
			if d.Trigger == "webhook" {
				n++
			}
		}
		return n
	}
	b.do("POST", path, "", "").want(403)
	b.do("POST", path, "", "", "X-Platform-Token", "wrong").want(403)
	b.do("POST", path, "", "", "X-Platform-Token", "wrong", "X-Gitea-Signature", sign("")).want(403)
	b.do("POST", path, "", body("main")+" ", "X-Gitea-Signature", sign(body("main"))).want(403)
	b.do("POST", "/hooks/deploy/nope", "", "", "X-Platform-Token", "hooksecret").want(403)
	if n := settled(); n != 0 {
		t.Fatalf("%d deployments", n)
	}
	for i, headers := range [][]string{{"X-Platform-Token", "hooksecret"}, {"X-Gitlab-Token", "hooksecret"}, {"X-Gitea-Signature", sign(body("main"))},
		{"X-Hub-Signature-256", "sha256=" + sign(body("main"))}} {
		b.do("POST", path, "application/json", body("main"), headers...).want(200).has(`"status":"queued"`)
		if n := settled(); n != i+1 {
			t.Fatalf("%v: %d deployments", headers, n)
		}
	}
	b.do("POST", path, "", body("feature"), "X-Platform-Token", "hooksecret").want(200).has(`"status":"ignored"`)
	if n := settled(); n != 4 {
		t.Errorf("%d deployments", n)
	}
}
