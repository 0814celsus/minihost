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
		if got := RouteAllowed(route[0], route[1]); got != want {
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
		if got := Of(cfg, r); got != tc.want {
			t.Errorf("%+v: %s", tc, got)
		}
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
		if got := Of(cfg, r); got != tc.want {
			t.Errorf("%+v: %s", tc, got)
		}
		if got := Of(&config.Config{}, r); got != Internal {
			t.Errorf("%+v without a public site: %s", tc, got)
		}
	}
}
