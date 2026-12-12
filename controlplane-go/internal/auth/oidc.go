package auth

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/jmoiron/sqlx"
	"golang.org/x/oauth2"

	"minihost/internal/config"
	"minihost/internal/crypt"
	"minihost/internal/sharing"
	"minihost/internal/site"
	"minihost/internal/store"
)

// Single sign-on through an OIDC provider (Keycloak): authorization code flow
// with PKCE. Keycloak decides who is an admin (OIDCAdminRole) and who may publish
// projects (OIDCPublisherRole): realm role, client role or group. Per-project
// access is granted in miniHost. Users are created on their first login, which
// also claims projects shared with them before.
//
// The public site has its own issuer and client. People logging in there become
// "extern" users: never admin or publisher, whatever their token says.

const (
	providerTimeout = 10 * time.Second
	clockSkew       = 2 * time.Minute // tolerated when checking a token's expiry
	retryAfter      = 3 * time.Second // logins in between fail at once instead of queueing up
)

// ErrUnavailable means the provider can't be reached or gave a useless answer.
var ErrUnavailable = errors.New("single sign-on server unavailable")

// LoginError is the provider's refusal, or an answer that can't be trusted.
type LoginError string

func (e LoginError) Error() string { return string(e) }

// Provider is the OIDC client of one site.
type Provider struct {
	Issuer       string
	ClientID     string
	SessionHours int

	secret string
	scopes []string
	http   *http.Client

	mu       sync.Mutex
	meta     *metadata // discovered on first use
	failed   error     // the last attempt, if it didn't work
	failedAt time.Time
}

type metadata struct {
	Issuer        string   `json:"issuer"`
	AuthURL       string   `json:"authorization_endpoint"`
	TokenURL      string   `json:"token_endpoint"`
	JWKSURL       string   `json:"jwks_uri"`
	EndSessionURL string   `json:"end_session_endpoint"`
	Algorithms    []string `json:"id_token_signing_alg_values_supported"`

	provider *oidc.Provider
}

// NewProvider returns the client for a site, nil if single sign-on is off there.
func NewProvider(cfg *config.Config, where string) *Provider {
	p := &Provider{Issuer: cfg.OIDCIssuer, ClientID: cfg.OIDCClientID, secret: cfg.OIDCClientSecret, SessionHours: cfg.OIDCSessionHours}
	if where == site.Public {
		if !cfg.PublicSiteEnabled() {
			return nil
		}
		p = &Provider{Issuer: cfg.PublicOIDCIssuer, ClientID: cfg.PublicOIDCClientID, secret: cfg.PublicOIDCClientSecret,
			SessionHours: cfg.PublicOIDCSessionHours}
	}
	if p.Issuer == "" {
		return nil
	}
	p.scopes = strings.Fields(cfg.OIDCScopes)
	p.http = &http.Client{Timeout: providerTimeout}
	return p
}

// SessionLength is how long a login lasts before it is checked with the provider
// again, so someone disabled in Keycloak loses access within that time.
func (p *Provider) SessionLength() time.Duration { return time.Duration(p.SessionHours) * time.Hour }

func (p *Provider) context(ctx context.Context) context.Context {
	return oidc.ClientContext(ctx, p.http)
}

func (p *Provider) discover(ctx context.Context) (*metadata, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.meta != nil {
		return p.meta, nil
	}
	if p.failed != nil && time.Since(p.failedAt) < retryAfter {
		return nil, p.failed
	}
	m, err := p.fetch(ctx)
	if err != nil {
		if ctx.Err() == nil { // else it was the browser that gave up
			p.failed, p.failedAt = err, time.Now()
		}
		return nil, err
	}
	p.meta = m
	return m, nil
}

func (p *Provider) fetch(ctx context.Context) (*metadata, error) {
	var m metadata
	if err := getJSON(ctx, p.http, strings.TrimRight(p.Issuer, "/")+"/.well-known/openid-configuration", "", &m); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	if m.Issuer == "" || m.AuthURL == "" || m.TokenURL == "" || m.JWKSURL == "" {
		return nil, fmt.Errorf("%w: incomplete openid-configuration", ErrUnavailable)
	}
	// The provider outlives this request: it fetches signing keys later on.
	m.provider = (&oidc.ProviderConfig{IssuerURL: m.Issuer, AuthURL: m.AuthURL, TokenURL: m.TokenURL, JWKSURL: m.JWKSURL,
		Algorithms: m.Algorithms}).NewProvider(p.context(context.Background()))
	return &m, nil
}

func (p *Provider) oauth(m *metadata, redirect string) *oauth2.Config {
	e := oauth2.Endpoint{AuthURL: m.AuthURL, TokenURL: m.TokenURL, AuthStyle: oauth2.AuthStyleInParams}
	return &oauth2.Config{ClientID: p.ClientID, ClientSecret: p.secret, Endpoint: e, RedirectURL: redirect, Scopes: p.scopes}
}

// Attempt is what has to be remembered between the two halves of a login.
type Attempt struct {
	State    string `json:"state"`
	Nonce    string `json:"nonce"`
	Verifier string `json:"verifier"`
	Next     string `json:"next"` // where to go afterwards
	Expires  int64  `json:"exp"`
}

// Begin starts a login: send the browser to the returned URL.
func (p *Provider) Begin(ctx context.Context, redirect, next string) (string, Attempt, error) {
	m, err := p.discover(ctx)
	if err != nil {
		return "", Attempt{}, err
	}
	a := Attempt{State: crypt.RandomToken(24), Nonce: crypt.RandomToken(24), Verifier: oauth2.GenerateVerifier(), Next: next,
		Expires: time.Now().Add(time.Hour).Unix()}
	return p.oauth(m, redirect).AuthCodeURL(a.State, oidc.Nonce(a.Nonce), oauth2.S256ChallengeOption(a.Verifier)), a, nil
}

// Tokens is the provider's answer to a login or a refresh.
type Tokens struct {
	Access    string
	Refresh   string
	ID        string // the raw ID token
	ExpiresAt time.Time
	Claims    map[string]any // of the verified ID token
}

// Finish exchanges the code of a callback for tokens and verifies the ID token.
func (p *Provider) Finish(ctx context.Context, redirect, code string, a Attempt) (*Tokens, error) {
	m, err := p.discover(ctx)
	if err != nil {
		return nil, err
	}
	tok, err := p.oauth(m, redirect).Exchange(p.context(ctx), code, oauth2.VerifierOption(a.Verifier))
	if err != nil {
		return nil, tokenError(err)
	}
	t := newTokens(tok)
	if t.ID == "" {
		return nil, LoginError("the provider sent no ID token (is the scope openid missing?)")
	}
	verifier := m.provider.Verifier(&oidc.Config{ClientID: p.ClientID, Now: func() time.Time { return time.Now().Add(-clockSkew) }})
	id, err := verifier.Verify(p.context(ctx), t.ID)
	if err != nil {
		return nil, LoginError(err.Error())
	}
	if !crypt.Equal(id.Nonce, a.Nonce) {
		return nil, LoginError("the ID token is for another login")
	}
	if err := id.Claims(&t.Claims); err != nil {
		return nil, LoginError(err.Error())
	}
	return t, nil
}

// Refresh gets a new access token. The error is a LoginError if the provider
// refused the refresh token: its session is over.
func (p *Provider) Refresh(ctx context.Context, refresh string) (*Tokens, error) {
	m, err := p.discover(ctx)
	if err != nil {
		return nil, err
	}
	tok, err := p.oauth(m, "").TokenSource(p.context(ctx), &oauth2.Token{RefreshToken: refresh}).Token()
	if err != nil {
		return nil, tokenError(err)
	}
	return newTokens(tok), nil
}

// tokenError tells refusals (LoginError) from outages (ErrUnavailable).
func tokenError(err error) error {
	var re *oauth2.RetrieveError
	if errors.As(err, &re) && re.Response != nil && (re.Response.StatusCode == 400 || re.Response.StatusCode == 401) {
		switch {
		case re.ErrorDescription != "":
			return LoginError(re.ErrorDescription)
		case re.ErrorCode != "":
			return LoginError(re.ErrorCode)
		}
		return LoginError(fmt.Sprintf("the provider answered with status %d", re.Response.StatusCode))
	}
	return fmt.Errorf("%w: %w", ErrUnavailable, err)
}

func newTokens(tok *oauth2.Token) *Tokens {
	t := &Tokens{Access: tok.AccessToken, Refresh: tok.RefreshToken, ExpiresAt: tok.Expiry}
	t.ID, _ = tok.Extra("id_token").(string)
	if t.ExpiresAt.IsZero() { // no expires_in: look into the token; unknown counts as expired
		t.ExpiresAt = time.Now()
		if exp, ok := jwtClaims(t.Access)["exp"].(float64); ok {
			t.ExpiresAt = time.Unix(int64(exp), 0)
		}
	}
	return t
}

// LogoutURL ends the provider's session too, otherwise the next visit logs
// straight back in. It is "" if the provider has no such thing.
func (p *Provider) LogoutURL(ctx context.Context, idToken, back string) string {
	m, err := p.discover(ctx)
	if err != nil || m.EndSessionURL == "" {
		return ""
	}
	q := url.Values{"client_id": {p.ClientID}, "post_logout_redirect_uri": {back}}
	if idToken != "" {
		q.Set("id_token_hint", idToken)
	}
	return m.EndSessionURL + "?" + q.Encode()
}

func getJSON(ctx context.Context, c *http.Client, url, bearer string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	return doJSON(c, req, out)
}

// statusError is an unexpected HTTP status.
type statusError int

func (e statusError) Error() string { return fmt.Sprintf("HTTP status %d", int(e)) }

func doJSON(c *http.Client, req *http.Request, out any) error {
	res, err := c.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, 4<<20))
	if err != nil {
		return err
	}
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: %w", req.URL.Redacted(), statusError(res.StatusCode))
	}
	return json.Unmarshal(body, out)
}

// ---- claims ---------------------------------------------------------------------------

// jwtClaims returns a JWT's claims without verifying it. Only used for access
// tokens, which come straight from the provider's token endpoint.
func jwtClaims(token string) map[string]any {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(parts[1], "="))
	if err != nil {
		return nil
	}
	var claims map[string]any
	if json.Unmarshal(raw, &claims) != nil {
		return nil
	}
	return claims
}

// dig follows keys through nested claims; nil if something is missing.
func dig(claims map[string]any, keys ...string) any {
	var v any = claims
	for _, k := range keys {
		m, ok := v.(map[string]any)
		if !ok {
			return nil
		}
		v = m[k]
	}
	return v
}

func stringsIn(v any) []string {
	list, _ := v.([]any)
	var out []string
	for _, x := range list {
		if s, ok := x.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

// Roles returns the realm roles, this client's roles and the groups in the ID
// and access token. Groups count by full path and by last segment.
func (p *Provider) Roles(t *Tokens) map[string]bool {
	names := map[string]bool{}
	for _, claims := range []map[string]any{t.Claims, jwtClaims(t.Access)} {
		for _, r := range append(stringsIn(dig(claims, "realm_access", "roles")), stringsIn(dig(claims, "resource_access", p.ClientID, "roles"))...) {
			names[r] = true
		}
		for _, g := range stringsIn(claims["groups"]) {
			g = strings.Trim(g, "/")
			names[g], names[g[strings.LastIndexByte(g, '/')+1:]] = true, true
		}
	}
	return names
}

// ProvisioningError is why a person who logged in at the provider can't get an account.
type ProvisioningError string

func (e ProvisioningError) Error() string { return string(e) }

// Provision finds or creates the account for an ID token's claims, updates it and
// claims its invites.
func Provision(db *store.DB, cfg *config.Config, p *Provider, where string, t *Tokens) (u *store.User, err error) {
	text := func(key string) string {
		s, _ := t.Claims[key].(string)
		return s
	}
	sub, email := text("sub"), strings.TrimSpace(text("email"))
	username, verified := truncate(strings.TrimSpace(text("preferred_username")), 64), t.Claims["email_verified"] == true
	source := store.AuthOIDC
	if where == site.Public {
		// Anyone can sign up there, so the only name that means something is an
		// e-mail address that the provider has checked.
		source, sub, username = store.AuthExtern, p.Issuer+"#"+sub, email
	}
	if username == "" {
		username = truncate(email, 64)
	}
	if text("sub") == "" || username == "" {
		return nil, ProvisioningError("The identity provider didn't send a user id and username.")
	}
	roles := p.Roles(t)
	err = db.Tx(func(tx *sqlx.Tx) error {
		if u, err = store.UserByExternalID(tx, sub); err != nil {
			return err
		}
		if source == store.AuthExtern && !verified {
			// Else someone could sign up with another person's address and wait for
			// a project to be shared with it.
			if u == nil || !strings.EqualFold(string(u.Email), email) {
				return ProvisioningError("Your e-mail address isn't confirmed yet. Open the link in the e-mail you got when " +
					"you signed up, then log in again.")
			}
			slog.Warn("a person from the internet logged in without a confirmed e-mail address", "user", u.ID)
		}
		clash, err := store.UserByName(tx, username)
		if err != nil {
			return err
		}
		if clash != nil && (u == nil || clash.ID != u.ID) {
			if clash.AuthSource == store.AuthLocal {
				return ProvisioningError(fmt.Sprintf("A local account named '%s' already exists. An admin has to rename or delete it "+
					"before you can log in with single sign-on.", username))
			}
			return ProvisioningError(fmt.Sprintf("Another single sign-on account is already called '%s'. Ask an admin to "+
				"delete the old one on the Users page.", username))
		}
		isNew := u == nil
		if isNew {
			u = &store.User{AuthSource: source, ExternalID: store.Text(sub)}
		}
		u.Username, u.Email, u.LastLoginAt = username, store.Text(email), store.Now()
		// people from the internet never get more than viewer access
		u.IsAdmin = source != store.AuthExtern && roles[cfg.OIDCAdminRole]
		u.IsPublisher = source != store.AuthExtern && roles[cfg.OIDCPublisherRole]
		if isNew {
			err = store.InsertUser(tx, u)
		} else {
			err = store.UpdateUser(tx, u)
		}
		if err != nil {
			return err
		}
		return sharing.ClaimInvites(tx, u, verified)
	})
	if err != nil {
		return nil, err
	}
	return u, nil
}
