package auth

import (
	"context"
	"errors"
	"hash/maphash"
	"log/slog"
	"sync"
	"time"

	"minihost/internal/core"
	"minihost/internal/crypt"
	"minihost/internal/site"
	"minihost/internal/store"
)

// refreshMargin is how long before its expiry an access token is renewed, so the
// app gets one that is still valid when it uses it a moment later.
const refreshMargin = time.Minute

// AppTokens keeps viewers' access tokens for apps that ask for them.
//
// With PLATFORM_FORWARD_ACCESS_TOKENS on, every single sign-on login keeps the
// provider's access and refresh token, encrypted, in oidc_tokens. The session
// cookie only holds the row's random id: it has no room for the tokens. Apps whose
// platform.toml sets `[app] forward_access_token = true` get the viewer's access
// token in the X-Platform-Access-Token header, so they can call other services as
// that person, e.g. PostgreSQL with OAuth.
//
// Access tokens are short-lived (Keycloak: 5 minutes by default), so the token is
// renewed with the refresh token shortly before it expires. Once the provider
// refuses the refresh token (its session ended), the session has no token left and
// forwardAuth sends the browser through the login again. Logout deletes the row;
// rows of expired sessions are purged at the next login.
type AppTokens struct {
	*core.Core
	Providers map[string]*Provider // by site

	// A page load sends several requests through forwardAuth at once; only one of
	// them should refresh. A fixed number of locks keeps memory bounded.
	locks [64]sync.Mutex
	seed  maphash.Seed
}

func NewAppTokens(c *core.Core) *AppTokens {
	return &AppTokens{Core: c, seed: maphash.MakeSeed(), Providers: map[string]*Provider{
		site.Internal: NewProvider(c.Cfg, site.Internal), site.Public: NewProvider(c.Cfg, site.Public)}}
}

// Store keeps the tokens of a fresh login and returns the id for the session
// cookie, "" if there is nothing to keep.
func (a *AppTokens) Store(userID int64, where string, t *Tokens) (string, error) {
	p := a.Providers[where]
	if t.Access == "" || p == nil || !a.Cfg.ForwardAccessTokens {
		return "", nil
	}
	row := &store.OIDCToken{ID: crypt.RandomToken(32), UserID: userID, Site: where, AccessTokenEnc: a.Box.Encrypt(t.Access),
		ExpiresAt: dbTime(t.ExpiresAt), SessionExpiresAt: dbTime(time.Now().Add(p.SessionLength()))}
	if t.Refresh != "" {
		row.RefreshTokenEnc = store.Text(a.Box.Encrypt(t.Refresh))
	}
	return row.ID, store.InsertOIDCToken(a.DB, row)
}

func dbTime(t time.Time) store.Time { return store.Time{Time: t.UTC().Truncate(time.Microsecond)} }

// Discard forgets the tokens of a session that ended.
func (a *AppTokens) Discard(sid string) {
	if sid == "" {
		return
	}
	if err := store.DeleteOIDCToken(a.DB, sid); err != nil {
		slog.Error("deleting a session's tokens", "error", err)
	}
}

// AccessToken returns a currently valid access token of this session, renewed if
// it is about to expire; "" if there is none (any more).
func (a *AppTokens) AccessToken(ctx context.Context, sid string, userID int64) (string, error) {
	if sid == "" {
		return "", nil
	}
	lock := &a.locks[maphash.String(a.seed, sid)%uint64(len(a.locks))]
	lock.Lock()
	defer lock.Unlock()
	// read under the lock: a request that waited for another one's refresh sees
	// the renewed token
	row, err := store.OIDCTokenByID(a.DB, sid)
	if err != nil || row == nil || row.UserID != userID {
		return "", err
	}
	if time.Until(row.ExpiresAt.Time) <= refreshMargin && row.RefreshTokenEnc != "" {
		if err := a.renew(ctx, row); err != nil {
			return "", err
		}
	}
	if !row.ExpiresAt.After(time.Now()) {
		return "", nil
	}
	return a.Box.Decrypt(row.AccessTokenEnc) // also if it couldn't be renewed but is still valid
}

func (a *AppTokens) renew(ctx context.Context, row *store.OIDCToken) error {
	refresh, err := a.Box.Decrypt(string(row.RefreshTokenEnc))
	if err != nil {
		return err
	}
	t := &Tokens{}
	if p := a.Providers[row.Site]; p == nil {
		err = LoginError("single sign-on is no longer configured")
	} else {
		// A browser that gives up must not waste a refresh token that can be used
		// only once.
		t, err = p.Refresh(context.WithoutCancel(ctx), refresh)
	}
	var refused LoginError
	switch {
	case errors.As(err, &refused):
		slog.Info("an access token can't be renewed", "user", row.UserID, "error", err)
		row.RefreshTokenEnc = "" // don't ask again for every request
	case err != nil:
		slog.Warn("renewing an access token failed", "user", row.UserID, "error", err)
		return nil
	default:
		row.AccessTokenEnc, row.ExpiresAt = a.Box.Encrypt(t.Access), dbTime(t.ExpiresAt)
		if t.Refresh != "" { // Keycloak sends a new one each time
			row.RefreshTokenEnc = store.Text(a.Box.Encrypt(t.Refresh))
		}
	}
	return store.UpdateOIDCToken(a.DB, row)
}
