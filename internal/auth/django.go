package auth

// Django password hashes. Share-link passwords are stored by seahub with
// Django's own hashers (share_fileshare.password), not with the ccnet format
// used for accounts, so the importer carries the string across untouched and
// this file verifies it at runtime.

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"strconv"
	"strings"

	"golang.org/x/crypto/bcrypt"
	"golang.org/x/crypto/pbkdf2"
)

// VerifyDjangoPassword checks a Django-encoded password hash. Supported:
// pbkdf2_sha256 (Django's default) and bcrypt_sha256. Anything else is refused
// rather than guessed.
func randomHex(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func VerifyDjangoPassword(encoded, password string) bool {
	parts := strings.Split(encoded, "$")
	if len(parts) < 2 {
		return false
	}
	switch parts[0] {
	case "pbkdf2_sha256":
		// pbkdf2_sha256$<iter>$<salt>$<base64>
		if len(parts) != 4 {
			return false
		}
		iter, err := strconv.Atoi(parts[1])
		if err != nil || iter <= 0 {
			return false
		}
		want, err := base64.StdEncoding.DecodeString(parts[3])
		if err != nil || len(want) == 0 {
			return false
		}
		got := pbkdf2.Key([]byte(password), []byte(parts[2]), iter, len(want), sha256.New)
		return subtle.ConstantTimeCompare(got, want) == 1
	case "bcrypt_sha256":
		// bcrypt_sha256$<bcrypt-of-sha256-hex> (the salt field is empty)
		rest := strings.TrimPrefix(encoded, "bcrypt_sha256$")
		rest = strings.TrimPrefix(rest, "$")
		sum := sha256.Sum256([]byte(password))
		return bcrypt.CompareHashAndPassword([]byte(rest), []byte(hex.EncodeToString(sum[:]))) == nil
	default:
		return false
	}
}

// HashDjangoPassword builds a Django-compatible pbkdf2_sha256 hash, so links
// created here can still be read by a seahub that shares the database.
func HashDjangoPassword(password string) string {
	const iter = 260000
	salt := randomHex(12)
	dk := pbkdf2.Key([]byte(password), []byte(salt), iter, 32, sha256.New)
	return "pbkdf2_sha256$" + strconv.Itoa(iter) + "$" + salt + "$" + base64.StdEncoding.EncodeToString(dk)
}

// DjangoHashSupported reports whether this hash form can be verified here,
// so the importer can warn instead of silently creating a dead link.
func DjangoHashSupported(encoded string) bool {
	if encoded == "" {
		return true
	}
	switch strings.SplitN(encoded, "$", 2)[0] {
	case "pbkdf2_sha256", "bcrypt_sha256":
		return true
	}
	return false
}
