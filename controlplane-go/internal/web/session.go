package web

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"slices"
	"time"

	"minihost/internal/auth"
	"minihost/internal/crypt"
	"minihost/internal/site"
	"minihost/internal/store"
)

// The session is a signed cookie. It is sent to /apps and /docs too, which is
// what lets Traefik's forwardAuth check access. The format is that of the Python
// control plane; the name too, except for the prefix from cookieName.
const (
	sessionCookie = "platform_session"
	// loginHintCookie remembers that this browser logs in through single sign-on,
	// so /login can go straight to the provider.
	loginHintCookie = "platform_login_hint"
	maxAttempts     = 4 // logins in progress, e.g. in several tabs
)

// cookieName is the name of one of our cookies in the browser. With HTTPS it gets
// the prefix that makes browsers refuse the cookie unless this very host sets it:
// otherwise pages on sibling host names (apps.example.org and minihost.example.org)
// could plant a session cookie of their choice for all of example.org.
func (s *Server) cookieName(name string) string {
	if s.Cfg.CookieSecure {
		return "__Host-" + name
	}
	return name
}

// setCookie sets a cookie besides the session; with age 0 it is deleted.
func (q *req) setCookie(name, value string, age time.Duration) {
	c := &http.Cookie{Name: q.s.cookieName(name), Value: value, Path: "/", MaxAge: int(age.Seconds()), HttpOnly: true,
		SameSite: http.SameSiteLaxMode, Secure: q.s.Cfg.CookieSecure}
	if age == 0 {
		c.MaxAge = -1
	}
	http.SetCookie(q.w, c)
}

// session is the content of the cookie. It is readable by the browser's owner.
type session struct {
	UserID  int64  `json:"uid,omitempty"`
	Version int64  `json:"sv,omitempty"` // of the user, see store.User.SessionVersion
	CSRF    string `json:"csrf,omitempty"`
	Via     string `json:"via,omitempty"`  // local | oidc
	Site    string `json:"site,omitempty"` // where it is valid, see req.place
	ID      string `json:"sid,omitempty"`  // the same in the sessions on projects' host names
	IDToken string `json:"idt,omitempty"`  // for logging out at the provider too
	Expires int64  `json:"exp,omitempty"`  // single sign-on sessions end earlier than the cookie
	TokenID string `json:"tsid,omitempty"` // see auth.AppTokens

	Attempts []auth.Attempt `json:"oidc,omitempty"`
}

func (s *session) encode() []byte {
	b, _ := json.Marshal(s) // plain fields: can't fail
	return b
}

var emptySession = (&session{}).encode()

// readSession decodes the cookie and returns what was in it, for comparing.
func (s *Server) readSession(r *http.Request) (sess session, before []byte) {
	c, err := r.Cookie(s.cookieName(sessionCookie))
	if err != nil {
		return session{}, emptySession
	}
	if value, ok := s.signer.Unsign(c.Value, s.sessionMaxAge(), time.Now()); ok {
		if raw, err := base64.StdEncoding.DecodeString(value); err != nil || json.Unmarshal(raw, &sess) != nil {
			sess = session{}
		}
	}
	return sess, sess.encode()
}

func (s *Server) sessionMaxAge() time.Duration {
	return time.Duration(s.Cfg.SessionMaxAgeDays) * 24 * time.Hour
}

// writeSession sets the cookie if the session changed.
func (s *Server) writeSession(w http.ResponseWriter, sess *session, before []byte) {
	now := sess.encode()
	if bytes.Equal(now, before) {
		return
	}
	c := &http.Cookie{Name: s.cookieName(sessionCookie), Path: "/", HttpOnly: true, SameSite: http.SameSiteLaxMode, Secure: s.Cfg.CookieSecure}
	if bytes.Equal(now, emptySession) {
		c.Value, c.MaxAge = "null", -1
	} else {
		c.Value = s.signer.Sign(base64.StdEncoding.EncodeToString(now), time.Now())
		c.MaxAge = int(s.sessionMaxAge().Seconds())
	}
	http.SetCookie(w, c)
}

// logIn starts a new session for a user. length 0 means as long as the cookie.
func (q *req) logIn(u *store.User, via string, length time.Duration) error {
	id := q.session.ID
	if q.session.UserID != u.ID { // else the sessions on projects' host names go on
		if err := q.endSession(); err != nil {
			return err
		}
		id = ""
	}
	q.session = session{UserID: u.ID, Version: u.SessionVersion, CSRF: crypt.RandomToken(24), Via: via, Site: q.place(), ID: id}
	if length > 0 {
		q.session.Expires = time.Now().Add(length).Unix()
	}
	q.user = u
	q.sessionID()
	return nil
}

// sessionID identifies the session in the list of those that were ended.
func (q *req) sessionID() string {
	if q.session.ID == "" { // new, or from before there were any
		q.session.ID = crypt.RandomToken(18)
	}
	return q.session.ID
}

// endSession logs out, here and on all projects' host names.
func (q *req) endSession() error {
	id := q.session.ID
	q.session, q.user = session{}, nil
	if id == "" {
		return nil
	}
	return store.EndSession(q.s.DB, id, time.Now().Add(q.s.sessionMaxAge()))
}

// place is where a session made now is valid: on this site's host name, or on that
// of a project.
func (q *req) place() string {
	if q.hostProject != "" {
		return placeOf(q.site, q.hostProject)
	}
	return q.site
}

func placeOf(where, project string) string { return where + "/" + project }

// csrf is the token that forms and scripts must send back.
func (q *req) csrf() string {
	if q.session.CSRF == "" {
		q.session.CSRF = crypt.RandomToken(24)
	}
	return q.session.CSRF
}

// loadUser sets q.user if the session is a valid one for this host name.
//
// A session only works on the site it was created for, and people from the public
// site's realm only ever on the public site (and everyone else only on the
// internal one). Session cookies are per host anyway; this also covers a cookie
// copied from one host to the other, like from one project's to another's.
func (q *req) loadUser() error {
	sess := &q.session
	if sess.UserID == 0 || sess.Expires != 0 && time.Now().Unix() > sess.Expires {
		return nil
	}
	created := sess.Site
	if created == "" {
		created = site.Internal
	}
	if created != q.place() {
		return nil
	}
	if sess.ID != "" {
		if ended, err := store.SessionEnded(q.s.DB, sess.ID); err != nil {
			return err
		} else if ended {
			q.session = session{} // a copy of the cookie must not be signed anew
			return nil
		}
	}
	u, err := store.UserByID(q.s.DB, sess.UserID)
	if err != nil || u == nil {
		return err
	}
	if u.SessionVersion == sess.Version && u.IsExtern() == (q.site == site.Public) {
		q.user = u
	}
	return nil
}

func (q *req) addAttempt(a auth.Attempt) {
	q.pruneAttempts()
	if n := len(q.session.Attempts); n >= maxAttempts {
		q.session.Attempts = q.session.Attempts[n-maxAttempts+1:]
	}
	q.session.Attempts = append(q.session.Attempts, a)
}

// takeAttempt finds the login that state belongs to and forgets it.
func (q *req) takeAttempt(state string) (auth.Attempt, bool) {
	q.pruneAttempts()
	i := slices.IndexFunc(q.session.Attempts, func(a auth.Attempt) bool { return crypt.Equal(a.State, state) })
	if i < 0 {
		return auth.Attempt{}, false
	}
	a := q.session.Attempts[i]
	q.session.Attempts = slices.Delete(slices.Clone(q.session.Attempts), i, i+1)
	return a, true
}

func (q *req) pruneAttempts() {
	q.session.Attempts = slices.DeleteFunc(slices.Clone(q.session.Attempts), func(a auth.Attempt) bool { return a.Expires < time.Now().Unix() })
}
