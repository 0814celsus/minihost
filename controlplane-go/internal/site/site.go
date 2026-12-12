// Package site tells the two sites apart that miniHost can answer on.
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

// publicRoutes is what the public site serves; everything else is a 404.
var publicRoutes = []struct {
	methods string
	path    *regexp.Regexp
}{
	{"GET HEAD", full(`/|/healthz|/static/.+|/login`)},
	{"POST", full(`/logout`)},
	{"GET", full(`/auth/oidc/(login|callback)`)},
	{"GET HEAD", full(`/auth/verify`)}, // Traefik forwardAuth
	{"GET HEAD POST PUT DELETE", full(`/apps/` + name + `(/.*)?`)},
	{"GET HEAD", full(`/docs/` + name + `(/.*)?`)},
	{"GET HEAD", full(`/reports/` + name)},
	{"GET", full(`/api/apps/` + name + `/status`)},
	{"POST", full(`/api/apps/` + name + `/start`)},
}

func full(expr string) *regexp.Regexp { return regexp.MustCompile(`^(?:` + expr + `)$`) }

// RouteAllowed reports whether the public site serves this route.
func RouteAllowed(method, path string) bool {
	for _, r := range publicRoutes {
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

// Of returns Public when the request is for the public host name, else Internal.
//
// Normal requests carry it in Host; Traefik's forwardAuth calls carry the
// original host in X-Forwarded-Host. Either one naming the public host is enough:
// treating a request as public is only ever stricter. For the same reason a host
// name that is neither site's counts as public, once both are configured.
func Of(cfg *config.Config, r *http.Request) string {
	public, internal := cfg.PublicSiteHost(), cfg.InternalSiteHost()
	if public == "" {
		return Internal
	}
	host, forwarded := hostNames(r.Host), hostNames(strings.Join(r.Header.Values("X-Forwarded-Host"), ","))
	switch {
	case slices.Contains(host, public) || slices.Contains(forwarded, public):
		return Public
	case internal == "":
		return Internal // can't tell
	case slices.Equal(host, []string{internal}):
		return Internal
	case r.URL.Path == VerifyPath && slices.Contains(forwarded, internal):
		return Internal
	}
	return Public
}

// Direct reports whether the request was sent to the host name of one of the
// sites, so it comes from a browser and not from Traefik asking on its behalf.
func Direct(cfg *config.Config, r *http.Request) bool {
	for _, name := range hostNames(r.Host) {
		if name == cfg.PublicSiteHost() || name == cfg.InternalSiteHost() {
			return true
		}
	}
	return false
}
