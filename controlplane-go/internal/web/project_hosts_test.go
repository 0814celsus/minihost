package web

import (
	"net/url"
	"strings"
	"testing"
	"time"

	"minihost/internal/auth/oidctest"
	"minihost/internal/store"
)

const (
	salesHome = "http://sales.apps.test"
	lakeHome  = "http://lake.apps.test"
)

// visitor is someone in front of a browser that visits several host names. The cookies of each
// are kept apart, like a browser does.
type visitor struct {
	p     *platform
	hosts map[string]*browser
}

func (p *platform) visitor(main *browser) *visitor {
	return &visitor{p, map[string]*browser{main.base: main}}
}

// at is the browser on one of the host names ("http://...").
func (h *visitor) at(base string) *browser {
	if h.hosts[base] == nil {
		h.hosts[base] = h.p.browser(base)
	}
	return h.hosts[base]
}

// split turns an address into the browser on that host and the path.
func (h *visitor) split(address string) (*browser, string) {
	h.p.t.Helper()
	u, err := url.Parse(address)
	must(h.p.t, err)
	base := u.Scheme + "://" + u.Host
	return h.at(base), strings.TrimPrefix(address, base)
}

// follow goes where redirects lead, until there is a page or a host name that
// isn't ours.
func (h *visitor) follow(address string) (page answer, at string) {
	h.p.t.Helper()
	for range 12 {
		b, path := h.split(address)
		page = b.get(path)
		to := page.Location()
		if to == "" {
			return page, address
		}
		if strings.HasPrefix(to, "/") {
			to = b.base + to
		}
		if address = to; !strings.HasPrefix(to, home+"/") && !strings.Contains(to, ".test/") && !strings.HasPrefix(to, publicHome) {
			return page, to
		}
	}
	h.p.t.Fatal("redirected in circles")
	return answer{}, ""
}

// open is a request for an app or a report, the way Traefik handles it: first
// forwardAuth, whose refusal goes to the browser.
func (h *visitor) open(address string) (page answer, at string) {
	h.p.t.Helper()
	for range 4 {
		a := h.verify(address)
		if a.Status != 302 {
			return a, address
		}
		to := a.Location()
		if !strings.Contains(to, "/login?") {
			return a, to
		}
		if page, at := h.follow(to); at != address {
			return page, at
		}
	}
	h.p.t.Fatal("asked to log in again and again")
	return answer{}, ""
}

func (h *visitor) verify(address string, headers ...string) answer {
	h.p.t.Helper()
	there, uri := h.split(address)
	u, _ := url.Parse(address)
	b := h.p.browser("http://127.0.0.1:18000")
	b.cookies = there.cookies
	return b.verify(uri, append([]string{"X-Forwarded-Host", u.Host, "X-Forwarded-Proto", u.Scheme, "X-Forwarded-Method", "GET"}, headers...)...)
}

func projectHosts(t *testing.T) {
	t.Helper()
	t.Setenv("PLATFORM_PUBLIC_URL", home)
	t.Setenv("PLATFORM_APPS_URL", "http://*.apps.test")
}

func withProjectHosts(t *testing.T) *platform {
	t.Helper()
	projectHosts(t)
	return newPlatform(t)
}

func TestProjectsHaveTheirOwnHosts(t *testing.T) {
	p := withProjectHosts(t)
	p.user("root", isAdmin)
	for _, name := range []string{"sales", "lake"} {
		must(t, store.AddApp(p.DB, p.project(name, appManifest).ID))
	}
	h := p.visitor(p.as("root"))
	sales := h.at(salesHome)

	// a click on an app: nobody has to log in again
	if a, at := h.open(salesHome + "/apps/sales/?x=1&y=/z"); a.Status != 200 || a.Header.Get("X-Platform-User") != "root" {
		t.Fatalf("%d at %s: %s", a.Status, at, a.Body)
	}
	if len(sales.cookies) != 1 {
		t.Errorf("cookies left: %v", sales.cookies)
	}
	// the page that is shown while the app starts works there
	sales.get("/apps/sales/").want(503).has("Starting sales", `href="`+home+`/"`).lacks(`action="/logout"`)
	sales.get("/api/apps/sales/status").want(200)
	sales.post("/api/apps/sales/start", "csrf", sales.csrf()).want(200)
	p.browser(salesHome).get("/apps/sales/?x=1&y=2").want(303).goesTo("/login?next=%2Fapps%2Fsales%2F%3Fx%3D1%26y%3D2")

	// but that session opens nothing else: nothing of the control plane,
	for _, path := range []string{"/users", "/account", "/projects/sales", "/api/v1/projects", "/reports/sales", "/auth/apps?project=sales&state=x",
		"/auth/oidc/login", "/api/apps/lake/status"} {
		sales.get(path).want(404)
	}
	sales.post("/api/apps/sales/stop").want(404)
	sales.post("/api/apps/lake/start").want(404)
	sales.post("/account/tokens", "name", "x", "days", "0").want(404)
	sales.get("/").want(302).goesTo(home + "/")
	thief := p.browser(home)
	thief.cookies = sales.cookies
	thief.get("/users").want(303)
	// and no other project
	stolen, main := sales.cookies[sessionCookie], h.at(home).cookies[sessionCookie]
	for _, tc := range []struct{ host, cookie string }{{"lake.apps.test", stolen}, {"sales.apps.test", main}, {"lake.apps.test", main}} {
		name, _, _ := strings.Cut(tc.host, ".")
		if got := p.atHost(tc.host, tc.cookie, "/apps/"+name+"/").Status; got != 401 {
			t.Errorf("%+v: %d", tc, got)
		}
	}
	if got := p.atHost("sales.apps.test", stolen, "/apps/sales/").Status; got != 200 {
		t.Error(got)
	}
	// another project gets a session of its own
	if a, at := h.open(lakeHome + "/apps/lake/"); a.Status != 200 {
		t.Errorf("%d at %s", a.Status, at)
	}
}

func TestOldAddressesLeadToTheProjectsHost(t *testing.T) {
	p := withProjectHosts(t)
	p.user("root", isAdmin)
	p.project("sales", appManifest)
	h := p.visitor(p.as("root"))
	for _, from := range []string{home, lakeHome} {
		for _, uri := range []string{"/apps/sales/a%20b?x=1", "/docs/sales/report/"} {
			h.verify(from + uri).want(302).goesTo(salesHome + uri)
		}
		if a := h.verify(from+"/apps/sales/", "X-Forwarded-Method", "POST").want(403); a.Header.Get("X-Platform-User") != "" {
			t.Error("let a request through")
		}
		for _, uri := range []string{"/apps/../users", "//evil.example/apps/", "/apps/evil.example%2f/", "/apps/x@evil.example/", "/apps/evil.example:80/"} {
			h.verify(from + uri).want(403)
		}
		// while the app is stopped, the control plane gets these requests itself
		b := h.at(from)
		b.get("/apps/sales/?x=1").want(302).goesTo(salesHome + "/apps/sales/?x=1")
		b.get("/apps/sales").want(302).goesTo(salesHome + "/apps/sales")
		b.post("/apps/sales/").want(421)
	}
	b := h.at(home)
	b.get("/").want(200).has(`href="` + salesHome + `/apps/sales/"`)
	b.get("/projects/sales").want(200).has(`href="`+salesHome+`/apps/sales/"`).lacks(`href="/apps/`, `href="/docs/`)
}

func TestLoginOnAProjectsHostNeedsTheSameBrowser(t *testing.T) {
	p := withProjectHosts(t)
	p.user("root", isAdmin)
	p.user("vic")
	p.project("sales", appManifest)
	root, vic := p.visitor(p.as("root")), p.visitor(p.as("vic"))
	start := func(h *visitor, query string) (path string) { // to the site
		_, path = h.split(h.at(salesHome).get("/login?" + query).want(303).Location())
		return path
	}

	// someone makes root's browser finish a login that was started elsewhere, and
	// gets hold of the code
	to := start(vic, "next=/apps/sales/")
	_, back := root.split(root.at(home).get(to).want(303).Location())
	if !strings.HasPrefix(back, "/auth/enter?") {
		t.Fatal(back)
	}
	root.at(salesHome).get(back).want(400)
	root.verify(salesHome + "/apps/sales/").want(302)
	vic.at(salesHome).get(back).want(400) // the code has been used up by the attempt above

	// with a code for another state
	mine, _ := url.Parse(start(vic, "next=/apps/sales/"))
	theirs, _ := url.Parse(root.at(home).get(to).want(303).Location())
	vic.at(salesHome).get("/auth/enter?code=" + theirs.Query().Get("code") + "&state=" + mine.Query().Get("state")).want(400)
	vic.at(salesHome).get("/auth/enter").want(400)
	vic.at(salesHome).get("/auth/enter?code=x&state=").want(400)
	vic.at(home).get("/auth/enter?code=x&state=y").want(404)

	// with a code for another project
	u, _ := url.Parse(start(vic, "next=/apps/sales/"))
	other := vic.at(home).get("/auth/apps?project=lake&state=" + u.Query().Get("state")).want(303).Location()
	vic.at(salesHome).get(strings.TrimPrefix(other, lakeHome)).want(400)

	// a code works once, and not for long
	_, back = vic.split(vic.at(home).get(start(vic, "next=/apps/sales/")).Location())
	vic.at(salesHome).get(back).want(303).goesTo("/apps/sales/")
	vic.at(salesHome).get(back).want(400)
	_, late := vic.split(vic.at(home).get(start(vic, "next=/apps/sales/&renew=1")).Location())
	p.handoffs.mu.Lock()
	for code, h := range p.handoffs.open {
		h.expires = time.Now().Add(-time.Second)
		p.handoffs.open[code] = h
	}
	p.handoffs.mu.Unlock()
	vic.at(salesHome).get(late).want(400)

	// only to places on this host,
	for _, next := range []string{"https://evil.example/", "//evil.example/", `/\\evil.example`} {
		_, back := vic.split(vic.at(home).get(start(vic, "renew=1&next="+url.QueryEscape(next))).Location())
		vic.at(salesHome).get(back).want(303).goesTo("/")
	}
	// and sessions only for host names of projects
	for _, name := range []string{"", "evil.example%2f", "evil.example/", "a.b", "x@evil.example", "Sales", "-"} {
		vic.at(home).get("/auth/apps?state=x&project=" + url.QueryEscape(name)).want(404)
	}
}

// Browsers restore all tabs at once.
func TestSeveralTabsAtOnce(t *testing.T) {
	p := withProjectHosts(t)
	p.user("root", isAdmin)
	h := p.visitor(p.as("root"))
	tabs := []string{salesHome + "/apps/sales/", salesHome + "/docs/sales/", lakeHome + "/apps/lake/"}
	var to []string
	for _, tab := range tabs {
		b, path := h.split(tab)
		to = append(to, b.get("/login?next="+path).want(303).Location())
	}
	for i, tab := range tabs {
		if _, at := h.follow(to[i]); !strings.HasPrefix(at, tab) && at != home+"/login" {
			t.Errorf("%s ends at %s", tab, at)
		}
	}
	for _, tab := range tabs {
		h.verify(tab).want(404) // no such project; but logged in
	}
}

func TestLogoutEndsAllSessions(t *testing.T) {
	projectHosts(t)
	p, realm, _ := withSSO(t, false)
	p.project("sales", appManifest, forAll)
	p.project("lake", appManifest, forAll)
	realm.Set(person("alice"))
	h := p.visitor(p.browser(home))
	main := h.at(home)

	// the first click ever leads through the provider and back to the app
	a, at := h.open(salesHome + "/apps/sales/")
	if a.Status != 200 || !strings.HasPrefix(at, home+"/login?next=") {
		t.Fatalf("%d at %s", a.Status, at)
	}
	login, _ := url.Parse(at)
	next := main.sso(realm, login.Query().Get("next")).want(303).Location()
	if page, at := h.follow(home + next); at != salesHome+"/apps/sales/" {
		t.Fatalf("%d at %s", page.Status, at)
	}
	h.verify(salesHome + "/apps/sales/").want(200)
	h.open(lakeHome + "/apps/lake/")
	h.verify(lakeHome + "/apps/lake/").want(200)
	other := p.visitor(p.browser(home)) // alice at another computer
	other.at(home).sso(realm, "/").want(303)
	other.open(salesHome + "/apps/sales/")

	// a login during the session doesn't interrupt the apps
	main.sso(realm, "/").want(303)
	h.verify(salesHome + "/apps/sales/").want(200)

	copied := main.cookies[sessionCookie]
	if out := main.post("/logout").want(303).Location(); !strings.HasPrefix(out, realm.Issuer+"/logout?") {
		t.Error(out)
	}
	h.verify(salesHome + "/apps/sales/").want(302)
	h.verify(lakeHome + "/apps/lake/").want(302)
	main.get("/").want(303)
	other.verify(salesHome + "/apps/sales/").want(200)
	other.at(home).get("/").want(200)

	// a copy of the cookie is good for nothing, and doesn't get a new date
	thief := p.browser(home)
	thief.cookies[sessionCookie] = copied
	thief.get("/").want(303)
	if thief.cookies[sessionCookie] == copied {
		t.Error("the browser keeps the cookie")
	}
}

func TestSomeoneElseLogsInWithoutALogout(t *testing.T) {
	p := withProjectHosts(t)
	p.user("root", isAdmin)
	p.user("vic")
	p.project("sales", appManifest)
	h := p.visitor(p.as("root"))
	h.open(salesHome + "/apps/sales/")
	h.verify(salesHome + "/apps/sales/").want(200)
	h.at(home).post("/login", "username", "vic", "password", testPassword, "next", "/").want(303)
	h.verify(salesHome + "/apps/sales/").want(302) // not as root any more
	if a, at := h.open(salesHome + "/apps/sales/"); a.Status != 403 {
		t.Errorf("%d at %s", a.Status, at)
	}
}

func TestSessionsOnProjectsHostsEndInTime(t *testing.T) {
	p := withProjectHosts(t)
	root := p.user("root", isAdmin)
	p.project("sales", appManifest)
	h := p.visitor(p.as("root"))
	main, sales := h.at(home), h.at(salesHome)
	app := salesHome + "/apps/sales/"
	h.open(app)
	h.verify(app).want(200)
	soon := time.Now().Add(time.Hour).Unix()
	main.changeSession(func(s *session) { s.Expires, s.ID = soon, "" }) // "": from an older version of miniHost
	sales.cookies = map[string]string{}
	h.open(app)
	var id string
	sales.changeSession(func(s *session) {
		if id = s.ID; s.Expires != soon || s.IDToken != "" || id == "" {
			t.Errorf("%+v", s)
		}
	})
	main.changeSession(func(s *session) {
		if s.ID != id {
			t.Errorf("%q isn't %q: a logout wouldn't end the other session", s.ID, id)
		}
		s.Expires = 0 // local accounts stay logged in for weeks
	})
	sales.cookies = map[string]string{}
	h.open(app)
	sales.changeSession(func(s *session) {
		if left := time.Until(time.Unix(s.Expires, 0)); left < 11*time.Hour || left > appsSessionTime {
			t.Error(left)
		}
	})
	must(t, setPassword(p.DB, root, "another-password")) // ends all sessions
	h.verify(app).want(302)
}

func TestAppsOnTheirHostGetTheViewersToken(t *testing.T) {
	projectHosts(t)
	p, realm, _ := withSSO(t, false, "PLATFORM_FORWARD_ACCESS_TOKENS", "true")
	p.project("lake", strings.Replace(appManifest, `"forward_access_token":false`, `"forward_access_token":true`, 1), forAll)
	realm.Set(person("alice"))
	h := p.visitor(p.browser(home))
	h.at(home).sso(realm, "/").want(303)
	if a, at := h.open(lakeHome + "/apps/lake/"); a.Status != 200 || a.Header.Get("X-Platform-Access-Token") == "" {
		t.Fatalf("%d at %s", a.Status, at)
	}
	// a new login replaces the tokens; the project's host gets the new ones by itself
	h.at(home).sso(realm, "/").want(303)
	if a, at := h.open(lakeHome + "/apps/lake/"); a.Status != 200 || a.Header.Get("X-Platform-Access-Token") == "" {
		t.Fatalf("%d at %s", a.Status, at)
	}
	// and if the provider's session is over, a new login is needed
	realm.Set(func(s *oidctest.Settings) { s.Refuse = true })
	_, err := p.DB.Exec(`UPDATE oidc_tokens SET expires_at = ?`, store.Time{Time: time.Now().Add(-time.Hour).UTC()})
	must(t, err)
	if _, at := h.open(lakeHome + "/apps/lake/"); !strings.HasPrefix(at, realm.Issuer+"/auth?") {
		t.Errorf("at %s", at)
	}
}

func TestPublicSiteWithoutProjectHosts(t *testing.T) {
	projectHosts(t)
	p, _, extern := withSSO(t, true)
	sales := p.project("sales", appManifest, onInternet)
	must(t, store.AddApp(p.DB, sales.ID))
	b := p.browser(publicHome)
	b.sso(extern, "/").want(303)
	p.grant(p.named("ann@example.org"), sales, store.RoleViewer)
	b.get("/").want(200).has(`href="/apps/sales/"`).lacks("apps.test")
	p.onPublicSite(b.cookies[sessionCookie], "/apps/sales/").want(200)
	p.atHost("sales.apps.test", b.cookies[sessionCookie], "/apps/sales/").want(401)
	b.get("/apps/sales/").want(503)
	b.get("/auth/apps?project=sales&state=x").want(404)
	b.get("/auth/enter").want(404)
	b.post("/logout").want(303)
	p.onPublicSite(b.cookies[sessionCookie], "/apps/sales/").want(401)
}

func TestProjectHostsOfThePublicSite(t *testing.T) {
	projectHosts(t)
	const publicSales = "https://sales.portal-apps.test"
	p, _, extern := withSSO(t, true, "PLATFORM_PUBLIC_APPS_URL", "https://*.portal-apps.test")
	sales := p.project("sales", appManifest, onInternet)
	must(t, store.AddApp(p.DB, sales.ID))
	p.project("secret", appManifest, forAll)
	p.user("root", isAdmin)
	h := p.visitor(p.browser(publicHome))
	main := h.at(publicHome)
	main.sso(extern, "/").want(303)
	p.grant(p.named("ann@example.org"), sales, store.RoleViewer)
	main.get("/").want(200).has(`href="` + publicSales + `/apps/sales/"`)
	h.verify(publicHome + "/apps/sales/").want(302).goesTo(publicSales + "/apps/sales/")
	if a, at := h.open(publicSales + "/apps/sales/"); a.Status != 200 || a.Header.Get("X-Platform-User") != "ann@example.org" {
		t.Fatalf("%d at %s", a.Status, at)
	}
	h.at(publicSales).get("/apps/sales/").want(503).has(`href="`+publicHome+`/"`).lacks("/account", "/users")
	// the rules of the public site hold there too
	if a, at := h.open("https://secret.portal-apps.test/apps/secret/"); a.Status != 403 {
		t.Errorf("%d at %s", a.Status, at)
	}
	// and it stays apart from the internal one
	if got := p.atHost("sales.apps.test", h.at(publicSales).cookies[sessionCookie], "/apps/sales/").Status; got != 401 {
		t.Error(got)
	}
	inside := p.visitor(p.as("root"))
	inside.open(salesHome + "/apps/sales/")
	inside.verify(salesHome + "/apps/sales/").want(200)
	if got := p.atHost("sales.portal-apps.test", inside.at(salesHome).cookies[sessionCookie], "/apps/sales/").Status; got != 401 {
		t.Error(got)
	}
	main.post("/logout").want(303)
	h.verify(publicSales + "/apps/sales/").want(302)
}

// The host names of projects share a domain, so a browser sends the session cookie
// for one along when a page of another asks it to.
func TestAppsCannotUseEachOther(t *testing.T) {
	p := withProjectHosts(t)
	p.user("root", isAdmin)
	must(t, store.AddApp(p.DB, p.project("sales", appManifest).ID))
	h := p.visitor(p.as("root"))
	h.open(salesHome + "/apps/sales/")
	for _, tc := range []struct {
		what    string
		ok      bool
		headers []string
	}{
		{"typed address", true, []string{"Sec-Fetch-Site", "none", "Sec-Fetch-Mode", "navigate", "Sec-Fetch-Dest", "document"}},
		{"link from the portal", true, []string{"Sec-Fetch-Site", "same-site", "Sec-Fetch-Mode", "navigate", "Sec-Fetch-Dest", "document"}},
		{"link in a mail", true, []string{"Sec-Fetch-Site", "cross-site", "Sec-Fetch-Mode", "navigate", "Sec-Fetch-Dest", "document"}},
		{"its own script", true, []string{"Sec-Fetch-Site", "same-origin", "Sec-Fetch-Mode", "cors", "Origin", salesHome, "X-Forwarded-Method", "POST"}},
		{"its own form without a referrer", true, []string{"Sec-Fetch-Site", "same-origin", "Sec-Fetch-Mode", "navigate", "Origin", "null", "X-Forwarded-Method", "POST"}},
		{"its own frame", true, []string{"Sec-Fetch-Site", "same-origin", "Sec-Fetch-Mode", "navigate", "Sec-Fetch-Dest", "iframe"}},
		{"its own websocket", true, []string{"Origin", salesHome}},
		{"behind a proxy on another port", true, []string{"Origin", "http://SALES.apps.test:8443"}},
		{"old browser", true, nil},

		{"websocket of another app", false, []string{"Origin", lakeHome}},
		{"websocket of another app, new browser", false, []string{"Origin", lakeHome, "Sec-Fetch-Site", "same-site", "Sec-Fetch-Mode", "websocket"}},
		{"websocket of a sandboxed frame", false, []string{"Origin", "null"}},
		{"script of another app", false, []string{"Sec-Fetch-Site", "same-site", "Sec-Fetch-Mode", "no-cors", "Sec-Fetch-Dest", "empty"}},
		{"image in another app", false, []string{"Sec-Fetch-Site", "same-site", "Sec-Fetch-Mode", "no-cors", "Sec-Fetch-Dest", "image"}},
		{"form of another app", false, []string{"Sec-Fetch-Site", "same-site", "Sec-Fetch-Mode", "navigate", "Sec-Fetch-Dest", "document", "Origin", lakeHome, "X-Forwarded-Method", "POST"}},
		{"frame in another app", false, []string{"Sec-Fetch-Site", "same-site", "Sec-Fetch-Mode", "navigate", "Sec-Fetch-Dest", "iframe"}},
		{"another site", false, []string{"Sec-Fetch-Site", "cross-site", "Sec-Fetch-Mode", "cors"}},
	} {
		a := h.verify(salesHome+"/apps/sales/websocket/", tc.headers...)
		if tc.ok && a.Status != 200 || !tc.ok && (a.Status != 403 || a.Header.Get("X-Platform-User") != "") {
			t.Errorf("%s: %d %s", tc.what, a.Status, a.Body)
		}
	}
	// nor wake each other up
	before := len(p.docker.Started())
	h.at(salesHome).get("/apps/sales/", "Sec-Fetch-Site", "same-site", "Sec-Fetch-Mode", "no-cors").want(403)
	if n := len(p.docker.Started()); n != before {
		t.Errorf("%d containers were started", n-before)
	}
	h.at(salesHome).get("/apps/sales/", "Sec-Fetch-Site", "same-site", "Sec-Fetch-Mode", "navigate", "Sec-Fetch-Dest", "document").want(503)
}

// With HTTPS, browsers only accept our cookies from this very host name.
func TestCookiesCannotBePlanted(t *testing.T) {
	t.Setenv("PLATFORM_COOKIE_SECURE", "true")
	p := newPlatform(t)
	p.user("root", isAdmin)
	p.project("sales", "")
	b := p.browser(home)
	b.get("/login").want(200)
	b.cookies[sessionCookie] = b.cookies["__Host-"+sessionCookie]
	if b.cookies[sessionCookie] == "" || len(b.cookies) != 2 {
		t.Fatalf("%v", b.cookies)
	}
	form := url.Values{"csrf": {b.csrfOf("__Host-" + sessionCookie)}, "username": {"root"}, "password": {testPassword}, "next": {"/"}}
	a := b.do("POST", "/login", "application/x-www-form-urlencoded", form.Encode()).want(303)
	if c := a.Header.Get("Set-Cookie"); !strings.Contains(c, "; Secure") || !strings.Contains(c, "Path=/;") || strings.Contains(c, "Domain") {
		t.Error(c)
	}
	if got := b.verify("/apps/sales/").want(200).Header.Values("Cookie"); len(got) != 0 {
		t.Errorf("apps get %q", got)
	}
	planted := p.browser(home)
	planted.cookies[sessionCookie] = b.cookies["__Host-"+sessionCookie]
	planted.get("/users").want(303)
}
