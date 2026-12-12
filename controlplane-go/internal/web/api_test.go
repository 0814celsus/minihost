package web

import (
	"strings"
	"testing"
	"time"

	"minihost/internal/core"
	"minihost/internal/coretest"
	"minihost/internal/store"
)

func TestAPINeedsAToken(t *testing.T) {
	p := newPlatform(t)
	root := p.user("root", isAdmin)
	b := p.as("root")
	b.get("/api/v1/projects", "Accept", "*/*").want(401).has(`{"detail":"Missing, invalid or expired API token"}`) // a session isn't enough
	p.api("plt_nope").get("/api/v1/me").want(401)
	tok := p.token(root)
	me := p.api(tok).get("/api/v1/me").want(200).json()
	if me["username"] != "root" || me["is_admin"] != true || me["can_create_projects"] != true {
		t.Error(me)
	}
	_, err := p.DB.Exec("UPDATE api_tokens SET expires_at = ?", store.Time{Time: time.Now().UTC().Add(-time.Second)})
	must(t, err)
	p.api(tok).get("/api/v1/me").want(401)
}

func TestAPIRules(t *testing.T) {
	p := newPlatform(t)
	_, users := salesTeam(p)
	as := func(name string) *browser { return p.api(p.token(users[name])) }
	pat, cora, vic, out := as("pat"), as("cora"), as("vic"), as("out")
	if got := pat.get("/api/v1/projects").want(200).Body; !strings.Contains(got, `"name":"sales"`) {
		t.Error(got)
	}
	if got := vic.get("/api/v1/projects").want(200).Body; got != "[]\n" { // manages nothing
		t.Error(got)
	}
	vic.get("/api/v1/projects/sales").want(403)
	out.get("/api/v1/projects/sales").want(404)
	vic.send("POST", "/api/v1/projects", `{"name":"x","git_url":"/x.git"}`).want(403)
	cora.send("POST", "/api/v1/projects", `{"name":"x","git_url":"/x.git"}`).want(403)
	vic.send("POST", "/api/v1/validate", `runtime = "r"`).want(403)
	cora.send("POST", "/api/v1/projects/sales/deploy", "").want(403)
	cora.send("PATCH", "/api/v1/projects/sales", `{"description":"Numbers"}`).want(200).has(`"description":"Numbers"`)
	cora.send("PATCH", "/api/v1/projects/sales", `{"git_url":"/evil.git"}`).want(403)
	detail := cora.get("/api/v1/projects/sales").want(200).json()
	if detail["role"] != "coowner" || detail["can_deploy"] != false || detail["owner"] != "pat" {
		t.Error(detail)
	}
	cora.send("PUT", "/api/v1/projects/sales/access/someone", `{"role":"coowner"}`).want(200).has(`"result":"invited"`)
	cora.send("PUT", "/api/v1/projects/sales/access/vic", `{"role":"king"}`).want(400)
	cora.send("DELETE", "/api/v1/projects/sales/access/someone", "").want(200).has(`"removed":true`)
	cora.send("DELETE", "/api/v1/projects/sales/access/someone", "").want(200).has(`"removed":false`)
	sharing := cora.get("/api/v1/projects/sales/sharing").want(200).json()
	if at(sharing, "members", 0, "role") != "owner" || at(sharing, "members", 0, "username") != "pat" || sharing["internet"] != false {
		t.Error(sharing)
	}
}

func TestAPIValidate(t *testing.T) {
	p := newPlatform(t)
	b := p.api(p.token(p.user("root", isAdmin)))
	ok := b.send("POST", "/api/v1/validate", "runtime = \"python\"\n[app]\nentrypoint = \"app.py\"\n").want(200).json()
	if ok["ok"] != true || at(ok, "manifest", "app", "port") != 3838.0 {
		t.Error(ok)
	}
	b.send("POST", "/api/v1/validate", `runtime = "julia"`).want(422).has("runtime", `"ok":false`)
	b.send("POST", "/api/v1/validate", "runtime = ").want(422).has("TOML")
	b.send("POST", "/api/v1/validate", "\xff").want(422)
}

func TestAPIProjectLifecycle(t *testing.T) {
	p := newPlatform(t)
	p.Cfg.PublicURL = "https://minihost.test/"
	b := p.api(p.token(p.user("root", isAdmin)))
	const projects = "/api/v1/projects"
	b.send("POST", projects, `{"name":"Bad Name","git_url":"/x.git"}`).want(400)
	b.send("POST", projects, `{"name":"sales"}`).want(400).has("Git URL")
	b.send("POST", projects, `[1]`).want(422)
	created := b.send("POST", projects, `{"name":"sales","git_url":"/nowhere/sales.git","visibility":"all_users"}`).want(201).json()
	if created["live"] != nil || at(created, "urls", "manage") != "https://minihost.test/projects/sales" || at(created, "urls", "app") != nil ||
		created["poll_interval_minutes"] != nil || created["owner"] != "root" {
		t.Error(created)
	}
	b.send("POST", projects, `{"name":"sales","git_url":"/x"}`).want(409)
	changed := b.send("PATCH", projects+"/sales", `{"branch":"dev","description":"Sales","poll_interval_minutes":15}`).want(200).json()
	if changed["branch"] != "dev" || changed["visibility"] != "all_users" || changed["poll_interval_minutes"] != 15.0 || changed["git_url"] != "/nowhere/sales.git" {
		t.Error(changed)
	}
	if off := b.send("PATCH", projects+"/sales", `{"poll_interval_minutes":null}`).want(200).json(); off["poll_interval_minutes"] != nil {
		t.Error(off)
	}
	b.send("PATCH", projects+"/sales", `{"poll_interval_minutes":1.5}`).want(400)

	d := b.send("POST", projects+"/sales/deploy", "").want(202).json()
	if d["already_running"] != false || at(d, "deployment", "trigger") != "api" {
		t.Error(d)
	}
	logURL, _ := at(d, "deployment", "log").(string)
	logURL = strings.TrimPrefix(logURL, "https://minihost.test")
	coretest.Eventually(t, "the deployment ends", func() bool { return b.get(logURL).Header.Get("X-Finished") == "true" })
	id := int64(at(d, "deployment", "id").(float64))
	must(t, store.UpdateDeployment(p.DB, &store.Deployment{ID: id, Status: store.Failed})) // whatever it was
	first := b.get(logURL).want(200)
	core.Logf(p.DeploymentLog(id), "line two")
	b.get(logURL + "?offset=" + first.Header.Get("X-Log-Offset")).want(200).has("line two\n")
	b.get("/api/v1/deployments/"+itoa(id)).want(200).has(`"status":"failed"`, `"finished":true`)
	b.get(projects + "/nope").want(404)
	b.get(projects + "/sales/app").want(404)
	b.send("POST", projects+"/sales/app/start", "").want(404)
	b.get("/api/v1/nope").want(404)
}

func TestAPISecretsAccessAndSchedule(t *testing.T) {
	p := newPlatform(t)
	b := p.api(p.token(p.user("root", isAdmin)))
	p.user("vic")
	j := p.reportJob(p.project("sales", reportManifest))
	const sales = "/api/v1/projects/sales"
	b.send("PUT", sales+"/secrets/API_KEY", `{"value":"x"}`).want(200).has(`"ok":true`)
	b.send("PUT", sales+"/secrets/bad-key", `{"value":"x"}`).want(400)
	b.send("PUT", sales+"/secrets/API_KEY", `{"value":5}`).want(400)
	b.send("PUT", sales+"/access/vic", "").want(200).has(`"result":"granted"`)
	b.send("PUT", sales+"/access/ghost", "").want(200).has(`"result":"invited"`)
	path := "/api/v1/reports/" + itoa(j.ID) + "/schedule"
	set := b.send("PUT", path, `{"frequency":"weekly","start":"2026-10-12","hour":7,"weekdays":[0,2]}`).want(200).json()
	if s, _ := set["schedule"].(string); !strings.HasPrefix(s, "Every Monday and Wednesday at 07:00") || at(set, "next_runs", 4) == nil {
		t.Error(set)
	}
	detail := b.get(sales).want(200).json()
	for _, c := range []struct {
		want any
		path []any
	}{
		{"API_KEY", []any{"secrets", 0}}, {"vic", []any{"members", 0, "username"}}, {false, []any{"members", 0, "pending"}},
		{"ghost", []any{"members", 1, "username"}}, {true, []any{"members", 1, "pending"}}, {"report.qmd", []any{"reports", 0, "path"}},
		{true, []any{"reports", 0, "in_live_version"}}, {nil, []any{"app"}}, {"report.qmd", []any{"manifest", "docs", 0, "path"}},
	} {
		if got := at(detail, c.path...); got != c.want {
			t.Errorf("%v: %v", c.path, got)
		}
	}
	b.send("PUT", path, `{"frequency":"monthly","start":"2026-10-12","hour":7}`).want(400).has("day of the month")
	b.send("DELETE", path, "").want(200).has("not scheduled")
	b.send("DELETE", sales+"/secrets/API_KEY", "").want(200)
}

func TestAPIJobs(t *testing.T) {
	p := newPlatform(t)
	b := p.api(p.token(p.user("root", isAdmin)))
	proj := p.project("sales", jobManifest)
	job := "/api/v1/jobs/" + itoa(p.etlJob(proj).ID)
	p.docker.AddImage("img")
	p.docker.Run = staying
	b.send("PUT", job+"/schedule", `{"frequency":"monthly","month_day":"last","start":"2026-10-01","hour":23}`).want(200).has("Monthly on the last day at 23:00")
	j := at(b.get("/api/v1/projects/sales").want(200).json(), "jobs", 0)
	if at(j, "schedule_source") != "ui" || at(j, "schedule") != "0 2 * * *" || at(j, "next_run") == nil {
		t.Error(j)
	}
	b.send("DELETE", job+"/schedule", "").want(200).has(`"now":"platform.toml cron 0 2 * * *"`)
	if j := at(b.get("/api/v1/projects/sales").want(200).json(), "jobs", 0); at(j, "schedule_source") != "platform.toml" {
		t.Error(j)
	}

	run := b.send("POST", job+"/run", "").want(202).json()
	path := "/api/v1/runs/" + itoa(int64(run["id"].(float64)))
	coretest.Eventually(t, "the job runs", func() bool { return len(p.docker.Started()) == 1 })
	b.get(path).want(200).has(`"job":"etl"`, `"finished":false`)
	if err := p.jobs.Cancel(t.Context(), int64(run["id"].(float64))); err != nil {
		t.Fatal(err)
	}
	coretest.Eventually(t, "the run ends", func() bool { return strings.Contains(b.get(path).Body, `"finished":true`) })
	b.get(path + "/log").want(200)
	must(t, store.SetCurrentDeployment(p.DB, proj.ID, 0))
	b.send("POST", job+"/run", "").want(409)
}
