package auth

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"minihost/internal/config"
	"minihost/internal/sharing"
	"minihost/internal/store"
)

// Person is someone to share with. Who is what to put in the share form.
type Person struct {
	Username string
	Email    string
	Name     string
	Source   string // realm | local | oidc | extern
	Who      string
}

// Directory finds people to share with: accounts plus users of the Keycloak
// realm(s).
//
// Realm search uses Keycloak's admin REST API with the OIDC client's service
// account. That account needs the realm-management role "view-users"; without it,
// search falls back to existing accounts, and the UI lets the owner type a
// username or e-mail address.
//
// With the public site configured, the public realm is searched too, for projects
// switched on for the internet. Its admin API is reached through
// PLATFORM_PUBLIC_OIDC_ADMIN_URL, because a public Keycloak host name normally
// doesn't serve /admin.
type Directory struct {
	internal *realm // nil: not configured
	public   *realm
}

// NewDirectory sets up the realm search for what is configured.
func NewDirectory(cfg *config.Config) *Directory {
	d := &Directory{}
	c := &http.Client{Timeout: providerTimeout}
	if cfg.OIDCEnabled() && cfg.OIDCClientSecret != "" {
		d.internal = &realm{http: c, issuer: cfg.OIDCIssuer, clientID: cfg.OIDCClientID, secret: cfg.OIDCClientSecret,
			admin: adminBase(cfg.OIDCIssuer)}
	}
	if cfg.PublicSiteEnabled() && cfg.PublicOIDCClientSecret != "" {
		admin := cfg.PublicOIDCAdminURL
		if admin == "" {
			admin = adminBase(cfg.PublicOIDCIssuer)
		}
		d.public = &realm{http: c, issuer: cfg.PublicOIDCIssuer, clientID: cfg.PublicOIDCClientID, secret: cfg.PublicOIDCClientSecret,
			admin: strings.TrimRight(admin, "/")}
	}
	return d
}

// adminBase turns https://kc/realms/strigo into https://kc/admin/realms/strigo.
func adminBase(issuer string) string {
	issuer = strings.TrimRight(issuer, "/")
	i := strings.LastIndex(issuer, "/realms/")
	if i < 0 {
		return issuer
	}
	return issuer[:i] + "/admin" + issuer[i:]
}

type realm struct {
	http                            *http.Client
	issuer, clientID, secret, admin string

	mu      sync.Mutex
	token   string // of the service account
	expires time.Time
	works   *bool // nil: not tried yet
}

func (r *realm) serviceToken(ctx context.Context) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.token != "" && time.Until(r.expires) > 30*time.Second {
		return r.token, nil
	}
	form := url.Values{"grant_type": {"client_credentials"}, "client_id": {r.clientID}, "client_secret": {r.secret}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(r.issuer, "/")+"/protocol/openid-connect/token",
		strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	body := struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}{ExpiresIn: 60}
	if err := doJSON(r.http, req, &body); err != nil {
		return "", err
	}
	if body.AccessToken == "" {
		return "", errors.New("no access token in the answer")
	}
	r.token, r.expires = body.AccessToken, time.Now().Add(time.Duration(body.ExpiresIn)*time.Second)
	return r.token, nil
}

type realmUser struct {
	Username  string `json:"username"`
	Email     string `json:"email"`
	FirstName string `json:"firstName"`
	LastName  string `json:"lastName"`
}

// search returns the realm's users matching text; ok is false if that didn't work.
func (r *realm) search(ctx context.Context, text string, limit int) (users []realmUser, ok bool) {
	if r == nil {
		return nil, false
	}
	token, err := r.serviceToken(ctx)
	if err == nil {
		q := url.Values{"search": {text}, "max": {strconv.Itoa(limit)}, "briefRepresentation": {"true"}, "enabled": {"true"}}
		err = getJSON(ctx, r.http, r.admin+"/users?"+q.Encode(), token, &users)
	}
	if errors.Is(err, context.Canceled) {
		return nil, false // the browser went on typing; says nothing about the realm
	}
	if err != nil {
		slog.Warn("searching the Keycloak realm (the client's service account needs the realm-management role view-users)",
			"issuer", r.issuer, "error", err)
	}
	works := err == nil
	r.mu.Lock()
	r.works = &works
	r.mu.Unlock()
	return users, works
}

// Search finds people by name, username or e-mail address; with extern also
// people from the internet.
func (d *Directory) Search(ctx context.Context, q store.Q, text string, limit int, extern bool) ([]Person, error) {
	text = strings.TrimSpace(text)
	if len([]rune(text)) < 2 {
		return nil, nil
	}
	var people []Person
	seen := map[string]bool{}
	add := func(p Person) {
		if key := strings.ToLower(p.Who); p.Who != "" && !seen[key] {
			seen[key] = true
			people = append(people, p)
		}
	}
	found, _ := d.internal.search(ctx, text, limit)
	for _, u := range found {
		add(Person{Username: u.Username, Email: u.Email, Name: strings.TrimSpace(u.FirstName + " " + u.LastName), Source: "realm", Who: u.Username})
	}
	if extern {
		found, _ := d.public.search(ctx, text, limit)
		for _, u := range found {
			if u.Email != "" {
				add(Person{Username: u.Email, Email: u.Email, Name: strings.TrimSpace(u.FirstName + " " + u.LastName), Source: store.AuthExtern,
					Who: sharing.Address(true, u.Email)})
			}
		}
	}
	accounts, err := store.SearchUsers(q, text, limit)
	if err != nil {
		return nil, err
	}
	for _, u := range accounts {
		if !u.IsExtern() || extern {
			add(Person{Username: u.Username, Email: string(u.Email), Source: u.AuthSource, Who: sharing.Address(u.IsExtern(), u.Username)})
		}
	}
	return people[:min(limit, len(people))], nil
}

// RealmSearchFails reports whether realm search is configured but doesn't work. It
// is tried once if that's still unknown.
func (d *Directory) RealmSearchFails(ctx context.Context) bool {
	if d.internal == nil {
		return false
	}
	d.internal.mu.Lock()
	works := d.internal.works
	d.internal.mu.Unlock()
	if works != nil {
		return !*works
	}
	_, ok := d.internal.search(ctx, "a", 1)
	return !ok
}
