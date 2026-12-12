package web

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Apps run project code, some of it reachable from the internet: they get the
// browser's cookies for themselves, but not the viewer's session.
func TestAppsDoNotGetTheSession(t *testing.T) {
	p := newPlatform(t)
	p.user("root", isAdmin)
	p.project("sales", "")
	b := p.as("root")
	if h := b.verify("/apps/sales/").want(200).Header; len(h.Values("Cookie")) != 0 {
		t.Errorf("%q", h.Values("Cookie"))
	}
	b.cookies["theme"], b.cookies[loginHintCookie] = "dark", "oidc"
	if got := b.verify("/apps/sales/").want(200).Header.Get("Cookie"); got != "theme=dark" {
		t.Errorf("%q", got)
	}
	for in, want := range map[string]string{
		"a=1; platform_session=x; b=2":         "a=1; b=2",
		"a=1;platform_session=x;b=\"c d\"":     `a=1; b="c d"`,
		"Platform_Session=x;  platform_x; a=1": "a=1",
		"my_platform_session=1":                "my_platform_session=1",
		"platform_session":                     "",
	} {
		if got := appCookies(http.Header{"Cookie": {in}}); got != want {
			t.Errorf("%q: %q", in, got)
		}
	}
	if got := appCookies(http.Header{"Cookie": {"a=1", "platform_session=x", "b=2"}}); got != "a=1; b=2" {
		t.Errorf("%q", got)
	}
}

func TestRedirectsStayOnThisSite(t *testing.T) {
	p := newPlatform(t)
	p.browser(home).get("/login/").want(307).goesTo("/login")
	p.browser(home).get("/login/?next=/x").want(307).goesTo("/login?next=/x")
	for _, path := range []string{"//evil.example/../login/", "//evil.example/..//login/", "/%2fevil.example/../login/", "//login/"} {
		r := httptest.NewRequest("GET", "/", nil)
		r.URL.Path, r.URL.RawPath, r.RequestURI = strings.ReplaceAll(path, "%2f", "/"), "", path
		w := httptest.NewRecorder()
		p.ServeHTTP(w, r)
		if to := w.Header().Get("Location"); strings.HasPrefix(to, "//") || strings.Contains(to, "evil") {
			t.Errorf("%s: %d %s", path, w.Code, to)
		}
	}
}

func TestProtectiveHeaders(t *testing.T) {
	p := newPlatform(t)
	p.user("root", isAdmin)
	p.project("sales", appManifest)
	b := p.as("root")
	for _, path := range []string{"/", "/login?local=1", "/static/style.css", "/nope", "/projects/sales"} {
		h := b.get(path).Header
		if h.Get("X-Frame-Options") != "DENY" || h.Get("X-Content-Type-Options") != "nosniff" ||
			!strings.Contains(h.Get("Content-Security-Policy"), "frame-ancestors 'none'") || h.Get("Referrer-Policy") != "same-origin" {
			t.Errorf("%s: %v", path, h)
		}
	}
	// the app itself may be in a frame, so may the page in its place
	if h := b.get("/apps/sales/").Header; h.Get("X-Frame-Options") != "" || h.Get("X-Content-Type-Options") != "nosniff" {
		t.Error(h)
	}
}
