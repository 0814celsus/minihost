// Package oidctest is a small OIDC provider for tests: it checks what a client
// sends and signs real ID tokens.
package oidctest

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

// Person is who logs in at the provider next.
type Person struct {
	Sub, Username, Email string
	Verified             bool
	Roles, Groups        []string
}

// Realm is a Keycloak realm with one client.
type Realm struct {
	Issuer, Admin    string
	ClientID, Secret string

	mu      sync.Mutex
	set     Settings
	codes   map[string]login
	calls   []url.Values // form of each request to the token endpoint
	refresh int          // refresh tokens handed out
}

// Settings is what a test can change at any time with Realm.Set.
type Settings struct {
	Person    Person
	ExpiresIn int
	NoRefresh bool // don't hand out refresh tokens at login
	KeepToken bool // a refresh answers without a new refresh token
	// Refuse and Down make the token endpoint refuse refresh tokens, or fail.
	Refuse, Down bool
	Delay        time.Duration // of the token endpoint
	Nonce        string        // put this in ID tokens instead of the right one
	Audience     string        // same
	IDExpired    time.Duration // how long ago the ID token expired
	Users        []map[string]any
	NoSearch     bool // the service account may not search the realm
}

type login struct {
	nonce, challenge, redirect string
	person                     Person
}

var key = sync.OnceValue(func() *rsa.PrivateKey {
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err)
	}
	return k
})

// New starts a provider with the realm "test".
func New(t *testing.T, clientID string) *Realm {
	r := &Realm{ClientID: clientID, Secret: "s3cret-" + clientID, codes: map[string]login{}}
	r.set = Settings{Person: Person{Sub: "u-1", Username: "alice", Email: "alice@example.com"}, ExpiresIn: 300}
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	r.Issuer, r.Admin = srv.URL+"/realms/test", srv.URL+"/admin/realms/test"
	mux.HandleFunc("GET /realms/test/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		answer(w, 200, map[string]any{"issuer": r.Issuer, "authorization_endpoint": r.Issuer + "/auth", "token_endpoint": r.Issuer + "/protocol/openid-connect/token",
			"jwks_uri": r.Issuer + "/certs", "end_session_endpoint": r.Issuer + "/logout", "id_token_signing_alg_values_supported": []string{"RS256"}})
	})
	mux.HandleFunc("GET /realms/test/certs", func(w http.ResponseWriter, _ *http.Request) {
		pub := key().PublicKey
		answer(w, 200, map[string]any{"keys": []any{map[string]any{"kty": "RSA", "alg": "RS256", "use": "sig", "kid": "k1",
			"n": b64(pub.N.Bytes()), "e": b64(big.NewInt(int64(pub.E)).Bytes())}}})
	})
	mux.HandleFunc("GET /realms/test/auth", r.authorize)
	mux.HandleFunc("POST /realms/test/protocol/openid-connect/token", r.token)
	mux.HandleFunc("GET /admin/realms/test/users", r.users)
	return r
}

// Set changes the settings.
func (r *Realm) Set(fn func(*Settings)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	fn(&r.set)
}

// Refreshes returns the refresh tokens that were sent so far.
func (r *Realm) Refreshes() (tokens []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, f := range r.calls {
		if f.Get("grant_type") == "refresh_token" {
			tokens = append(tokens, f.Get("refresh_token"))
		}
	}
	return tokens
}

// LogIn does what a browser and the person in front of it do at the provider:
// follow authURL and come back to the returned URL.
func (r *Realm) LogIn(t *testing.T, authURL string) string {
	t.Helper()
	c := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := c.Get(authURL)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusFound {
		t.Fatalf("the provider answered %s to %s", res.Status, authURL)
	}
	return res.Header.Get("Location")
}

func (r *Realm) authorize(w http.ResponseWriter, req *http.Request) {
	r.mu.Lock()
	defer r.mu.Unlock()
	q := req.URL.Query()
	if q.Get("client_id") != r.ClientID || q.Get("response_type") != "code" || q.Get("code_challenge_method") != "S256" ||
		q.Get("state") == "" || !strings.Contains(q.Get("scope"), "openid") {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	code := fmt.Sprintf("code-%d", len(r.codes)+1)
	r.codes[code] = login{q.Get("nonce"), q.Get("code_challenge"), q.Get("redirect_uri"), r.set.Person}
	back := url.Values{"code": {code}, "state": {q.Get("state")}}
	http.Redirect(w, req, q.Get("redirect_uri")+"?"+back.Encode(), http.StatusFound)
}

func (r *Realm) token(w http.ResponseWriter, req *http.Request) {
	_ = req.ParseForm()
	f := req.PostForm
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, f)
	time.Sleep(r.set.Delay)
	refuse := func(code, description string) {
		answer(w, 400, map[string]any{"error": code, "error_description": description})
	}
	if r.set.Down {
		http.Error(w, "down", http.StatusBadGateway)
		return
	}
	if f.Get("client_id") != r.ClientID || f.Get("client_secret") != r.Secret {
		refuse("unauthorized_client", "Invalid client credentials")
		return
	}
	now := time.Now()
	out := map[string]any{"expires_in": r.set.ExpiresIn, "token_type": "Bearer"}
	person := r.set.Person
	switch f.Get("grant_type") {
	case "client_credentials":
	case "authorization_code":
		l, ok := r.codes[f.Get("code")]
		delete(r.codes, f.Get("code"))
		sum := sha256.Sum256([]byte(f.Get("code_verifier")))
		if !ok || l.redirect != f.Get("redirect_uri") || l.challenge != b64(sum[:]) {
			refuse("invalid_grant", "Code not valid")
			return
		}
		person = l.person
		claims := map[string]any{"iss": r.Issuer, "aud": r.ClientID, "sub": person.Sub, "iat": now.Unix(), "exp": now.Add(5 * time.Minute).Unix(),
			"nonce": l.nonce, "preferred_username": person.Username, "email": person.Email, "email_verified": person.Verified, "groups": person.Groups}
		if r.set.Nonce != "" {
			claims["nonce"] = r.set.Nonce
		}
		if r.set.Audience != "" {
			claims["aud"] = r.set.Audience
		}
		if r.set.IDExpired != 0 {
			claims["exp"] = now.Add(-r.set.IDExpired).Unix()
		}
		out["id_token"] = Sign(claims)
	case "refresh_token":
		if r.set.Refuse {
			refuse("invalid_grant", "Session not active")
			return
		}
	default:
		refuse("unsupported_grant_type", "")
		return
	}
	login := f.Get("grant_type") == "authorization_code"
	if login && !r.set.NoRefresh || !login && !r.set.KeepToken {
		r.refresh++
		out["refresh_token"] = fmt.Sprintf("refresh-%d", r.refresh)
	}
	out["access_token"] = Sign(map[string]any{"sub": person.Sub, "preferred_username": person.Username, "n": len(r.calls),
		"realm_access": map[string]any{"roles": person.Roles}})
	answer(w, 200, out)
}

func (r *Realm) users(w http.ResponseWriter, req *http.Request) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.set.NoSearch || !strings.HasPrefix(req.Header.Get("Authorization"), "Bearer ") {
		answer(w, 403, map[string]any{"error": "unknown_error"})
		return
	}
	found := []map[string]any{}
	for _, u := range r.set.Users {
		if strings.Contains(strings.ToLower(fmt.Sprint(u)), strings.ToLower(req.URL.Query().Get("search"))) {
			found = append(found, u)
		}
	}
	answer(w, 200, found)
}

// Sign makes an RS256 JWT.
func Sign(claims map[string]any) string {
	body, err := json.Marshal(claims)
	if err != nil {
		panic(err)
	}
	signed := b64([]byte(`{"alg":"RS256","kid":"k1"}`)) + "." + b64(body)
	sum := sha256.Sum256([]byte(signed))
	sig, err := rsa.SignPKCS1v15(nil, key(), crypto.SHA256, sum[:])
	if err != nil {
		panic(err)
	}
	return signed + "." + b64(sig)
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

func answer(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
