package web

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"minihost/internal/auth/oidctest"
	"minihost/internal/sharing"
	"minihost/internal/store"
)

const publicHome = "https://portal.example"

// withSSO is a platform whose internal site uses a fake provider. With public,
// there is also a public site with a provider of its own.
func withSSO(t *testing.T, public bool, env ...string) (p *platform, internal, extern *oidctest.Realm) {
	t.Helper()
	internal = oidctest.New(t, "platform")
	t.Setenv("PLATFORM_OIDC_ISSUER", internal.Issuer)
	t.Setenv("PLATFORM_OIDC_CLIENT_SECRET", internal.Secret)
	if public {
		extern = oidctest.New(t, "minihost")
		extern.Set(func(s *oidctest.Settings) {
			s.Person = oidctest.Person{Sub: "e-1", Username: "ann@example.org", Email: "ann@example.org", Verified: true}
		})
		t.Setenv("PLATFORM_PUBLIC_SITE_URL", publicHome)
		t.Setenv("PLATFORM_PUBLIC_OIDC_ISSUER", extern.Issuer)
		t.Setenv("PLATFORM_PUBLIC_OIDC_CLIENT_SECRET", extern.Secret)
	}
	for i := 0; i < len(env); i += 2 {
		t.Setenv(env[i], env[i+1])
	}
	return newPlatform(t), internal, extern
}

// sso goes through a login at the provider and returns the answer to the callback.
func (b *browser) sso(r *oidctest.Realm, next string) answer {
	b.p.t.Helper()
	to := b.get("/auth/oidc/login?next=" + url.QueryEscape(next)).want(302).Location()
	back := r.LogIn(b.p.t, to)
	if !strings.HasPrefix(back, b.base+"/auth/oidc/callback?") {
		b.p.t.Fatalf("the provider sends people back to %s", back)
	}
	return b.get(back)
}

func person(username string, roles ...string) func(*oidctest.Settings) {
	return func(s *oidctest.Settings) {
		s.Person = oidctest.Person{Sub: "sub-" + username, Username: username, Email: username + "@example.com", Roles: roles}
	}
}

func (p *platform) named(name string) *store.User {
	p.t.Helper()
	u, err := store.UserByName(p.DB, name)
	must(p.t, err)
	if u == nil {
		p.t.Fatalf("no user %s", name)
	}
	return u
}

func TestSSOLoginAndLogout(t *testing.T) {
	p, realm, _ := withSSO(t, false)
	realm.Set(person("alice", "platform-admin"))
	b := p.browser(home)
	b.get("/login").want(200).has("Log in with Keycloak", `href="/auth/oidc/login?next=%2f"`, "Local account")
	b.sso(realm, "/users").want(303).goesTo("/users")
	b.get("/users").want(200).has("alice@example.com", "single sign-on") // admin through the realm role
	b.get("/account").want(200).has("managed by single sign-on").lacks(`name="current"`)
	b.post("/account/password", "current", "x", "new", "long-enough", "confirm", "long-enough").want(400)

	out := b.post("/logout").want(303)
	u, err := url.Parse(out.Location())
	must(t, err)
	if !strings.HasPrefix(out.Location(), realm.Issuer+"/logout?") || u.Query().Get("post_logout_redirect_uri") != home+"/login?logged_out=1" ||
		strings.Count(u.Query().Get("id_token_hint"), ".") != 2 || u.Query().Get("client_id") != "platform" {
		t.Error(out.Location())
	}
	// this browser goes straight to the provider from now on, except right after
	// logging out and when asking for the local form
	b.get("/login?next=/x").want(303).goesTo("/auth/oidc/login?next=%2Fx")
	b.get("/login?logged_out=1").want(200)
	b.get("/login?local=1").want(200).has("<details open>")
}

func TestSSORolesFollowTheProvider(t *testing.T) {
	p, realm, _ := withSSO(t, false)
	realm.Set(person("bob"))
	b := p.browser(home)
	b.sso(realm, "/").want(303)
	b.get("/").want(200)
	b.get("/users").want(403)
	realm.Set(func(s *oidctest.Settings) {
		s.Person.Groups = []string{"/staff/platform-publisher"}
		s.Person.Username = "robert"
	})
	b.sso(realm, "/").want(303)
	if u := p.named("robert"); !u.IsPublisher || u.IsAdmin || u.AuthSource != store.AuthOIDC || u.PasswordHash != "" {
		t.Errorf("%+v", u)
	}
	users, err := store.Users(p.DB)
	must(t, err)
	if len(users) != 1 {
		t.Errorf("%d users", len(users))
	}
}

func TestSSORefusals(t *testing.T) {
	p, realm, _ := withSSO(t, false)
	b := p.browser(home)
	b.get("/auth/oidc/callback?error=access_denied&error_description=User+cancelled&state=x").want(400).has("User cancelled")
	b.get("/auth/oidc/callback?code=abc&state=x").want(400).has("another browser")

	// someone else's callback URL doesn't log this browser in
	other := p.browser(home)
	back := realm.LogIn(t, other.get("/auth/oidc/login").Location())
	b.get(back).want(400)
	other.get(back).want(303)
	other.get(back).want(400) // works once

	for what, change := range map[string]func(*oidctest.Settings){
		"a wrong nonce":    func(s *oidctest.Settings) { s.Nonce = "x" },
		"a wrong audience": func(s *oidctest.Settings) { s.Audience = "someone-else" },
		"an old ID token":  func(s *oidctest.Settings) { s.IDExpired = time.Hour },
	} {
		realm.Set(change)
		if got := p.browser(home).sso(realm, "/"); got.Status != 400 {
			t.Errorf("%s: %d", what, got.Status)
		}
		realm.Set(func(s *oidctest.Settings) { s.Nonce, s.Audience, s.IDExpired = "", "", 0 })
	}
	realm.Set(func(s *oidctest.Settings) { s.IDExpired = time.Minute }) // clocks may differ a bit
	p.browser(home).sso(realm, "/").want(303)
	realm.Set(func(s *oidctest.Settings) { s.IDExpired, s.Down = 0, true })
	p.browser(home).sso(realm, "/").want(502).has("be reached right now")
	realm.Set(func(s *oidctest.Settings) { s.Down, s.Person.Username, s.Person.Email = false, "", "" })
	p.browser(home).sso(realm, "/").want(403).has("send a user id and username")
}

func TestSSOProviderDown(t *testing.T) {
	p, _, _ := withSSO(t, false, "PLATFORM_OIDC_ISSUER", "http://127.0.0.1:1/realms/x")
	p.browser(home).get("/auth/oidc/login?next=/x").want(502).has("local account", "<details open>")
}

func TestSSONeverTakesOverOtherAccounts(t *testing.T) {
	p, realm, _ := withSSO(t, false)
	p.user("admin", isAdmin)
	realm.Set(person("admin", "platform-admin"))
	b := p.browser(home)
	b.sso(realm, "/").want(403).has("local account")
	b.get("/").want(303)
	realm.Set(person("carol"))
	b.sso(realm, "/").want(303)
	realm.Set(func(s *oidctest.Settings) { s.Person.Sub = "another" })
	p.browser(home).sso(realm, "/").want(403).has("already called")
}

func TestSeveralTabsCanLogIn(t *testing.T) {
	p, realm, _ := withSSO(t, false)
	b := p.browser(home)
	first := b.get("/auth/oidc/login?next=/one").Location()
	b.get("/auth/oidc/login?next=/two").want(302)
	b.get(realm.LogIn(t, first)).want(303).goesTo("/one")
	for range 10 {
		b.get("/auth/oidc/login")
	}
	if n := len(b.cookies[sessionCookie]); n > 3500 {
		t.Errorf("the cookie has grown to %d bytes", n)
	}
}

func (b *browser) changeSession(change func(s *session)) {
	b.p.t.Helper()
	r, _ := http.NewRequest("GET", b.base, nil)
	r.AddCookie(&http.Cookie{Name: sessionCookie, Value: b.cookies[sessionCookie]})
	s, _ := b.p.readSession(r)
	change(&s)
	w := &recorder{h: http.Header{}}
	b.p.writeSession(w, &s, nil)
	res := http.Response{Header: w.h}
	b.cookies[sessionCookie] = res.Cookies()[0].Value
}

type recorder struct{ h http.Header }

func (r *recorder) Header() http.Header         { return r.h }
func (r *recorder) Write(b []byte) (int, error) { return len(b), nil }
func (r *recorder) WriteHeader(int)             {}

func TestSSOSessionsExpire(t *testing.T) {
	p, realm, _ := withSSO(t, false)
	b := p.browser(home)
	b.sso(realm, "/").want(303)
	b.get("/").want(200)
	b.changeSession(func(s *session) {
		if d := time.Until(time.Unix(s.Expires, 0)); d < 11*time.Hour || d > 12*time.Hour {
			t.Errorf("expires in %v", d)
		}
		s.Expires = time.Now().Unix() - 1
	})
	b.get("/").want(303)
}

func TestLocalLoginPolicy(t *testing.T) {
	for _, c := range []struct {
		mode       string
		admin, vic int
	}{{"all", 303, 303}, {"admins", 303, 403}, {"off", 403, 403}} {
		t.Run(c.mode, func(t *testing.T) {
			p, _, _ := withSSO(t, false, "PLATFORM_LOCAL_LOGIN", c.mode)
			p.user("root", isAdmin)
			p.user("vic")
			for name, want := range map[string]int{"root": c.admin, "vic": c.vic} {
				b := p.browser(home)
				form := b.get("/login?local=1").want(200)
				if strings.Contains(form.Body, `name="password"`) != (c.mode != "off") {
					t.Error("password form")
				}
				b.post("/login", "username", name, "password", testPassword).want(want)
			}
		})
	}
	t.Run("off without single sign-on", func(t *testing.T) {
		t.Setenv("PLATFORM_LOCAL_LOGIN", "off")
		p := newPlatform(t)
		p.user("root", isAdmin)
		p.as("root")
		p.as("root").get("/auth/oidc/login").want(404)
		p.as("root").get("/auth/oidc/callback").want(404)
	})
}

func TestSSOUsersHaveNoPasswordControls(t *testing.T) {
	p, realm, _ := withSSO(t, false)
	p.user("root", isAdmin)
	realm.Set(person("carol"))
	p.browser(home).sso(realm, "/").want(303)
	path := "/users/" + itoa(p.named("carol").ID)
	b := p.as("root")
	b.get("/users").want(200).has("set in Keycloak").lacks(`action="` + path + `/password"`)
	b.post(path+"/password", "password", "whatever123").want(400).has("single sign-on")
	b.post(path + "/admin").want(400).has("Keycloak decides")
	b.post(path + "/publisher").want(400).has("Keycloak decides")
	b = p.browser(home)
	b.get("/login?local=1")
	b.post("/login", "username", "carol", "password", "").want(422)
	b.post("/login", "username", "carol", "password", "x").want(400)
}

func TestInvitesAreClaimedAtTheFirstLogin(t *testing.T) {
	p, realm, _ := withSSO(t, false)
	proj := p.project("sales", "")
	for who, role := range map[string]string{"newbie": store.RoleCoowner, "Mail@Example.com": store.RoleViewer} {
		if got, err := sharing.Share(p.DB, proj, who, role, nil); got != sharing.Invited || err != nil {
			t.Fatal(got, err)
		}
	}
	realm.Set(person("newbie"))
	p.browser(home).sso(realm, "/").want(303)
	realm.Set(func(s *oidctest.Settings) {
		*s = oidctest.Settings{Person: oidctest.Person{Sub: "m", Username: "mona", Email: "mail@example.com"}}
	})
	p.browser(home).sso(realm, "/").want(303)
	if got := p.role(p.named("newbie"), proj); got != store.RoleCoowner {
		t.Error(got)
	}
	if got := p.role(p.named("mona"), proj); got != store.RoleViewer {
		t.Error(got)
	}
	if left, err := store.Invites(p.DB, proj.ID); err != nil || len(left) != 0 {
		t.Error(left, err)
	}
}

func TestShareSearchInTheRealm(t *testing.T) {
	p, realm, extern := withSSO(t, true)
	realm.Set(func(s *oidctest.Settings) {
		s.Users = []map[string]any{{"username": "kc-anna", "email": "anna@x.org", "firstName": "Anna", "lastName": "K"}, {"username": "vic", "lastName": "Van"}}
	})
	extern.Set(func(s *oidctest.Settings) {
		s.Users = []map[string]any{{"username": "ann@example.org", "email": "ann@example.org", "firstName": "Ann"}}
	})
	proj, _ := salesTeam(p)
	b := p.as("pat")
	const path = "/projects/sales/share/search?who=an"
	b.get(path).want(200).has(`value="kc-anna"`, "Anna K", "Keycloak").lacks(`value="vic"`, "extern:")
	p.update(p.reload(proj), onInternet)
	realm.Set(func(s *oidctest.Settings) { s.NoSearch = true })
	b.get("/projects/sales").want(200).lacks("Searching the Keycloak realm") // it worked last time
	b.get(path).want(200).lacks("kc-anna")
	b.get("/projects/sales").want(200).has("view-users")
}

// ---- access tokens for apps ------------------------------------------------------------------------

const lakeManifest = `{"runtime":"r","docs":[],"jobs":[],"env":{},"app":{"entrypoint":"app.R","command":null,"port":3838,` +
	`"idle_timeout":1800,"memory":"2g","forward_access_token":true}}`

func withLake(t *testing.T) (*platform, *oidctest.Realm) {
	p, realm, _ := withSSO(t, false, "PLATFORM_FORWARD_ACCESS_TOKENS", "true")
	p.project("lake", lakeManifest, forAll)
	p.project("plain", appManifest, forAll)
	return p, realm
}

func (p *platform) kept() []store.OIDCToken {
	p.t.Helper()
	var rows []store.OIDCToken
	must(p.t, p.DB.Select(&rows, "SELECT * FROM oidc_tokens"))
	return rows
}

// expire moves the access tokens' expiry to now + d.
func (p *platform) expire(d time.Duration) {
	p.t.Helper()
	_, err := p.DB.Exec("UPDATE oidc_tokens SET expires_at = ?", store.Time{Time: time.Now().UTC().Add(d)})
	must(p.t, err)
}

func (b *browser) lakeToken() string {
	b.p.t.Helper()
	return b.verify("/apps/lake/", "X-Forwarded-Host", "minihost.test", "X-Forwarded-Proto", "https").want(200).Header.Get("X-Platform-Access-Token")
}

func TestAppsGetTheViewersToken(t *testing.T) {
	p, realm := withLake(t)
	p.user("root", isAdmin)
	b := p.browser(home)
	b.sso(realm, "/").want(303)
	token := b.lakeToken()
	if strings.Count(token, ".") != 2 {
		t.Fatalf("token %q", token)
	}
	rows := p.kept()
	if len(rows) != 1 || rows[0].Site != "internal" || rows[0].RefreshTokenEnc == "" || strings.Contains(rows[0].AccessTokenEnc, token) ||
		strings.Contains(string(rows[0].RefreshTokenEnc), "refresh-") {
		t.Errorf("%+v", rows)
	}
	for _, uri := range []string{"/apps/plain/", "/docs/lake/report/"} {
		if got := b.verify(uri).want(200).Header.Values("X-Platform-Access-Token"); len(got) != 1 || got[0] != "" {
			t.Errorf("%s: %q", uri, got)
		}
	}
	if got := p.as("root").lakeToken(); got != "" { // no login loop either
		t.Errorf("a local account got %q", got)
	}

	b.sso(realm, "/").want(303) // replaces the session
	if again := p.kept(); len(again) != 1 || again[0].ID == rows[0].ID {
		t.Errorf("%+v", again)
	}
	b.post("/logout").want(303)
	if rows := p.kept(); len(rows) != 0 {
		t.Errorf("%+v", rows)
	}
}

func TestTokensAreNotKeptUnlessForwarded(t *testing.T) {
	p, realm := withLake(t)
	p.Cfg.ForwardAccessTokens = false
	b := p.browser(home)
	b.sso(realm, "/").want(303)
	if rows := p.kept(); len(rows) != 0 {
		t.Errorf("%+v", rows)
	}
	if got := b.lakeToken(); got != "" {
		t.Error(got)
	}
	// switched on later: the session needs a new login
	p.Cfg.ForwardAccessTokens = true
	b.verify("/apps/lake/").want(302).goesTo("/auth/oidc/login?next=%2Fapps%2Flake%2F")
	b.sso(realm, "/").want(303)
	if b.lakeToken() == "" {
		t.Error("no token")
	}
}

func TestExpiredSessionsTokensArePurged(t *testing.T) {
	p, realm := withLake(t)
	p.browser(home).sso(realm, "/").want(303)
	_, err := p.DB.Exec("UPDATE oidc_tokens SET session_expires_at = ?", store.Time{Time: time.Now().UTC().Add(-time.Minute)})
	must(t, err)
	realm.Set(person("bob"))
	p.browser(home).sso(realm, "/").want(303)
	if rows := p.kept(); len(rows) != 1 || rows[0].UserID != p.named("bob").ID {
		t.Errorf("%+v", rows)
	}
}

func TestTokenIsRenewedBeforeItExpires(t *testing.T) {
	p, realm := withLake(t)
	b := p.browser(home)
	b.sso(realm, "/").want(303)
	first := b.lakeToken()
	p.expire(30 * time.Second)
	second := b.lakeToken()
	if second == first || second == "" || b.lakeToken() != second {
		t.Error("not renewed, or renewed twice")
	}
	p.expire(30 * time.Second)
	b.lakeToken()
	if got := strings.Join(realm.Refreshes(), " "); got != "refresh-1 refresh-2" { // each one is used once
		t.Error(got)
	}
	realm.Set(func(s *oidctest.Settings) { s.KeepToken = true })
	p.expire(30 * time.Second)
	b.lakeToken()
	p.expire(30 * time.Second)
	b.lakeToken()
	if got := strings.Join(realm.Refreshes()[2:], " "); got != "refresh-3 refresh-3" {
		t.Error(got)
	}
}

func TestParallelRequestsRefreshOnce(t *testing.T) {
	p, realm := withLake(t)
	b := p.browser(home)
	b.sso(realm, "/").want(303)
	p.expire(10 * time.Second)
	realm.Set(func(s *oidctest.Settings) { s.Delay = 100 * time.Millisecond })
	row := p.kept()[0]
	var wg sync.WaitGroup
	tokens := make([]string, 8)
	for i := range tokens {
		wg.Go(func() { tokens[i], _ = p.tokens.AccessToken(t.Context(), row.ID, row.UserID) })
	}
	wg.Wait()
	for _, tok := range tokens {
		if tok == "" || tok != tokens[0] {
			t.Errorf("%q", tokens)
		}
	}
	if n := len(realm.Refreshes()); n != 1 {
		t.Errorf("%d refreshes", n)
	}
	for sid, user := range map[string]int64{row.ID: row.UserID + 1, "": row.UserID, "x": row.UserID} {
		if tok, err := p.tokens.AccessToken(t.Context(), sid, user); tok != "" || err != nil {
			t.Error("a token for the wrong session", sid, user, err)
		}
	}
}

func TestProviderSessionEnded(t *testing.T) {
	p, realm := withLake(t)
	b := p.browser(home)
	b.sso(realm, "/").want(303)
	token := b.lakeToken()
	realm.Set(func(s *oidctest.Settings) { s.Refuse = true })
	p.expire(30 * time.Second)
	if b.lakeToken() != token || b.lakeToken() != token { // still valid for a moment
		t.Error("another token")
	}
	if n := len(realm.Refreshes()); n != 1 {
		t.Errorf("asked %d times", n)
	}
	p.expire(-time.Second)
	b.verify("/apps/lake/x?y=1", "X-Forwarded-Host", "minihost.test", "X-Forwarded-Proto", "https").want(302).
		goesTo("https://minihost.test/auth/oidc/login?next=%2Fapps%2Flake%2Fx%3Fy%3D1")
	// not a page load: passes, without a token
	if got := b.verify("/apps/lake/websocket/", "Accept", "*/*").want(200).Header.Get("X-Platform-Access-Token"); got != "" {
		t.Error(got)
	}
}

func TestProviderOutageKeepsTheRefreshToken(t *testing.T) {
	p, realm := withLake(t)
	b := p.browser(home)
	b.sso(realm, "/").want(303)
	token := b.lakeToken()
	realm.Set(func(s *oidctest.Settings) { s.Down = true })
	p.expire(30 * time.Second)
	if b.lakeToken() != token {
		t.Error("another token")
	}
	realm.Set(func(s *oidctest.Settings) { s.Down = false })
	if got := b.lakeToken(); got == token || got == "" {
		t.Error("not renewed once the provider was back")
	}
}

func TestTokenWithoutRefreshIsUsedUntilItExpires(t *testing.T) {
	p, realm := withLake(t)
	realm.Set(func(s *oidctest.Settings) { s.NoRefresh, s.ExpiresIn = true, 45 })
	b := p.browser(home)
	b.sso(realm, "/").want(303)
	if b.lakeToken() == "" {
		t.Error("no token")
	}
}

// ---- the public site ----------------------------------------------------------------------------------------

func TestPublicSiteServesOnlyViewerRoutes(t *testing.T) {
	p, _, _ := withSSO(t, true)
	p.project("sales", "", onInternet)
	b := p.browser(publicHome)
	for _, route := range []string{"GET /users", "GET /account", "GET /projects/new", "GET /projects/sales", "GET /api/v1/projects", "GET /deployments/1",
		"GET /jobs/1", "POST /hooks/deploy/sales", "POST /login", "POST /projects", "POST /api/apps/sales/stop", "GET /reports/Sales", "POST /account/tokens",
		"GET //users", "GET /static/../users", "GET /reports/sales/../../users"} {
		method, path, _ := strings.Cut(route, " ")
		if got := b.do(method, path, "", "").Status; got != 404 && got != 301 && got != 307 {
			t.Errorf("%s: %d", route, got)
		}
	}
	b.get("/users", "X-Forwarded-Host", "minihost.internal").want(404)
	b.get("/login").want(200).has(`href="/auth/oidc/login?next=%2f"`, ">Log in</a>").lacks(`name="password"`)
	b.get("/login?local=1").want(200).lacks(`name="password"`)
	b.get("/healthz").want(200)
	b.get("/static/style.css").want(200)
	p.browser(home).get("/login?local=1").want(200).has(`name="password"`)
}

func TestPublicLogin(t *testing.T) {
	p, internal, extern := withSSO(t, true)
	extern.Set(func(s *oidctest.Settings) {
		s.Person.Roles, s.Person.Sub = []string{"platform-admin", "platform-publisher"}, "same"
	})
	b := p.browser(publicHome)
	b.sso(extern, "/").want(303).goesTo("/")
	b.get("/").want(200).has("ann@example.org").lacks(`href="/account"`, `href="/users"`)
	u := p.named("ann@example.org")
	if u.AuthSource != store.AuthExtern || string(u.ExternalID) != extern.Issuer+"#same" || u.IsAdmin || u.IsPublisher {
		t.Errorf("%+v", u)
	}
	internal.Set(func(s *oidctest.Settings) { s.Person.Sub = "same" }) // the same id in the other realm is someone else
	p.browser(home).sso(internal, "/").want(303)
	if got := p.named("alice").ExternalID; got != "same" {
		t.Error(got)
	}
	out := b.post("/logout").want(303).Location()
	if !strings.HasPrefix(out, extern.Issuer+"/logout?") || !strings.Contains(out, "post_logout_redirect_uri=https%3A%2F%2Fportal.example%2Flogin%3Flogged_out%3D1") {
		t.Error(out)
	}
}

// onPublicSite asks like Traefik: at the control plane's own address, with the
// public host name in X-Forwarded-Host.
func (p *platform) onPublicSite(cookie, uri string) answer {
	return p.atHost("portal.example", cookie, uri)
}

func (p *platform) atHost(host, cookie, uri string) answer {
	p.t.Helper()
	b := p.browser("http://controlplane:8000")
	b.cookies[sessionCookie] = cookie
	return b.verify(uri, "X-Forwarded-Host", host, "X-Forwarded-Proto", "https", "Accept", "*/*")
}

func TestPublicSiteNeedsTheFlagAndAShare(t *testing.T) {
	p, _, extern := withSSO(t, true)
	sales := p.project("sales", "")
	p.project("other", "", onInternet)
	p.project("open", "", onInternet, forAll)
	b := p.browser(publicHome)
	b.sso(extern, "/").want(303)
	cookie := b.cookies[sessionCookie]
	p.grant(p.named("ann@example.org"), sales, store.RoleCoowner) // counts as viewer
	p.onPublicSite(cookie, "/apps/sales/").want(403)
	b.get("/reports/sales").want(404)
	b.get("/").want(200).lacks("sales", "other", "open<")
	p.update(sales, onInternet)
	if got := p.onPublicSite(cookie, "/apps/sales/").want(200).Header.Get("X-Platform-User"); got != "ann@example.org" {
		t.Error(got)
	}
	p.onPublicSite(cookie, "/docs/sales/index.html").want(200)
	b.get("/reports/sales").want(200).lacks("Manage")
	b.get("/").want(200).has("sales").lacks("other", `href="/projects/sales"`)
	p.onPublicSite(cookie, "/apps/other/").want(403)
	p.onPublicSite(cookie, "/apps/open/").want(403)
}

func TestSessionsOnlyWorkOnTheirSite(t *testing.T) {
	p, _, extern := withSSO(t, true)
	p.user("root", isAdmin)
	p.project("sales", "", onInternet)
	internal := p.as("root").cookies[sessionCookie]
	p.atHost("minihost.test", internal, "/apps/sales/").want(200)
	p.onPublicSite(internal, "/apps/sales/").want(401)
	b := p.browser(publicHome)
	b.cookies[sessionCookie] = internal
	b.get("/").want(303)

	b = p.browser(publicHome)
	b.sso(extern, "/").want(303)
	p.atHost("minihost.test", b.cookies[sessionCookie], "/apps/sales/").want(401)
	inside := p.browser(home)
	inside.cookies[sessionCookie] = b.cookies[sessionCookie]
	inside.get("/").want(303)
	if got := p.atHost("portal.example", "", "/apps/sales/").want(401).Header.Get("X-Platform-User"); got != "" {
		t.Error(got)
	}
}

func TestExternInvites(t *testing.T) {
	p, _, extern := withSSO(t, true)
	sales := p.project("sales", "", onInternet)
	lan := p.project("lan-only", "")
	half := p.project("halfway", "", onInternet)
	christoph := p.user("chris", func(u *store.User) { u.Email = "ann@example.org" })
	for _, c := range []struct {
		proj      *store.Project
		who, want string
	}{{sales, "extern:Ann@Example.org", sharing.Invited}, {lan, "ann@example.org", sharing.Granted}, {half, "someone@example.org", sharing.Invited}} {
		if got, err := sharing.Share(p.DB, c.proj, c.who, store.RoleViewer, nil); got != c.want || err != nil {
			t.Fatal(c.who, got, err)
		}
	}
	extern.Set(func(s *oidctest.Settings) { s.Person.Verified = false })
	b := p.browser(publicHome)
	b.sso(extern, "/").want(403).has("confirmed yet")
	b.get("/").want(303)
	extern.Set(func(s *oidctest.Settings) { s.Person.Verified = true })
	b.sso(extern, "/").want(303)
	b.get("/").want(200).has("sales").lacks("lan-only")

	extern.Set(func(s *oidctest.Settings) {
		s.Person = oidctest.Person{Sub: "e-2", Username: "someone@example.org", Email: "someone@example.org", Verified: true}
	})
	other := p.browser(publicHome)
	other.sso(extern, "/").want(303)
	other.get("/").want(200).lacks("halfway") // the invite was for an internal account

	members, err := sharing.Members(p.DB, sales)
	must(t, err)
	if len(members) != 1 || members[0].Who != "extern:ann@example.org" || !members[0].Extern {
		t.Errorf("%+v", members)
	}
	for _, c := range []struct {
		proj *store.Project
		want bool
	}{{sales, true}, {lan, false}} {
		if got, err := sharing.Unshare(p.DB, c.proj, "extern:ann@example.org"); got != c.want || err != nil {
			t.Error(c.proj.Name, got, err)
		}
	}
	if got := p.role(christoph, lan); got != store.RoleViewer { // the internal account is someone else
		t.Error(got)
	}
}

// On the public site anyone can sign up with any name and, until it is checked,
// any address. Neither may make them look like someone else.
func TestExternIdentityIsTheConfirmedAddress(t *testing.T) {
	p, _, extern := withSSO(t, true)
	login := func(sub, username, email string, verified bool) answer {
		extern.Set(func(s *oidctest.Settings) {
			s.Person = oidctest.Person{Sub: sub, Username: username, Email: email, Verified: verified}
		})
		return p.browser(publicHome).sso(extern, "/")
	}
	login("e-1", "boss@example.org", "eve@example.org", true).want(303)
	if u := p.named("eve@example.org"); string(u.Email) != "eve@example.org" {
		t.Errorf("%+v", u)
	}
	login("e-2", "x", "", true).want(403)
	login("e-3", "boss@example.org", "boss@example.org", false).want(403).has("confirmed yet")
	login("e-1", "eve", "boss@example.org", false).want(403) // changed to an address that isn't checked
	login("e-1", "eve", "eve@example.org", false).want(303)  // known with this address already
	login("e-1", "eve", "eve@new.example", true).want(303)
	if u := p.named("eve@new.example"); string(u.Email) != "eve@new.example" {
		t.Errorf("%+v", u)
	}
	long := strings.Repeat("long", 20) + "@example.org"
	login("e-4", "x", long, true).want(303)
	p.named(long) // not cut off, or two addresses could become the same name
}

func TestProviderOutageDoesNotQueueLogins(t *testing.T) {
	p, _, _ := withSSO(t, false)
	provider := p.tokens.Providers["internal"]
	asked := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { asked++; w.WriteHeader(503) }))
	t.Cleanup(srv.Close)
	provider.Issuer = srv.URL
	for range 3 {
		p.browser(home).get("/auth/oidc/login").want(502)
	}
	if asked != 1 {
		t.Errorf("asked %d times", asked)
	}
}

func TestExternSharingRules(t *testing.T) {
	p, _, extern := withSSO(t, true)
	extern.Set(func(s *oidctest.Settings) {
		s.Users = []map[string]any{{"username": "x", "email": "ann@example.org", "firstName": "Ann"}}
	})
	p.user("root", isAdmin)
	sales := p.project("sales", "")
	b := p.as("root")
	refused := func(who, role, want string) {
		t.Helper()
		to := b.post("/projects/sales/share", "who", who, "role", role).want(303).Location()
		if u, err := url.Parse(to); err != nil || !strings.Contains(u.Query().Get("share_error"), want) {
			t.Errorf("%s: %s", who, to)
		}
	}
	refused("extern:ann@example.org", "viewer", "reachable from the internet")
	b.get("/projects/sales/share/search?who=an").want(200).lacks("extern:")
	b.post("/projects/sales/internet", "internet", "on").want(303)
	refused("extern:ann@example.org", "coowner", "only be viewers")
	refused("extern:ann", "viewer", "by e-mail address")
	b.get("/projects/sales/share/search?who=an").want(200).has(`value="extern:ann@example.org"`, "internet")
	b.post("/projects/sales/share", "who", "extern:ann@example.org", "role", "viewer").want(303)
	b.get("/projects/sales").want(200).has(`value="extern:ann@example.org"`, "Reachable from the internet at <code>https://portal.example/</code>").
		lacks("locked out")
	b.post("/projects/sales/internet").want(303)
	b.get("/projects/sales").want(200).has("locked out")
	if p.reload(sales).Internet {
		t.Error("still on the internet")
	}
}

func TestOnlyAdminsSwitchTheInternetFlag(t *testing.T) {
	p, _, _ := withSSO(t, true)
	proj, _ := salesTeam(p)
	b := p.as("pat")
	b.get("/projects/sales").want(200).lacks(`action="/projects/sales/internet"`).has("Not reachable from the internet")
	b.post("/projects/sales/internet", "internet", "on").want(403)
	p.as("admin").get("/projects/sales").want(200).has(`action="/projects/sales/internet"`)
	p.as("admin").post("/projects/sales/internet", "internet", "on").want(303)
	if !p.reload(proj).Internet {
		t.Error("not switched on")
	}
}

func TestOnlyTraefikAsksForAccess(t *testing.T) {
	p, _, _ := withSSO(t, true, "PLATFORM_PUBLIC_URL", home)
	p.user("root", isAdmin)
	p.project("sales", "", onInternet)
	b := p.as("root")
	b.verify("/apps/sales/").want(404)
	b.get("/auth/verify", "X-Forwarded-Uri", "/apps/sales/", "X-Forwarded-Host", "minihost.test").want(404)
	p.browser(publicHome).verify("/apps/sales/").want(404)
	cookie := b.cookies[sessionCookie]
	p.atHost("minihost.test", cookie, "/apps/sales/").want(200)
	p.atHost("minihost.test.", cookie, "/apps/sales/").want(200)
	p.atHost("elsewhere.test", cookie, "/apps/sales/").want(401) // not a site's name: treated as public

	for _, host := range []string{"https://portal.example.", "https://elsewhere.test", "http://controlplane:8000"} {
		strange := p.browser(host)
		strange.cookies[sessionCookie] = cookie
		strange.get("/users").want(404)
		strange.get("/users", "X-Forwarded-Host", "minihost.test").want(404)
		strange.get("/healthz").want(200)
	}
	b.get("/users").want(200)
}

func TestWithoutAPublicSiteThereIsOneSite(t *testing.T) {
	p := newPlatform(t)
	p.user("root", isAdmin)
	p.project("sales", "")
	b := p.as("root")
	b.get("/projects/sales").want(200).lacks(`action="/projects/sales/internet"`)
	b.post("/projects/sales/internet", "internet", "on").want(400)
	p.browser(publicHome).get("/login?local=1").want(200).has(`name="password"`)
}
