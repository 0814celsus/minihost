package config

import (
	"strings"
	"testing"
)

func TestAppsURLs(t *testing.T) {
	const main, portal, ok = "https://minihost.lan", "https://portal.org", "https://*.apps.lan"
	for _, tc := range []struct{ main, apps, portal, portalApps, problem string }{
		{main: "https://minihost.lan/", apps: "https://*.apps.lan/"}, {main: main}, {},
		{main: main, apps: "https://*.lan2:8443", portal: portal + "/", portalApps: "https://*.apps.org/"},
		{main: "https://apps.lan", apps: ok},
		{apps: ok, problem: "PLATFORM_PUBLIC_URL"}, {main: main, portalApps: ok, problem: "PLATFORM_PUBLIC_SITE_URL"},
		{main: main, apps: "https://apps.lan", problem: "use the form"}, {main: main, apps: "*.apps.lan", problem: "use the form"},
		{main: main, apps: "https://*.apps.lan/x", problem: "use the form"}, {main: main, apps: "ftp://*.apps.lan", problem: "use the form"},
		{main: main, apps: "https://*-apps.lan", problem: "use the form"}, {main: main, apps: "https://*.*.lan", problem: "use the form"},
		{main: main, apps: "https://a@*.apps.lan", problem: "use the form"}, {main: main, apps: "https://*.", problem: "use the form"},
		{main: "https://minihost.APPS.lan", apps: ok, problem: "address of a project"},
		{main: main, apps: ok, portal: "https://portal.apps.lan", problem: "address of a project"},
		{main: main, apps: ok, portal: portal, portalApps: "https://*.Apps.lan", problem: "different host names"},
	} {
		t.Setenv("PLATFORM_PUBLIC_URL", tc.main)
		t.Setenv("PLATFORM_APPS_URL", tc.apps)
		t.Setenv("PLATFORM_PUBLIC_SITE_URL", tc.portal)
		t.Setenv("PLATFORM_PUBLIC_APPS_URL", tc.portalApps)
		c, err := Load()
		if tc.problem != "" {
			if err == nil || !strings.Contains(err.Error(), tc.problem) {
				t.Errorf("%+v: %v", tc, err)
			}
			continue
		}
		if err != nil {
			t.Errorf("%+v: %v", tc, err)
		}
		for _, address := range []string{c.PublicURL, c.AppsURL, c.PublicSiteURL, c.PublicAppsURL} {
			if strings.HasSuffix(address, "/") {
				t.Errorf("%+v: %q", tc, address)
			}
		}
	}
}
