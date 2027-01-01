// Package security holds password hashing, session tokens and API keys. Port of app/security.py: hashes, tokens and keys
// made by either server work on the other.
package security

import (
	"crypto/hmac"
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

// Session is what a session token says: whose it is, and a mark of the password it was made with.
type Session struct {
	UserID int64
	mark   string
}

// passwordMark names a password without saying anything about it: a keyed hash of the bcrypt hash.
func passwordMark(secret, passwordHash string) string {
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte("session-password:" + passwordHash))
	return hex.EncodeToString(m.Sum(nil))[:32]
}

// Current is false once the account has another password than the one the session was made with. Sessions from before
// 2027-01-02 carry no mark; they run out within 7 days.
func (s Session) Current(secret, passwordHash string) bool {
	return s.mark == "" || hmac.Equal([]byte(s.mark), []byte(passwordMark(secret, passwordHash)))
}

// NewSessionToken signs a session that ends after 7 days, or as soon as the account gets another password.
func NewSessionToken(secret string, userID int64, passwordHash string, now time.Time) (string, error) {
	return jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"sub": strconv.FormatInt(userID, 10), "exp": now.Add(SessionDays * 24 * time.Hour).Unix(),
		"pwd": passwordMark(secret, passwordHash),
	}).SignedString([]byte(secret))
}

// ParseSessionToken reads a valid, unexpired session. The caller still checks Current.
func ParseSessionToken(secret, token string) (Session, bool) {
	var c struct {
		jwt.RegisteredClaims
		Mark string `json:"pwd"`
	}
	_, err := jwt.ParseWithClaims(token, &c, func(*jwt.Token) (any, error) { return []byte(secret), nil },
		jwt.WithValidMethods([]string{"HS256"}), jwt.WithExpirationRequired())
	if err != nil {
		return Session{}, false
	}
	id, err := strconv.ParseInt(c.Subject, 10, 64)
	return Session{id, c.Mark}, err == nil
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
