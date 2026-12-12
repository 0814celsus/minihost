package crypt

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"
)

// Values written by the Python control plane (cryptography, argon2-cffi, itsdangerous).
type golden struct {
	SecretKey    string         `json:"secret_key"`
	FernetPlain  string         `json:"fernet_plain"`
	Fernet       string         `json:"fernet"`
	Password     string         `json:"password"`
	PasswordHash string         `json:"password_hash"`
	Session      map[string]any `json:"session"`
	Cookie       string         `json:"cookie"`
	SignedAt     int64          `json:"signed_at"`
}

func load(t *testing.T) golden {
	t.Helper()
	raw, err := os.ReadFile("../../testdata/credentials.json")
	if err != nil {
		t.Fatal(err)
	}
	var g golden
	if err := json.Unmarshal(raw, &g); err != nil {
		t.Fatal(err)
	}
	return g
}

func TestReadsPythonValues(t *testing.T) {
	g := load(t)
	if got, err := NewBox(g.SecretKey).Decrypt(g.Fernet); err != nil || got != g.FernetPlain {
		t.Errorf("Decrypt = %q, %v", got, err)
	}
	if !VerifyPassword(g.PasswordHash, g.Password) || VerifyPassword(g.PasswordHash, "wrong horse") {
		t.Error("VerifyPassword disagrees with argon2-cffi")
	}
	at := time.Unix(g.SignedAt, 0)
	value, ok := NewSigner(g.SecretKey).Unsign(g.Cookie, time.Hour, at.Add(time.Minute))
	if !ok {
		t.Fatal("Python session cookie rejected")
	}
	raw, _ := base64.StdEncoding.DecodeString(value)
	var sess map[string]any
	if err := json.Unmarshal(raw, &sess); err != nil || !reflect.DeepEqual(sess, g.Session) {
		t.Errorf("session = %v, %v", sess, err)
	}
	if got := NewSigner(g.SecretKey).Sign(value, at); got != g.Cookie {
		t.Errorf("Sign = %q, Python wrote %q", got, g.Cookie)
	}
}

func TestBox(t *testing.T) {
	b := NewBox("k")
	for _, s := range []string{"", "x", strings.Repeat("a", 15), strings.Repeat("a", 16), strings.Repeat("ü", 500)} {
		if got, err := b.Decrypt(b.Encrypt(s)); err != nil || got != s {
			t.Errorf("round trip of %d bytes: %v", len(s), err)
		}
	}
	tok := b.Encrypt("secret")
	if _, err := NewBox("other").Decrypt(tok); err == nil {
		t.Error("decrypted with the wrong key")
	}
	raw, _ := base64.URLEncoding.DecodeString(tok)
	raw[20] ^= 1
	if _, err := b.Decrypt(base64.URLEncoding.EncodeToString(raw)); err == nil {
		t.Error("accepted a modified token")
	}
	for _, bad := range []string{"", "zz", "gAAAAA=="} {
		if _, err := b.Decrypt(bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestSigner(t *testing.T) {
	s, now := NewSigner("k"), time.Unix(1_800_000_000, 0)
	signed := s.Sign("value", now)
	if v, ok := s.Unsign(signed, time.Hour, now.Add(time.Hour)); !ok || v != "value" {
		t.Error("valid signature rejected")
	}
	if _, ok := s.Unsign(signed, time.Hour, now.Add(time.Hour+time.Second)); ok {
		t.Error("expired signature accepted")
	}
	if _, ok := s.Unsign(signed, time.Hour, now.Add(-time.Second)); ok {
		t.Error("signature from the future accepted")
	}
	if _, ok := s.Unsign("x"+signed, time.Hour, now); ok {
		t.Error("modified value accepted")
	}
	if _, ok := NewSigner("other").Unsign(signed, time.Hour, now); ok {
		t.Error("wrong key accepted")
	}
	for _, bad := range []string{"", ".", "..", "null", "a.b.c"} {
		if _, ok := s.Unsign(bad, time.Hour, now); ok {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestPasswords(t *testing.T) {
	h, err := HashPassword("correct horse")
	if err != nil || !VerifyPassword(h, "correct horse") || VerifyPassword(h, "wrong horse") {
		t.Errorf("hash/verify: %v", err)
	}
	if _, err := HashPassword("short"); err == nil {
		t.Error("short password accepted")
	}
	if VerifyPassword("not-a-hash", "x") || VerifyPassword("", "") {
		t.Error("verified against garbage")
	}
}
