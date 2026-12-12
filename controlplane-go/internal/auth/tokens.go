package auth

import (
	"strings"
	"time"

	"minihost/internal/crypt"
	"minihost/internal/store"
)

const tokenPrefix = "plt_"

// CreateToken creates a personal API token for scripts and Claude Code
// (`Authorization: Bearer plt_...`). The returned token is never stored.
// days 0 means it doesn't expire.
func CreateToken(q store.Q, userID int64, name string, days int) (string, error) {
	plain := tokenPrefix + crypt.RandomToken(32)
	if name = truncate(strings.TrimSpace(name), 64); name == "" {
		name = "token"
	}
	t := &store.APIToken{UserID: userID, Name: name, TokenHash: crypt.SHA256Hex(plain), Prefix: plain[:10]}
	if days > 0 {
		t.ExpiresAt = store.Time{Time: store.Now().Add(time.Duration(days) * 24 * time.Hour)}
	}
	return plain, store.InsertAPIToken(q, t)
}

// UserForToken returns the owner of a valid API token, nil for any other.
func UserForToken(q store.Q, plain string) (*store.User, error) {
	t, err := store.APITokenByHash(q, crypt.SHA256Hex(plain))
	if err != nil || t == nil || !t.ExpiresAt.IsZero() && t.ExpiresAt.Before(store.Now().Time) {
		return nil, err
	}
	if err := store.TouchAPIToken(q, t.ID); err != nil {
		return nil, err
	}
	return store.UserByID(q, t.UserID)
}

func truncate(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}
