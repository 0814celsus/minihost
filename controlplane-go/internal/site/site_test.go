package site

import (
	"net/http/httptest"
	"testing"

	"minihost/internal/config"
)

func TestRoutes(t *testing.T) {
	for route, want := range map[[2]string]bool{
		{"GET", "/"}: true, {"HEAD", "/login"}: true, {"POST", "/login"}: false, {"POST", "/logout"}: true,
		{"GET", "/static/style.css"}: true, {"GET", "/static/"}: false, {"GET", "/auth/oidc/callback"}: true,
		{"GET", "/auth/oidc/other"}: false, {"DELETE", "/apps/sales/x"}: true, {"PATCH", "/apps/sales/"}: false,
		{"POST", "/docs/sales/"}: false, {"GET", "/docs/sales/a/b.html"}: true, {"GET", "/reports/sales"}: true,
		{"GET", "/reports/sales/x"}: false, {"POST", "/api/apps/sales/start"}: true, {"POST", "/api/apps/sales/stop"}: false,
		{"GET", "/projects/sales"}: false, {"GET", "/api/v1/me"}: false, {"GET", "/account"}: false,
		{"POST", "/hooks/deploy/sales"}: false, {"GET", "/users"}: false, {"GET", "/healthz\n"}: false,
	} {
		if got := RouteAllowed(Public, "", route[0], route[1]); got != want {
			t.Errorf("%s %q: %v", route[0], route[1], got)
		}
	}
}

func TestUnknownHostsArePublic(t *testing.T) {
	cfg := &config.Config{PublicSiteURL: "https://apps.example.org", PublicOIDCIssuer: "https://id.example.org", PublicURL: "https://MiniHost.lan/"}
	for _, tc := range []struct{ host, forwarded, path, want string }{
		{"minihost.lan", "", "/users", Internal}, {"minihost.lan.:443", "", "/users", Internal}, {"apps.example.org.", "", "/users", Public},
		{"elsewhere", "", "/users", Public}, {"", "", "/users", Public}, {"[::1]:80", "", "/users", Public},
		{"controlplane:8000", "minihost.lan", VerifyPath, Internal}, {"controlplane:8000", "minihost.lan", "/users", Public},
		{"controlplane:8000", "minihost.lan, apps.example.org", VerifyPath, Public}, {"controlplane:8000", "", VerifyPath, Public},
		{"minihost.lan", "apps.example.org.", "/users", Public},
	} {
		r := httptest.NewRequest("GET", tc.path, nil)
		r.Host = tc.host
		if tc.forwarded != "" {
			r.Header.Set("X-Forwarded-Host", tc.forwarded)
		}
		if got, project := Of(cfg, r); got != tc.want || project != "" {
			t.Errorf("%+v: %s", tc, got)
		}
	}
}

func TestProjectHosts(t *testing.T) {
	one := &config.Config{PublicURL: "https://minihost.lan", AppsURL: "https://*.Apps.lan"}
	both := &config.Config{PublicURL: one.PublicURL, AppsURL: one.AppsURL, PublicSiteURL: "https://portal.example.org",
		PublicAppsURL: "https://*.apps.example.org", PublicOIDCIssuer: "https://id.example.org"}
	const traefik = "127.0.0.1:18000"
	for _, tc := range []struct{ host, forwarded, path, where, project string }{
		{"x.apps.lan", "", "/apps/x/", Internal, "x"}, {"My-App.APPS.lan.:443", "", "/", Internal, "my-app"}, {"minihost.lan", "", "/", Internal, ""},
		{"apps.lan", "", "/", Public, ""}, {"a.b.apps.lan", "", "/", Public, ""}, {".apps.lan", "", "/", Public, ""}, {"-x.apps.lan", "", "/", Public, ""},
		{"x.apps.lan.evil.org", "", "/", Public, ""}, {"xapps.lan", "", "/", Public, ""}, {"*.apps.lan", "", "/", Public, ""}, {"elsewhere.lan", "", "/", Public, ""},
		{"minihost.lan", "x.apps.lan", "/users", Internal, ""}, {"x.apps.lan", "minihost.lan", "/users", Internal, "x"},
		{traefik, "x.apps.lan", VerifyPath, Internal, "x"}, {traefik, "minihost.lan", VerifyPath, Internal, ""},
		{traefik, "elsewhere.lan", VerifyPath, Public, ""}, {traefik, "x.apps.lan, y.apps.lan", VerifyPath, Public, ""},
		{traefik, "", VerifyPath, Public, ""}, {traefik, "x.apps.lan", "/users", Public, ""},
	} {
		r := httptest.NewRequest("GET", tc.path, nil)
		r.Host = tc.host
		if tc.forwarded != "" {
			r.Header.Set("X-Forwarded-Host", tc.forwarded)
		}
		for _, cfg := range []*config.Config{one, both} {
			if where, project := Of(cfg, r); where != tc.where || project != tc.project {
				t.Errorf("%+v: %s %q", tc, where, project)
			}
		}
		if want := tc.where == Internal && tc.host != traefik; Direct(one, r) != want {
			t.Errorf("%+v: direct = %v", tc, !want)
		}
	}
	for _, tc := range []struct{ host, forwarded, path, where, project string }{
		{"x.apps.example.org", "", "/", Public, "x"}, {"portal.example.org", "", "/", Public, ""}, {"example.org", "", "/", Public, ""},
		{traefik, "x.apps.example.org", VerifyPath, Public, "x"}, {traefik, "x.apps.lan, x.apps.example.org", VerifyPath, Public, ""},
		{"x.apps.lan", "portal.example.org", "/", Public, ""}, {"x.apps.lan", "x.apps.example.org", "/", Public, ""},
	} {
		r := httptest.NewRequest("GET", tc.path, nil)
		r.Host = tc.host
		if tc.forwarded != "" {
			r.Header.Set("X-Forwarded-Host", tc.forwarded)
		}
		if where, project := Of(both, r); where != tc.where || project != tc.project {
			t.Errorf("%+v: %s %q", tc, where, project)
		}
	}
	for route, want := range map[[2]string]bool{
		{"GET", "/apps/sales/"}: true, {"POST", "/apps/sales/upload"}: true, {"GET", "/docs/sales/x.html"}: true, {"GET", "/login"}: true,
		{"GET", "/auth/enter"}: true, {"POST", "/auth/enter"}: false, {"POST", "/api/apps/sales/start"}: true, {"GET", "/api/apps/sales/status"}: true,
		{"POST", "/api/apps/other/start"}: false, {"GET", "/api/apps/other/status"}: false, {"GET", "/apps/other/"}: true, // a redirect
		{"POST", "/api/apps/sales/stop"}: false, {"POST", "/login"}: false, {"POST", "/logout"}: false, {"GET", "/auth/oidc/login"}: false,
		{"GET", "/auth/apps"}: false, {"GET", "/reports/sales"}: false, {"GET", "/api/v1/me"}: false, {"GET", "/users"}: false,
		{"GET", "/projects/sales"}: false, {"GET", "/account"}: false, {"POST", "/hooks/deploy/sales"}: false,
	} {
		for _, where := range []string{Internal, Public} {
			if got := RouteAllowed(where, "sales", route[0], route[1]); got != want {
				t.Errorf("%s %s: %v", route[0], route[1], got)
			}
		}
	}
	if a, b := ProjectURL(both, Internal, "x"), ProjectURL(both, Public, "x"); a != "https://x.Apps.lan" || b != "https://x.apps.example.org" {
		t.Error(a, b)
	}
	if got := ProjectURL(&config.Config{}, Internal, "x"); got != "" {
		t.Error(got)
	}
}

func TestOf(t *testing.T) {
	cfg := &config.Config{PublicSiteURL: "https://Apps.Example.org/", PublicOIDCIssuer: "https://id.example.org"}
	for _, tc := range []struct{ host, forwarded, want string }{
		{"apps.example.org", "", Public}, {"APPS.example.org:443", "", Public}, {"minihost.lan", "", Internal},
		{"minihost.lan", "apps.example.org", Public}, {"minihost.lan", "x, apps.example.org:8443", Public},
		{"apps.example.org.evil.com", "", Internal}, {"[::1]:80", "", Internal}, {"", "", Internal},
	} {
		r := httptest.NewRequest("GET", "/", nil)
		r.Host = tc.host
		if tc.forwarded != "" {
			r.Header.Set("X-Forwarded-Host", tc.forwarded)
		}
		if got, _ := Of(cfg, r); got != tc.want {
			t.Errorf("%+v: %s", tc, got)
		}
		if got, _ := Of(&config.Config{}, r); got != Internal {
			t.Errorf("%+v without a public site: %s", tc, got)
		}
	}
}
