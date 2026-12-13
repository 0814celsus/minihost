// Package auth decides who may do what: project roles, the forwardAuth decision
// for /apps and /docs, API tokens, and single sign-on with an OIDC provider.
package auth

import (
	"net/url"
	"regexp"
	"strings"

	"minihost/internal/config"
	"minihost/internal/site"
	"minihost/internal/store"
)

// Roles someone can have in a project, besides store.RoleViewer and RoleCoowner.
const (
	RoleAdmin = "admin"
	RoleOwner = "owner"
)

// Rights is what a user may do with a project.
type Rights struct {
	Role      string // admin | owner | coowner | viewer | "" (no access)
	publisher bool
}

// RightsOf looks up a user's rights. user may be nil.
//
// People from the public site are at most viewers, need an explicit share and a
// project that is switched on for the internet.
func RightsOf(q store.Q, user *store.User, p *store.Project) (Rights, error) {
	if user == nil || user.IsExtern() && !p.Internet {
		return Rights{}, nil
	}
	r := Rights{publisher: user.IsPublisher}
	switch {
	case user.IsExtern():
		role, err := store.GrantRole(q, user.ID, p.ID)
		if role != "" {
			role = store.RoleViewer
		}
		return Rights{Role: role}, err
	case user.IsAdmin:
		r.Role = RoleAdmin
	case int64(p.OwnerID) == user.ID:
		r.Role = RoleOwner
	default:
		var err error
		if r.Role, err = store.GrantRole(q, user.ID, p.ID); err != nil {
			return Rights{}, err
		}
		if r.Role == "" && p.Visibility == store.VisibleToAll {
			r.Role = store.RoleViewer
		}
	}
	return r, nil
}

// View: open the app and the reports.
func (r Rights) View() bool { return r.Role != "" }

// Manage: run jobs, edit schedules and secrets, start and stop the app, share.
func (r Rights) Manage() bool { return r.View() && r.Role != store.RoleViewer }

// Deploy: deploy, roll back and change where the code comes from; publishers only.
func (r Rights) Deploy() bool { return r.Role == RoleAdmin || r.Manage() && r.publisher }

// Delete the project: the owner (if a publisher) and admins.
func (r Rights) Delete() bool { return r.Role == RoleAdmin || r.Role == RoleOwner && r.publisher }

// CanCreate reports whether a user may create projects and API tokens.
func CanCreate(u *store.User) bool { return u != nil && (u.IsAdmin || u.IsPublisher) }

// VisibleOn reports whether a project exists as far as a site is concerned.
func VisibleOn(p *store.Project, where string) bool { return where != site.Public || p.Internet }

// VisibleProjects lists the projects a user can open on this site, by name.
func VisibleProjects(q store.Q, user *store.User, where string) ([]store.Project, error) {
	projects, err := store.Projects(q)
	if err != nil {
		return nil, err
	}
	var out []store.Project
	for _, p := range projects {
		r, err := RightsOf(q, user, &p)
		if err != nil {
			return nil, err
		}
		if r.View() && VisibleOn(&p, where) {
			out = append(out, p)
		}
	}
	return out, nil
}

// ---- forwardAuth ---------------------------------------------------------------------------

var (
	contentPath = regexp.MustCompile(`^/(apps|docs)/([a-z0-9][a-z0-9-]*)(?:[/?#]|$)`)
	// suspicious matches path tricks that could make the checked project differ
	// from the served one.
	suspicious = regexp.MustCompile(`(?i)(^|/)\.\.?(/|$)|%2e|%2f|%5c|\\`)
)

// parseContentPath turns "/apps/sales/foo?x=1" into "apps", "sales", true.
func parseContentPath(uri string) (kind, project string, ok bool) {
	path, _, _ := strings.Cut(uri, "?")
	if suspicious.MatchString(path) {
		return "", "", false
	}
	m := contentPath.FindStringSubmatch(uri)
	if m == nil {
		return "", "", false
	}
	return m[1], m[2], true
}

// ContentProject is the project whose app or report a request's URI is for; "" if
// it is for something else.
func ContentProject(uri string) string {
	_, project, _ := parseContentPath(uri)
	return project
}

// LoginURL is the login page that leads back to next.
func LoginURL(next string) string { return "/login?next=" + Quote(next) }

// Quote escapes s for use in a query string.
func Quote(s string) string { return strings.ReplaceAll(url.QueryEscape(s), "+", "%20") }

// Decision is the answer to a forwardAuth request.
type Decision struct {
	Status   int
	Location string // with status 302
	App      string // the project, if the request is for its app
	// ForwardToken: the app asked for the viewer's access token, and the server
	// allows it.
	ForwardToken bool
}

// Decide whether a request for uri (from X-Forwarded-Uri) may pass.
//
// Unknown paths are denied, so a misconfigured route can never become public. On
// the public site the project must also be switched on for the internet.
func Decide(q store.Q, cfg *config.Config, user *store.User, uri string, wantsHTML bool, where string) (Decision, error) {
	kind, name, ok := parseContentPath(uri)
	switch {
	case !ok:
		return Decision{Status: 403}, nil
	case user == nil && wantsHTML:
		return Decision{Status: 302, Location: LoginURL(uri)}, nil
	case user == nil:
		return Decision{Status: 401}, nil
	}
	p, err := store.ProjectByName(q, name)
	if err != nil {
		return Decision{}, err
	}
	if p == nil {
		if user.IsAdmin {
			return Decision{Status: 404}, nil
		}
		return Decision{Status: 403}, nil
	}
	rights, err := RightsOf(q, user, p)
	if err != nil {
		return Decision{}, err
	}
	if !rights.View() || !VisibleOn(p, where) {
		return Decision{Status: 403}, nil
	}
	d := Decision{Status: 200}
	if kind == "apps" {
		d.App = name
		if cfg.ForwardAccessTokens {
			live, err := store.Current(q, p)
			if err != nil {
				return Decision{}, err
			}
			m := live.Manifest()
			d.ForwardToken = m != nil && m.App != nil && m.App.ForwardAccessToken
		}
	}
	return d, nil
}
