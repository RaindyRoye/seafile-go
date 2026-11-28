package auth

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode"

	"golang.org/x/crypto/bcrypt"
)

// Errors returned by the auth helpers.
var (
	ErrBadPassword = errors.New("invalid password")
	ErrBadEmail    = errors.New("invalid email address")
	ErrWeak        = errors.New("password too weak")
)

// HashPassword returns a bcrypt hash for storage.
func HashPassword(pw string) (string, error) {
	b, err := bcrypt.GenerateFromPassword([]byte(pw), bcrypt.DefaultCost)
	return string(b), err
}

// CheckPassword verifies a password against a stored hash.
func CheckPassword(hash, pw string) error {
	if err := bcrypt.CompareHashAndPassword([]byte(hash), []byte(pw)); err != nil {
		return ErrBadPassword
	}
	return nil
}

// ValidatePassword enforces a minimal policy: >= 8 chars, at least one
// letter and one digit. Deliberately permissive — this is not a public
// internet service, and hard policies annoy the people who run it.
func ValidatePassword(pw string) error {
	if len(pw) < 8 {
		return fmt.Errorf("%w: at least 8 characters", ErrWeak)
	}
	var letter, digit bool
	for _, r := range pw {
		if unicode.IsLetter(r) {
			letter = true
		}
		if unicode.IsDigit(r) {
			digit = true
		}
	}
	if !letter || !digit {
		return fmt.Errorf("%w: must contain a letter and a digit", ErrWeak)
	}
	return nil
}

// ValidateEmail is a light format check: one "@", non-empty local part and a
// domain without spaces. Deliverability is not verified, and internal domains
// such as admin@local are allowed on purpose.
func ValidateEmail(e string) error {
	e = strings.TrimSpace(e)
	if strings.ContainsAny(e, " \t\r\n") {
		return ErrBadEmail
	}
	at := strings.LastIndex(e, "@")
	if at <= 0 || at == len(e)-1 || strings.Contains(e[at+1:], "@") {
		return ErrBadEmail
	}
	return nil
}

// TokenTTL is the session lifetime.
const TokenTTL = 30 * 24 * time.Hour

// NewToken generates a random session token.
func NewToken() (string, error) {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// NewUUID returns a canonical 36-char UUIDv4, the id format Seafile uses for
// libraries.
func NewUUID() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	h := hex.EncodeToString(b)
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32], nil
}

// NewOID returns a 40-hex id, the format Seafile uses for users and objects.
func NewOID() (string, error) {
	b := make([]byte, 20)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// Limiter throttles failed logins per identifier (very small in-memory
// token bucket; enough to stop casual brute force).
type Limiter struct {
	mu       sync.Mutex
	fails    map[string]int
	lockTill map[string]time.Time
}

// NewLimiter builds a limiter.
func NewLimiter() *Limiter {
	return &Limiter{fails: map[string]int{}, lockTill: map[string]time.Time{}}
}

// Allowed reports whether the identifier may attempt a login now.
func (l *Limiter) Allowed(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if t, ok := l.lockTill[key]; ok && time.Now().Before(t) {
		return false
	}
	return true
}

// Fail records a failed attempt; after 8 failures the key is locked 15 min.
func (l *Limiter) Fail(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.fails[key]++
	if l.fails[key] >= 8 {
		l.lockTill[key] = time.Now().Add(15 * time.Minute)
		l.fails[key] = 0
	}
}

// Reset clears the counters after a successful login.
func (l *Limiter) Reset(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.fails, key)
	delete(l.lockTill, key)
}
