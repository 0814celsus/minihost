package web

import (
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"minihost/internal/auth"
	"minihost/internal/crypt"
	"minihost/internal/manifest"
	"minihost/internal/site"
)

// Apps and reports run project code in the viewer's browser. With
// PLATFORM_APPS_URL every project has a host name of its own for them, so that
// their scripts can neither use the control plane as the person looking at them
// nor see what that person sees in other projects (package site).
//
// Each of these host names needs its own session cookie, and only the site itself
// knows who someone is. So logging in there is a round trip:
//
//  1. /login on the project's host name remembers in a cookie where to go
//     afterwards and sends the browser to /auth/apps on the site with a random state.
//  2. /auth/apps, after the normal login if there was none, puts a new session
//     aside under a code that works once and for a minute, and sends the browser
//     back to /auth/enter on the project's host name.
//  3. /auth/enter swaps the code for that session, if it is the browser that
//     started (it has the cookie for the state).
//
// All these sessions have the ID of the one on the site, and end with it.

const (
	// enterCookie + state holds where to go after a login on a project's host name.
	// There is one per login, because a browser may restore several tabs at once.
	enterCookie = "platform_enter_"
	enterTime   = 10 * time.Minute // includes typing a password
	codeTime    = time.Minute
	// appsSessionTime is after how long a project's host name asks the site again.
	// Nobody notices while the session there lasts.
	appsSessionTime = 12 * time.Hour
)

func (s *Server) projectHostRoutes() {
	s.handle("GET /auth/apps", login, handOver)
	s.handle("GET /auth/enter", open, enterProjectHost)
}

// handoffs are the sessions that wait to be picked up on a project's host name.
type handoffs struct {
	mu   sync.Mutex
	open map[string]handoff // by code
}

type handoff struct {
	state   string
	session session
	expires time.Time
}

func (o *handoffs) put(h handoff) (code string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	now := time.Now()
	for c, old := range o.open {
		if now.After(old.expires) {
			delete(o.open, c)
		}
	}
	if o.open == nil {
		o.open = map[string]handoff{}
	}
	code, h.expires = crypt.RandomToken(32), now.Add(codeTime)
	o.open[code] = h
	return code
}

// take returns what was left under the code, once.
func (o *handoffs) take(code string) (handoff, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	h, ok := o.open[code]
	delete(o.open, code)
	return h, ok && time.Now().Before(h.expires)
}

// projectURL is what the addresses of a project's app and reports start with, for
// links on this site: "" on the same host name.
func (q *req) projectURL(project string) string { return site.ProjectURL(q.s.Cfg, q.site, project) }

// reads reports whether a request only asks for something.
func reads(method string) bool { return method == http.MethodGet || method == http.MethodHead }

// otherHost answers requests for something that belongs on another host name:
// apps and reports on the site's own or on that of another project, the start page
// on a project's. It returns false if there is nothing to do.
func (s *Server) otherHost(w http.ResponseWriter, r *http.Request, where, project string) bool {
	if project != "" && r.URL.Path == "/" {
		http.Redirect(w, r, s.siteURL(where)+"/", http.StatusFound)
		return true
	}
	wanted := auth.ContentProject(r.URL.EscapedPath())
	base := site.ProjectURL(s.Cfg, where, wanted)
	if wanted == "" || wanted == project || base == "" {
		return false
	}
	if reads(r.Method) {
		http.Redirect(w, r, base+r.URL.RequestURI(), http.StatusFound)
	} else {
		http.Error(w, "This project is at "+base, http.StatusMisdirectedRequest)
	}
	return true
}

var errElsewhere = &httpError{403, "Pages of other host names can't use this app or report; they can only link to it."}

// fromElsewhere reports whether a page of another host name made the browser send
// this request, for anything but opening the address in a window.
//
// The host names of projects share a domain, so browsers send the session cookie
// along when a script in one app sends something to another one. It can't read the
// answers, except on a websocket, where nobody but the server checks this; and
// Shiny doesn't. Frames are refused too: what is in them could be overlaid, to make
// people click on something they don't see.
//
// Browsers set these headers themselves. Programs that aren't browsers don't have
// to, but no browser's cookie either.
func fromElsewhere(host, method string, h http.Header) bool {
	foreign := false
	switch h.Get("Sec-Fetch-Site") {
	case "same-origin", "none": // none: typed or a bookmark
	case "": // a websocket in some browsers, or an old browser
		if origin := h.Get("Origin"); origin != "" {
			u, err := url.Parse(origin)
			foreign = err != nil || !strings.EqualFold(u.Hostname(), hostName(host))
		}
	default:
		foreign = true
	}
	opening := reads(method) && h.Get("Sec-Fetch-Mode") == "navigate" && h.Get("Sec-Fetch-Dest") == "document"
	return foreign && !opening
}

// hostName is the host without its port.
func hostName(host string) string { return (&url.URL{Host: host}).Hostname() }

// beginOnProjectHost is /login on a project's host name. With renew the session
// there isn't good enough: an app needs the viewer's access token, and it has none.
func (q *req) beginOnProjectHost() error {
	query := q.r.URL.Query()
	next, renew := safeNext(query.Get("next")), truthy(query.Get("renew"))
	if q.user != nil && !renew {
		return q.redirect(next)
	}
	state := crypt.RandomToken(24)
	q.setCookie(enterCookie+state, url.QueryEscape(next), enterTime)
	return q.redirect(q.base() + handOverPath(q.hostProject, state, renew))
}

func handOverPath(project, state string, renew bool) string {
	query := url.Values{"project": {project}, "state": {state}}
	if renew {
		query.Set("renew", "1")
	}
	return "/auth/apps?" + query.Encode()
}

// handOver sends someone who is logged in on the site to a project's host name.
// Whether they may open the project is decided there, like for every request.
func handOver(q *req) error {
	query := q.r.URL.Query()
	project, state := query.Get("project"), query.Get("state")
	base := q.projectURL(project)
	if base == "" || state == "" || !manifest.NameRE.MatchString(project) {
		return fail(404, "Not Found")
	}
	if truthy(query.Get("renew")) && q.session.Via == "oidc" && q.provider() != nil {
		token, err := q.s.tokens.AccessToken(q.r.Context(), q.session.TokenID, q.user.ID)
		if err != nil {
			return err
		}
		if token == "" { // a new login gets one; it is silent while the provider's session lasts
			return q.redirect("/auth/oidc/login?next=" + auth.Quote(handOverPath(project, state, false)))
		}
	}
	id, mine := q.sessionID(), q.session
	expires := time.Now().Add(appsSessionTime).Unix()
	if mine.Expires != 0 {
		expires = min(expires, mine.Expires)
	}
	code := q.s.handoffs.put(handoff{state: state, session: session{UserID: mine.UserID, Version: mine.Version, ID: id,
		CSRF: crypt.RandomToken(24), Via: mine.Via, Site: placeOf(q.site, project), Expires: expires, TokenID: mine.TokenID}})
	return q.redirect(base + "/auth/enter?" + url.Values{"code": {code}, "state": {state}}.Encode())
}

func enterProjectHost(q *req) error {
	if q.hostProject == "" {
		return fail(404, "Not Found")
	}
	query := q.r.URL.Query()
	state := query.Get("state")
	h, ok := q.s.handoffs.take(query.Get("code")) // used up, whoever asks
	cookie, err := q.r.Cookie(q.s.cookieName(enterCookie + state))
	if err != nil || !ok || h.state == "" || !crypt.Equal(h.state, state) || h.session.Site != q.place() {
		slog.Info("login on a project's host name failed", "project", q.hostProject, "known code", ok, "known browser", err == nil)
		return fail(400, "This login was started in another browser or too long ago. Open the project again from miniHost.")
	}
	q.setCookie(enterCookie+state, "", 0)
	next, err := url.QueryUnescape(cookie.Value)
	if err != nil {
		next = "/"
	}
	q.session = h.session
	return q.redirect(safeNext(next))
}
