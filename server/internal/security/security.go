// Package security holds password hashing, session tokens and API keys. Port of app/security.py: hashes, tokens and keys
// made by either server work on the other.
package security

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"strconv"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"golang.org/x/crypto/bcrypt"
)

const (
	APIKeyPrefix = "pp_sk_"
	HookPrefix   = "pp_dh_"
	SessionDays  = 7
	DefaultCost  = 12 // Python's bcrypt.gensalt() default
)

// Cost is the bcrypt cost of new hashes. Only tests change it.
var Cost = DefaultCost

// passwordBytes keeps bcrypt's first 72 bytes: old hashes were made that way, and longer input is an error in Go.
func passwordBytes(p string) []byte {
	b := []byte(p)
	return b[:min(len(b), 72)]
}

// HashPassword returns a bcrypt hash of p.
func HashPassword(p string) (string, error) {
	h, err := bcrypt.GenerateFromPassword(passwordBytes(p), Cost)
	return string(h), err
}

// VerifyPassword reports whether p matches hash; an unreadable hash matches nothing.
func VerifyPassword(p, hash string) bool {
	return bcrypt.CompareHashAndPassword([]byte(hash), passwordBytes(p)) == nil
}

// NewSessionToken signs a 7-day session for a user id.
func NewSessionToken(secret string, userID int64, now time.Time) (string, error) {
	return jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"sub": strconv.FormatInt(userID, 10), "exp": now.Add(SessionDays * 24 * time.Hour).Unix(),
	}).SignedString([]byte(secret))
}

// ParseSessionToken returns the user id of a valid, unexpired session.
func ParseSessionToken(secret, token string) (int64, bool) {
	var c jwt.RegisteredClaims
	_, err := jwt.ParseWithClaims(token, &c, func(*jwt.Token) (any, error) { return []byte(secret), nil },
		jwt.WithValidMethods([]string{"HS256"}), jwt.WithExpirationRequired())
	if err != nil {
		return 0, false
	}
	id, err := strconv.ParseInt(c.Subject, 10, 64)
	return id, err == nil
}

// NewAPIKey returns a new key in plain text. Store only HashAPIKey of it.
func NewAPIKey() string { return newToken(APIKeyPrefix) }

// NewHookToken returns the token of a deploy hook. It is stored like an API key.
func NewHookToken() string { return newToken(HookPrefix) }

func newToken(prefix string) string {
	b := make([]byte, 32)
	rand.Read(b) // never fails (crypto/rand aborts the process instead)
	return prefix + hex.EncodeToString(b)
}

var hookToken = regexp.MustCompile("^" + HookPrefix + "[0-9a-f]{64}$")

// IsHookToken reports whether a text looks like a deploy hook's token.
func IsHookToken(s string) bool { return hookToken.MatchString(s) }

// HashAPIKey is the stored form of a key: hex SHA-256.
func HashAPIKey(raw string) string {
	h := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(h[:])
}

// DisplayPrefix is the part of a key that is safe to store and show.
func DisplayPrefix(raw string) string { return raw[:min(len(raw), len(APIKeyPrefix)+8)] }
