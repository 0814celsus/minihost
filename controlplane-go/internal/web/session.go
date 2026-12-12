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
// what lets Traefik's forwardAuth check access. Name and format are those of the
// Python control plane, so switching between the two keeps everyone logged in.
const (
	sessionCookie = "platform_session"
	// loginHintCookie remembers that this browser logs in through single sign-on,
	// so /login can go straight to the provider.
	loginHintCookie = "platform_login_hint"
	maxAttempts     = 4 // logins in progress, e.g. in several tabs
)

// session is the content of the cookie. It is readable by the browser's owner.
type session struct {
	UserID  int64  `json:"uid,omitempty"`
	Version int64  `json:"sv,omitempty"` // of the user, see store.User.SessionVersion
	CSRF    string `json:"csrf,omitempty"`
	Via     string `json:"via,omitempty"`  // local | oidc
	Site    string `json:"site,omitempty"` // where it was created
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
	c, err := r.Cookie(sessionCookie)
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
	c := &http.Cookie{Name: sessionCookie, Path: "/", HttpOnly: true, SameSite: http.SameSiteLaxMode, Secure: s.Cfg.CookieSecure}
	if bytes.Equal(now, emptySession) {
		c.Value, c.MaxAge = "null", -1
	} else {
		c.Value = s.signer.Sign(base64.StdEncoding.EncodeToString(now), time.Now())
		c.MaxAge = int(s.sessionMaxAge().Seconds())
	}
	http.SetCookie(w, c)
}

// logIn starts a new session for a user. length 0 means as long as the cookie.
func (q *req) logIn(u *store.User, via string, length time.Duration) {
	q.session = session{UserID: u.ID, Version: u.SessionVersion, CSRF: crypt.RandomToken(24), Via: via, Site: q.site}
	if length > 0 {
		q.session.Expires = time.Now().Add(length).Unix()
	}
	q.user = u
}

// csrf is the token that forms and scripts must send back.
func (q *req) csrf() string {
	if q.session.CSRF == "" {
		q.session.CSRF = crypt.RandomToken(24)
	}
	return q.session.CSRF
}

// loadUser sets q.user if the session is a valid one for this site.
//
// A session only works on the site it was created on, and people from the public
// site's realm only ever on the public site (and everyone else only on the
// internal one). Session cookies are per host anyway; this also covers a cookie
// copied from one host to the other.
func (q *req) loadUser() error {
	sess := &q.session
	if sess.UserID == 0 || sess.Expires != 0 && time.Now().Unix() > sess.Expires {
		return nil
	}
	created := sess.Site
	if created == "" {
		created = site.Internal
	}
	if created != q.site {
		return nil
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
