// Package site tells the sites apart that miniHost can answer on.
//
// The internal site is the normal host name (LAN). The public site
// (PLATFORM_PUBLIC_SITE_URL) is for people outside: it has its own login through
// a second OIDC issuer, serves only what a viewer needs, and only shows projects
// that an admin has switched on for the internet. A reverse proxy in front of
// the public site should allow the same routes (defence in depth).
//
// People who log in on the public site are stored with AuthSource "extern". They
// are never admins, publishers or co-owners, don't see "every logged-in user"
// projects, and their sessions only work on the public site (and vice versa).
//
// # Host names for projects
//
// Apps and reports run project code in the viewer's browser. If they are on the
// site's host name, the browser takes them for one and the same: a script in an app
// could do everything on the control plane that the admin looking at it can, and
// read what the same viewer sees in all other apps. So both sites can have one
// host name per project (PLATFORM_APPS_URL, PLATFORM_PUBLIC_APPS_URL), where there
// is nothing but that project's app and reports. Browsers keep host names apart,
// and a session on one is good for nothing on another.
package site

import (
	"net/http"
	"regexp"
	"slices"
	"strings"

	"minihost/internal/config"
)

const (
	Internal = "internal"
	Public   = "public"
)

const name = `[a-z0-9][a-z0-9-]*`

type route struct {
	methods string
	path    *regexp.Regexp
}

// publicRoutes is what the public site serves; everything else is a 404.
var publicRoutes = []route{
	{"GET HEAD", full(`/|/healthz|/static/.+|/login`)},
	{"POST", full(`/logout`)},
	{"GET", full(`/auth/oidc/(login|callback)`)},
	{"GET", full(`/auth/apps`)},        // the way to the projects' host names
	{"GET HEAD", full(`/auth/verify`)}, // Traefik forwardAuth
	{"GET HEAD POST PUT DELETE", full(`/apps/` + name + `(/.*)?`)},
	{"GET HEAD", full(`/docs/` + name + `(/.*)?`)},
	{"GET HEAD", full(`/reports/` + name)},
	{"GET", full(`/api/apps/` + name + `/status`)},
	{"POST", full(`/api/apps/` + name + `/start`)},
}

// projectRoutes is the same for the host name of a project: its app and reports,
// what the page shown while the app starts needs, and the way in. Apps and reports
// of other projects only get a redirect there.
func projectRoutes(project string) []route {
	return []route{
		{"GET HEAD", full(`/|/healthz|/static/.+|/login`)},
		{"GET", full(`/auth/enter`)},
		{"GET HEAD", full(`/auth/verify`)},
		{"GET HEAD POST PUT DELETE", full(`/apps/` + name + `(/.*)?`)},
		{"GET HEAD", full(`/docs/` + name + `(/.*)?`)},
		{"GET", full(`/api/apps/` + regexp.QuoteMeta(project) + `/status`)},
		{"POST", full(`/api/apps/` + regexp.QuoteMeta(project) + `/start`)},
	}
}

func full(expr string) *regexp.Regexp { return regexp.MustCompile(`^(?:` + expr + `)$`) }

// RouteAllowed reports whether a site, or a project's host name on it, serves
// this route.
func RouteAllowed(where, project, method, path string) bool {
	routes := publicRoutes
	if project != "" {
		routes = projectRoutes(project)
	} else if where == Internal {
		return true
	}
	for _, r := range routes {
		if slices.Contains(strings.Fields(r.methods), method) && r.path.MatchString(path) {
			return true
		}
	}
	return false
}

// VerifyPath is what Traefik asks before it lets a request through to an app or a
// report. The original request is in X-Forwarded-* headers.
const VerifyPath = "/auth/verify"

// hostNames turns "Example.org:443, other." into ["example.org", "other"].
func hostNames(value string) []string {
	var out []string
	for part := range strings.SplitSeq(strings.ToLower(value), ",") {
		part = strings.TrimSpace(part)
		if strings.HasPrefix(part, "[") { // [ipv6]:port
			part, _, _ = strings.Cut(part[1:], "]")
		} else {
			part, _, _ = strings.Cut(part, ":")
		}
		if part = strings.TrimRight(part, "."); part != "" { // "example.org." is the same host
			out = append(out, part)
		}
	}
	return out
}

// ProjectURL is what the addresses of a project's app and reports start with on a
// site; "" if they are on the site's own host name.
func ProjectURL(cfg *config.Config, where, project string) string {
	pattern := cfg.AppsURL
	if where == Public {
		pattern = cfg.PublicAppsURL
	}
	return strings.Replace(pattern, "*", project, 1)
}

var projectName = full(name)

// lookUp finds the site that a host name belongs to ("" if it is none's) and the
// project, if it is the name of one.
func lookUp(cfg *config.Config, host string) (where, project string) {
	switch host {
	case "":
		return "", ""
	case cfg.PublicSiteHost():
		return Public, ""
	case cfg.InternalSiteHost():
		return Internal, ""
	}
	for _, where := range []string{Public, Internal} {
		suffix, ok := strings.CutPrefix(cfg.AppsHosts(where == Public), "*")
		if !ok {
			continue
		}
		if project, ok := strings.CutSuffix(host, suffix); ok && projectName.MatchString(project) {
			return where, project
		}
	}
	return "", ""
}

// Of tells which site a request is for, and which project's host name it was sent
// to ("" for the site's own).
//
// Normal requests carry the host name in Host; Traefik's forwardAuth calls carry
// the original one in X-Forwarded-Host. Either one naming the public site is
// enough: treating a request as public is only ever stricter. For the same reason
// a host name that is no site's counts as public, as soon as there is more than
// one host name.
func Of(cfg *config.Config, r *http.Request) (where, project string) {
	if cfg.PublicSiteHost() == "" && cfg.AppsHosts(false) == "" {
		return Internal, ""
	}
	names, forwarded := hostNames(r.Host), hostNames(strings.Join(r.Header.Values("X-Forwarded-Host"), ","))
	asked := names
	if r.URL.Path == VerifyPath && len(forwarded) > 0 {
		asked = forwarded
	}
	if len(asked) == 1 {
		where, project = lookUp(cfg, asked[0])
	}
	for _, host := range slices.Concat(names, forwarded) {
		if other, _ := lookUp(cfg, host); other == Public && where != Public {
			return Public, ""
		}
	}
	switch {
	case where != "":
		return where, project
	case cfg.InternalSiteHost() == "":
		return Internal, "" // can't tell
	}
	return Public, ""
}

// Direct reports whether the request was sent to one of the sites' host names, so
// it comes from a browser and not from Traefik asking on its behalf.
func Direct(cfg *config.Config, r *http.Request) bool {
	return slices.ContainsFunc(hostNames(r.Host), func(host string) bool {
		where, _ := lookUp(cfg, host)
		return where != ""
	})
}
