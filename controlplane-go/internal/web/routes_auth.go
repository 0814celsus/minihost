package web

import (
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"minihost/internal/auth"
	"minihost/internal/crypt"
	"minihost/internal/site"
	"minihost/internal/store"
)

// Login, logout, own account, and the forwardAuth endpoint used by Traefik.
func (s *Server) authRoutes() {
	s.handle("GET /login", open, loginForm)
	s.handle("POST /login", open, passwordLogin)
	s.handle("GET /auth/oidc/login", open, oidcLogin)
	s.handle("GET /auth/oidc/callback", open, oidcCallback)
	s.handle("POST /logout", open, logout)
	s.handle("GET "+site.VerifyPath, open, forwardAuth)
	s.handle("GET /account", login, func(q *req) error { return q.accountPage(200, accountPage{}) })
	s.handle("POST /account/password", login, changePassword)
	s.handle("POST /account/tokens", login, createToken)
	s.handle("POST /account/tokens/{id}/delete", login, deleteToken)
}

// safeNext only allows local redirects after a login.
func safeNext(next string) string {
	if !strings.HasPrefix(next, "/") || strings.HasPrefix(next, "//") || strings.ContainsAny(next, "\\\r\n\t") {
		return "/"
	}
	return next
}

func (q *req) provider() *auth.Provider { return q.s.tokens.Providers[q.site] }

// localLogins says who may log in with a password: "all", "admins" or "off".
// Restrictions only apply while single sign-on is configured, so a missing setting
// can never lock everyone out. The public site never offers local accounts.
func (q *req) localLogins() string {
	switch {
	case q.site == site.Public:
		return "off"
	case q.s.Cfg.OIDCEnabled():
		return q.s.Cfg.LocalLogin
	}
	return "all"
}

type loginPage struct {
	page
	Next      string
	Error     string
	SSO       bool
	SSOLabel  string
	Local     bool
	LocalOpen bool
}

func (q *req) loginPage(status int, next, errText string, showLocal bool) error {
	p := loginPage{page: q.page(), Next: next, Error: errText, SSO: q.provider() != nil, SSOLabel: q.s.Cfg.OIDCButtonLabel,
		Local: q.localLogins() != "off"}
	p.LocalOpen = showLocal || !p.SSO
	if p.PublicSite {
		p.SSOLabel = "Log in"
	}
	return q.render(status, "login.html", p)
}

func loginForm(q *req) error {
	if q.hostProject != "" {
		return q.beginOnProjectHost()
	}
	query := q.r.URL.Query()
	next, local := safeNext(query.Get("next")), truthy(query.Get("local"))
	if q.user != nil {
		return q.redirect(next)
	}
	if hint, err := q.r.Cookie(q.s.cookieName(loginHintCookie)); err == nil && hint.Value == "oidc" && q.provider() != nil &&
		!local && !truthy(query.Get("logged_out")) {
		return q.redirect("/auth/oidc/login?next=" + auth.Quote(next)) // this browser uses single sign-on: skip the login page
	}
	return q.loginPage(200, next, "", local)
}

func passwordLogin(q *req) error {
	if err := q.required("username", "password"); err != nil {
		return err
	}
	next := safeNext(q.form("next"))
	u, err := store.UserByName(q.s.DB, strings.TrimSpace(q.form("username")))
	if err != nil {
		return err
	}
	hash := crypt.DummyHash
	if u != nil {
		hash = string(u.PasswordHash)
	}
	if !crypt.VerifyPassword(hash, q.form("password")) || u == nil {
		time.Sleep(500 * time.Millisecond)
		return q.loginPage(400, next, "Wrong username or password.", true)
	}
	if mode := q.localLogins(); mode == "off" || mode == "admins" && !u.IsAdmin {
		return q.loginPage(403, next, "Password login is disabled for this account; use single sign-on.", true)
	}
	u.LastLoginAt = store.Now()
	if err := store.UpdateUser(q.s.DB, u); err != nil {
		return err
	}
	if err := q.logIn(u, "local", 0); err != nil {
		return err
	}
	return q.redirect(next)
}

var errNoSSO = &httpError{404, "Single sign-on is not configured"}

const callbackPath = "/auth/oidc/callback"

func oidcLogin(q *req) error {
	p := q.provider()
	if p == nil {
		return errNoSSO
	}
	next := safeNext(q.r.URL.Query().Get("next"))
	to, attempt, err := p.Begin(q.r.Context(), q.base()+callbackPath, next)
	if err != nil {
		slog.Warn("starting a single sign-on login", "error", err)
		hint := ", or use a local account"
		if q.site == site.Public {
			hint = ""
		}
		return q.loginPage(502, next, "The single sign-on server can't be reached right now. Try again later"+hint+".", true)
	}
	q.addAttempt(attempt)
	http.Redirect(q.w, q.r, to, http.StatusFound)
	return nil
}

func oidcCallback(q *req) error {
	p := q.provider()
	if p == nil {
		return errNoSSO
	}
	query := q.r.URL.Query()
	attempt, known := q.takeAttempt(query.Get("state"))
	next := safeNext(attempt.Next)
	refuse := func(reason string) error {
		slog.Info("single sign-on login failed", "reason", reason)
		return q.loginPage(400, next, "Single sign-on failed: "+reason, false)
	}
	if code := query.Get("error"); code != "" {
		if d := query.Get("error_description"); d != "" {
			code = d
		}
		return refuse(code)
	}
	if !known {
		return refuse("this login was started in another browser or too long ago. Try again.")
	}
	tokens, err := p.Finish(q.r.Context(), q.base()+callbackPath, query.Get("code"), attempt)
	var refused auth.LoginError
	if errors.As(err, &refused) {
		return refuse(refused.Error())
	} else if err != nil {
		slog.Warn("finishing a single sign-on login", "error", err)
		return q.loginPage(502, next, "The single sign-on server can't be reached right now.", false)
	}
	u, err := auth.Provision(q.s.DB, q.s.Cfg, p, q.site, tokens)
	var problem auth.ProvisioningError
	if errors.As(err, &problem) {
		return q.loginPage(403, next, problem.Error(), false)
	} else if err != nil {
		return err
	}
	tokenID, err := q.s.tokens.Store(u.ID, q.site, tokens) // for apps that get the viewer's access token
	if err != nil {
		return err
	}
	q.s.tokens.Discard(q.session.TokenID) // of a session this one replaces
	if err := q.logIn(u, "oidc", p.SessionLength()); err != nil {
		return err
	}
	q.session.IDToken, q.session.TokenID = tokens.ID, tokenID
	q.setCookie(loginHintCookie, "oidc", 365*24*time.Hour)
	return q.redirect(next)
}

const loggedOut = "/login?logged_out=1"

func logout(q *req) error {
	old := q.session
	q.s.tokens.Discard(old.TokenID)
	if err := q.endSession(); err != nil {
		return err
	}
	if p := q.provider(); p != nil && old.Via == "oidc" {
		if to := p.LogoutURL(q.r.Context(), old.IDToken, q.base()+loggedOut); to != "" {
			return q.redirect(to)
		}
	}
	return q.redirect(loggedOut)
}

// ---- account ----------------------------------------------------------------------------

type accountPage struct {
	page
	Message, Error string
	NewToken       string
	CanUseAPI      bool
	APIBase        string
	Tokens         []store.APIToken
}

func (q *req) accountPage(status int, p accountPage) (err error) {
	p.page, p.CanUseAPI, p.APIBase = q.page(), auth.CanCreate(q.user), q.base()
	if p.CanUseAPI {
		if p.Tokens, err = store.APITokens(q.s.DB, q.user.ID); err != nil {
			return err
		}
	}
	return q.render(status, "account.html", p)
}

func changePassword(q *req) error {
	if err := q.required("current", "new", "confirm"); err != nil {
		return err
	}
	u, password := q.user, q.form("new")
	problem := ""
	switch {
	case u.IsExternal():
		problem = "Your account is managed by single sign-on; change your password there."
	case !crypt.VerifyPassword(string(u.PasswordHash), q.form("current")):
		problem = "Your current password is wrong."
	case password != q.form("confirm"):
		problem = "The new passwords don't match."
	case len([]rune(password)) < crypt.MinPasswordLength:
		problem = "Use at least " + strconv.Itoa(crypt.MinPasswordLength) + " characters."
	}
	if problem != "" {
		return q.accountPage(400, accountPage{Error: problem})
	}
	if err := setPassword(q.s.DB, u, password); err != nil {
		return err
	}
	if err := q.logIn(u, "local", 0); err != nil { // all other sessions are over
		return err
	}
	return q.accountPage(200, accountPage{Message: "Password changed."})
}

// setPassword also ends the user's sessions.
func setPassword(db store.Q, u *store.User, password string) error {
	hash, err := crypt.HashPassword(password)
	if err != nil {
		return err
	}
	u.PasswordHash = store.Text(hash)
	u.SessionVersion++
	return store.UpdateUser(db, u)
}

func createToken(q *req) error {
	if !auth.CanCreate(q.user) {
		return fail(403, "API tokens are for admins and publishers")
	}
	days, err := strconv.Atoi(q.form("days"))
	if err != nil || days < 0 || days > 36500 {
		days = 90
	}
	plain, err := auth.CreateToken(q.s.DB, q.user.ID, q.form("name"), days)
	if err != nil {
		return err
	}
	return q.accountPage(200, accountPage{NewToken: plain, Message: "Token created. Copy it now; it won't be shown again."})
}

func deleteToken(q *req) error {
	if err := store.DeleteAPIToken(q.s.DB, q.id(), q.user.ID); err != nil {
		return err
	}
	return q.redirect("/account#tokens")
}

// ---- forwardAuth ------------------------------------------------------------------------------

// browserRedirect is for answers that Traefik passes on: it resolves a relative
// Location against the auth server's URL, so this is an absolute URL on the host
// the browser asked for.
func (q *req) browserRedirect(path string) error {
	if host := q.r.Header.Get("X-Forwarded-Host"); host != "" {
		proto := q.r.Header.Get("X-Forwarded-Proto")
		if proto == "" {
			proto = "http"
		}
		path = proto + "://" + host + path
	}
	q.w.Header().Set("Location", path)
	q.w.WriteHeader(http.StatusFound)
	return nil
}

// ownCookies are the prefixes of the platform's cookies, see cookieName.
var ownCookies = []string{"platform_", "__host-platform_"}

// appCookies returns the Cookie header without the platform's own cookies. Apps
// must not see them: with a viewer's session, an app (or someone who broke into
// it) could do everything on the platform that the viewer can.
func appCookies(h http.Header) string {
	var keep []string
	for part := range strings.SplitSeq(strings.Join(h.Values("Cookie"), ";"), ";") {
		part = strings.TrimSpace(part)
		ours := slices.ContainsFunc(ownCookies, func(prefix string) bool { return strings.HasPrefix(strings.ToLower(part), prefix) })
		if part != "" && !ours {
			keep = append(keep, part)
		}
	}
	return strings.Join(keep, "; ")
}

// forwardAuth decides about access to /apps/<project>/ and /docs/<project>/.
func forwardAuth(q *req) error {
	uri, method := q.r.Header.Get("X-Forwarded-Uri"), q.r.Header.Get("X-Forwarded-Method")
	if project := auth.ContentProject(uri); project != "" && project != q.hostProject {
		if base := q.projectURL(project); base != "" { // nothing is served here, but old links go on working
			if !reads(method) {
				return q.text(403, "Forbidden")
			}
			q.w.Header().Set("Location", base+uri)
			q.w.WriteHeader(http.StatusFound)
			return nil
		}
	}
	if fromElsewhere(q.r.Header.Get("X-Forwarded-Host"), method, q.r.Header) {
		slog.Info("refused a request that a page of another host name made", "uri", uri, "origin", q.r.Header.Get("Origin"))
		return q.text(403, errElsewhere.msg)
	}
	d, err := auth.Decide(q.s.DB, q.s.Cfg, q.user, uri, q.wantsHTML(), q.site)
	if err != nil {
		return err
	}
	switch d.Status {
	case 302:
		return q.browserRedirect(d.Location)
	case 401:
		return q.text(401, "Login required")
	case 403:
		return q.text(403, "Forbidden")
	case 404:
		return q.text(404, "Not found")
	}
	if d.App != "" {
		q.s.apps.RecordRequest(d.App)
	}
	token := ""
	if d.ForwardToken {
		if token, err = q.s.tokens.AccessToken(q.r.Context(), q.session.TokenID, q.user.ID); err != nil {
			return err
		}
		if token == "" && q.wantsHTML() && q.session.Via == "oidc" {
			// The app needs the viewer's access token, but this session has none
			// (logged in before it was kept, or the provider's session ended): log in
			// again, which is silent while the Keycloak session is alive.
			if q.hostProject != "" {
				return q.browserRedirect("/login?renew=1&next=" + auth.Quote(uri))
			}
			return q.browserRedirect("/auth/oidc/login?next=" + auth.Quote(uri))
		}
	}
	// All headers are always sent (possibly empty), so Traefik replaces whatever a
	// client put there (authResponseHeaders in traefik/dynamic.yml).
	h := q.w.Header()
	h.Set("X-Platform-User", q.user.Username)
	h.Set("X-Platform-Email", string(q.user.Email))
	h.Set("X-Platform-Access-Token", token)
	if c := appCookies(q.r.Header); c != "" { // without the header, Traefik removes it
		h.Set("Cookie", c)
	}
	q.w.WriteHeader(http.StatusOK)
	return nil
}
