package web

import (
	"encoding/base64"
	"net/http"
	"regexp"
	"testing"
	"time"

	"minihost/internal/store"
)

func TestLoginAndLogout(t *testing.T) {
	p := newPlatform(t)
	p.user("ann")
	b := p.browser(home)
	b.get("/").want(303).goesTo("/login?next=%2F")
	b.get("/", "Accept", "application/json").want(401).has(`"detail"`)

	page := b.get("/login").want(200)
	if m := csrfField.FindStringSubmatch(page.Body); m == nil || m[1] != b.csrf() {
		t.Error("the form doesn't have the session's CSRF token")
	}
	b.post("/login", "username", "ann", "password", "nope-nope").want(400).has("Wrong username or password")
	b.post("/login", "username", "nobody", "password", "nope-nope").want(400).has("Wrong username or password")
	b.post("/login", "username", "ann").want(422).has("password")
	b.do("POST", "/login", "application/x-www-form-urlencoded", "username=ann&password="+testPassword).want(403).has("CSRF")
	b.post("/login", "username", " ann ", "password", testPassword, "next", "/account").want(303).goesTo("/account")
	b.get("/").want(200).has("ann", `"X-CSRF-Token": "`+b.csrf()+`"`)
	b.get("/login?next=/account").goesTo("/account")

	b.do("POST", "/logout", "application/x-www-form-urlencoded", "").want(403)
	b.post("/logout").want(303).goesTo("/login?logged_out=1")
	b.get("/").want(303)
}

func TestSessionCookieAttributes(t *testing.T) {
	p := newPlatform(t)
	p.Cfg.CookieSecure = true
	set := p.browser(home).get("/login").Header.Get("Set-Cookie")
	for _, want := range []string{"Path=/", "HttpOnly", "SameSite=Lax", "Secure", "Max-Age=1209600"} {
		if !regexp.MustCompile(want).MatchString(set) {
			t.Errorf("%s is missing in %s", want, set)
		}
	}
}

func TestTamperedSessionIsIgnored(t *testing.T) {
	p := newPlatform(t)
	ann := p.user("ann", isAdmin)
	b := p.as("ann")
	good := b.cookies[sessionCookie]
	forged := &session{UserID: ann.ID, Version: ann.SessionVersion, Site: "internal"}
	value := base64.StdEncoding.EncodeToString(forged.encode())
	for name, cookie := range map[string]string{
		"changed":      "x" + good,
		"other secret": value + good[regexp.MustCompile(`\.`).FindStringIndex(good)[0]:],
		"expired":      p.signer.Sign(value, time.Now().Add(-15*24*time.Hour)),
		"garbage":      "null",
	} {
		b.cookies[sessionCookie] = cookie
		if got := b.get("/").Status; got != 303 {
			t.Errorf("%s: status %d", name, got)
		}
	}
	b.cookies[sessionCookie] = p.signer.Sign(value, time.Now())
	b.get("/").want(200)
}

func TestPasswordChangeEndsOtherSessions(t *testing.T) {
	p := newPlatform(t)
	p.user("ann")
	b, other := p.as("ann"), p.as("ann")
	change := func(current, password, confirm string) answer {
		return b.post("/account/password", "current", current, "new", password, "confirm", confirm)
	}
	change("wrong", "new-password-1", "new-password-1").want(400).has("current password is wrong")
	change(testPassword, "new-password-1", "new-password-2").want(400).has("match")
	change(testPassword, "short", "short").want(400).has("at least 8")
	change(testPassword, "new-password-1", "new-password-1").want(200).has("Password changed")
	b.get("/").want(200)
	other.get("/").want(303)
}

func TestSafeNext(t *testing.T) {
	if got := safeNext("/apps/x/?a=1"); got != "/apps/x/?a=1" {
		t.Error(got)
	}
	for _, bad := range []string{"https://evil.com", "//evil.com", `/\evil.com`, "", "/\t/evil.com"} {
		if got := safeNext(bad); got != "/" {
			t.Errorf("%q: %q", bad, got)
		}
	}
}

func TestAPITokensPage(t *testing.T) {
	p := newPlatform(t)
	p.user("pat", isPublisher)
	p.user("vic")
	b := p.as("pat")
	page := b.post("/account/tokens", "name", "claude-code", "days", "90").want(200).has("claude-code", "Revoke")
	plain := regexp.MustCompile(`plt_[A-Za-z0-9_-]{20,}`).FindString(page.Body)
	p.api(plain).get("/api/v1/me").want(200).has(`"username":"pat"`)
	b.get("/account").want(200).has("claude-code").lacks(plain) // shown only once

	revoke := regexp.MustCompile(`/account/tokens/\d+/delete`).FindString(page.Body)
	vic := p.as("vic")
	vic.post(revoke)
	p.api(plain).get("/api/v1/me").want(200) // not vic's token
	b.post(revoke).want(303).goesTo("/account#tokens")
	p.api(plain).get("/api/v1/me").want(401)

	vic.get("/account").want(200).lacks("API tokens")
	vic.post("/account/tokens", "name", "x", "days", "0").want(403)
}

// ---- users ------------------------------------------------------------------------------------

func TestUsersPage(t *testing.T) {
	p := newPlatform(t)
	root := p.user("root", isAdmin)
	vic := p.user("vic")
	p.grant(vic, p.project("sales", ""), store.RoleCoowner)
	p.as("vic").get("/users").want(403).has("Admin access required")

	b := p.as("root")
	b.get("/users").want(200).has("(you)", "sales (co-owner)", "Add a local user", `action="/users/`+itoa(vic.ID)+`/delete"`)
	b.post("/users", "username", "lena", "password", "short").want(400).has("at least 8")
	b.post("/users", "username", "vic", "password", testPassword).want(400).has("already exists")
	b.post("/users", "username", "lena", "password", testPassword, "is_publisher", "true").want(303).goesTo("/users")
	lena, err := store.UserByName(p.DB, "lena")
	must(t, err)
	if lena == nil || !lena.IsPublisher || lena.IsAdmin {
		t.Fatalf("%+v", lena)
	}

	path := "/users/" + itoa(root.ID)
	b.post(path + "/admin").want(400).has("last admin")
	b.post(path + "/delete").want(400).has("last admin")
	b.post("/users/" + itoa(lena.ID) + "/admin").want(303)
	b.post("/users/" + itoa(lena.ID) + "/publisher").want(303)
	session := p.as("lena")
	session.get("/users").want(200)
	b.post("/users/"+itoa(lena.ID)+"/password", "password", "another-password").want(303)
	session.get("/users").want(303) // her sessions are over
	b.post("/users/" + itoa(lena.ID) + "/delete").want(303)
	b.post("/users/" + itoa(lena.ID) + "/delete").want(404)
}

func TestErrorsAndStaticFiles(t *testing.T) {
	p := newPlatform(t)
	b := p.browser(home)
	b.get("/nope").want(404).has("Not found", "All projects")
	b.get("/nope", "Accept", "application/json").want(404).has(`{"detail":"Not Found"}`)
	if got := b.do("DELETE", "/login", "", "").want(405).Header.Get("Allow"); got == "" {
		t.Error("no Allow header")
	}
	b.get("/healthz").want(200).has(`{"ok":true}`)
	css := b.get("/static/style.css").want(200)
	if got := css.Header.Get("Content-Type"); got != "text/css; charset=utf-8" {
		t.Error(got)
	}
	b.get("/static/style.css", "If-None-Match", css.Header.Get("ETag")).want(http.StatusNotModified)
	b.get("/static/nope.css").want(404)
}
