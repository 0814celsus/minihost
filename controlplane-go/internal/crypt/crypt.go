// Package crypt holds the cryptographic formats the platform stores or hands
// out: encrypted secrets, password hashes and signed cookies. All of them are
// byte-compatible with the earlier Python control plane, so a switch between
// the two keeps secrets, passwords and logins working.
package crypt

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1" //nolint:gosec // HMAC-SHA1 is the cookie format; HMAC doesn't need collision resistance
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"golang.org/x/crypto/argon2"
)

// ---- secrets at rest (Fernet) ------------------------------------------------

// Box encrypts secrets and git credentials stored in the database.
// Tokens are Fernet tokens: AES-128-CBC, authenticated with HMAC-SHA256.
type Box struct{ signKey, encKey []byte }

const fernetVersion = 0x80

var errToken = errors.New("can't decrypt: wrong PLATFORM_SECRET_KEY or damaged value")

// NewBox derives the encryption key from PLATFORM_SECRET_KEY.
func NewBox(secretKey string) *Box {
	key := sha256.Sum256([]byte("fernet:" + secretKey))
	return &Box{signKey: key[:16], encKey: key[16:]}
}

func (b *Box) mac(data []byte) []byte {
	h := hmac.New(sha256.New, b.signKey)
	h.Write(data)
	return h.Sum(nil)
}

// Encrypt returns a printable token for value.
func (b *Box) Encrypt(value string) string {
	block, err := aes.NewCipher(b.encKey)
	if err != nil {
		panic(err) // the key length is fixed
	}
	pad := aes.BlockSize - len(value)%aes.BlockSize
	plain := append([]byte(value), bytes.Repeat([]byte{byte(pad)}, pad)...)
	out := make([]byte, 1+8+aes.BlockSize+len(plain), 1+8+aes.BlockSize+len(plain)+sha256.Size)
	out[0] = fernetVersion
	binary.BigEndian.PutUint64(out[1:9], uint64(time.Now().Unix()))
	iv := out[9 : 9+aes.BlockSize]
	mustRand(iv)
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(out[9+aes.BlockSize:], plain)
	out = append(out, b.mac(out)...)
	return base64.URLEncoding.EncodeToString(out)
}

// Decrypt is the inverse of Encrypt.
func (b *Box) Decrypt(token string) (string, error) {
	raw, err := base64.URLEncoding.DecodeString(token)
	if err != nil || len(raw) < 1+8+aes.BlockSize+aes.BlockSize+sha256.Size || raw[0] != fernetVersion {
		return "", errToken
	}
	body, mac := raw[:len(raw)-sha256.Size], raw[len(raw)-sha256.Size:]
	if !hmac.Equal(mac, b.mac(body)) {
		return "", errToken
	}
	data := body[9+aes.BlockSize:]
	if len(data)%aes.BlockSize != 0 {
		return "", errToken
	}
	block, err := aes.NewCipher(b.encKey)
	if err != nil {
		return "", err
	}
	plain := make([]byte, len(data))
	cipher.NewCBCDecrypter(block, body[9:9+aes.BlockSize]).CryptBlocks(plain, data)
	pad := int(plain[len(plain)-1])
	if pad == 0 || pad > aes.BlockSize {
		return "", errToken
	}
	return string(plain[:len(plain)-pad]), nil
}

// ---- passwords (argon2id) ------------------------------------------------------

const MinPasswordLength = 8

// ErrPasswordTooShort is the only reason to refuse a password.
var ErrPasswordTooShort = fmt.Errorf("password must be at least %d characters", MinPasswordLength)

const (
	argonTime    = 3
	argonMemory  = 64 * 1024 // KiB
	argonThreads = 4
	argonKeyLen  = 32
)

// hashing limits how many hashes are computed at once: each takes 64 MB, and
// anyone who can open the login page can ask for one.
var hashing = make(chan struct{}, 4)

func argon(password, salt []byte, passes, memory uint32, threads uint8, length uint32) []byte {
	hashing <- struct{}{}
	defer func() { <-hashing }()
	return argon2.IDKey(password, salt, passes, memory, threads, length)
}

// HashPassword returns a PHC string ("$argon2id$v=19$...").
func HashPassword(password string) (string, error) {
	if len([]rune(password)) < MinPasswordLength {
		return "", ErrPasswordTooShort
	}
	salt := make([]byte, 16)
	mustRand(salt)
	key := argon([]byte(password), salt, argonTime, argonMemory, argonThreads, argonKeyLen)
	enc := base64.RawStdEncoding.EncodeToString
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s", argon2.Version, argonMemory, argonTime,
		argonThreads, enc(salt), enc(key)), nil
}

// VerifyPassword reports whether password matches the PHC string hash.
func VerifyPassword(hash, password string) bool {
	parts := strings.Split(hash, "$")
	if len(parts) != 6 || parts[1] != "argon2id" {
		return false
	}
	var version int
	var memory, passes uint32
	var threads uint8
	if _, err := fmt.Sscanf(parts[2], "v=%d", &version); err != nil || version != argon2.Version {
		return false
	}
	if _, err := fmt.Sscanf(parts[3], "m=%d,t=%d,p=%d", &memory, &passes, &threads); err != nil || passes == 0 || threads == 0 {
		return false
	}
	salt, err1 := base64.RawStdEncoding.DecodeString(parts[4])
	want, err2 := base64.RawStdEncoding.DecodeString(parts[5])
	if err1 != nil || err2 != nil || len(want) == 0 {
		return false
	}
	got := argon([]byte(password), salt, passes, memory, threads, uint32(len(want)))
	return subtle.ConstantTimeCompare(got, want) == 1
}

// DummyHash is verified against when a username doesn't exist, so the answer
// takes about as long as for a wrong password.
var DummyHash, _ = HashPassword("dummy-password-for-timing")

// ---- signed, timestamped values (cookies) ----------------------------------------

// Signer signs cookie values together with the time of signing, in the format
// of Python's itsdangerous.TimestampSigner: value.timestamp.signature
type Signer struct{ key []byte }

func NewSigner(secretKey string) *Signer {
	key := sha1.Sum([]byte("itsdangerous.Signer" + "signer" + secretKey))
	return &Signer{key: key[:]}
}

func (s *Signer) signature(value string) []byte {
	h := hmac.New(sha1.New, s.key)
	h.Write([]byte(value))
	return h.Sum(nil)
}

// Sign returns value with a timestamp and signature appended.
func (s *Signer) Sign(value string, now time.Time) string {
	var ts [8]byte
	binary.BigEndian.PutUint64(ts[:], uint64(now.Unix()))
	value += "." + base64.RawURLEncoding.EncodeToString(bytes.TrimLeft(ts[:], "\x00"))
	return value + "." + base64.RawURLEncoding.EncodeToString(s.signature(value))
}

// Unsign returns the value if the signature is right and at most maxAge old.
func (s *Signer) Unsign(signed string, maxAge time.Duration, now time.Time) (string, bool) {
	i := strings.LastIndexByte(signed, '.')
	if i < 0 {
		return "", false
	}
	body := signed[:i]
	sig, err := base64.RawURLEncoding.DecodeString(signed[i+1:])
	if err != nil || !hmac.Equal(sig, s.signature(body)) {
		return "", false
	}
	i = strings.LastIndexByte(body, '.')
	if i < 0 {
		return "", false
	}
	raw, err := base64.RawURLEncoding.DecodeString(body[i+1:])
	if err != nil || len(raw) > 8 {
		return "", false
	}
	var ts [8]byte
	copy(ts[8-len(raw):], raw)
	age := now.Unix() - int64(binary.BigEndian.Uint64(ts[:]))
	if age < 0 || age > int64(maxAge.Seconds()) {
		return "", false
	}
	return body[:i], true
}

// ---- random tokens ----------------------------------------------------------------

func mustRand(b []byte) {
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
}

// RandomToken returns n random bytes as URL-safe text.
func RandomToken(n int) string {
	b := make([]byte, n)
	mustRand(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

// RandomHex returns n random bytes as hex.
func RandomHex(n int) string {
	b := make([]byte, n)
	mustRand(b)
	return hex.EncodeToString(b)
}

// SHA256Hex is the hex SHA-256 of s, used to store API tokens.
func SHA256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// Equal compares two secrets in constant time.
func Equal(a, b string) bool { return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1 }
