package auth

// Password hashes written by the official server must keep working: a migrated
// deployment where everybody has to reset their password is not a migration.
//
// The official C code (common/user-mgr.c) stores user passwords as:
//
//	PBKDF2SHA256$<iterations>$<salt hex, 64 chars>$<hash hex, 64 chars>
//	  PBKDF2-HMAC-SHA256, 32-byte salt, 32-byte key
//
// and keeps two older forms for accounts that never logged in since an upgrade:
//
//	40 hex chars  = SHA1(password)
//	64 hex chars  = SHA256(password + fixed salt db9145c306c7cc26)
//
// The two legacy forms are verified here and replaced with bcrypt on the next
// successful login, which is also what the C server does ("need_upgrade").

import (
	"crypto/sha1"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"strconv"
	"strings"

	"golang.org/x/crypto/bcrypt"
	"golang.org/x/crypto/pbkdf2"
)

// legacySalt is the fixed 8-byte salt of the early SHA256 scheme.
var legacySalt = []byte{0xdb, 0x91, 0x45, 0xc3, 0x06, 0xc7, 0xcc, 0x26}

// officialPBKDF2Prefix marks the modern official hash format.
const officialPBKDF2Prefix = "PBKDF2SHA256$"

// CheckPassword verifies a password against any hash this server understands:
// bcrypt (its own) plus the three official shapes.
func CheckPassword(hash, pw string) error {
	if strings.HasPrefix(hash, "$2") {
		if err := bcrypt.CompareHashAndPassword([]byte(hash), []byte(pw)); err != nil {
			return ErrBadPassword
		}
		return nil
	}
	if ok := checkOfficial(hash, pw); ok {
		return nil
	}
	return ErrBadPassword
}

// CheckAndUpgrade verifies a password and, when the stored hash is one of the
// legacy official forms, returns a bcrypt replacement to persist. An empty
// newHash means "nothing to do".
func CheckAndUpgrade(hash, pw string) (newHash string, err error) {
	if err := CheckPassword(hash, pw); err != nil {
		return "", err
	}
	if !legacyHash(hash) {
		return "", nil
	}
	h, err := bcrypt.GenerateFromPassword([]byte(pw), bcrypt.DefaultCost)
	if err != nil {
		return "", nil // verification succeeded; an upgrade failure is not a login failure
	}
	return string(h), nil
}

// legacyHash reports whether the stored hash is a pre-PBKDF2 official form.
func legacyHash(hash string) bool {
	if len(hash) != 40 && len(hash) != 64 {
		return false
	}
	_, err := hex.DecodeString(hash)
	return err == nil
}

func checkOfficial(hash, pw string) bool {
	hash = strings.TrimSpace(hash)
	if hash == "" || hash == "!" {
		return false
	}
	if strings.HasPrefix(hash, officialPBKDF2Prefix) {
		return checkPBKDF2SHA256(hash, pw)
	}
	if legacyHash(hash) {
		return checkLegacyHex(hash, pw)
	}
	return false
}

func checkPBKDF2SHA256(hash, pw string) bool {
	parts := strings.Split(hash, "$")
	if len(parts) != 4 {
		return false
	}
	iter, err := strconv.Atoi(parts[1])
	if err != nil || iter <= 0 || iter > 10_000_000 {
		return false
	}
	salt, err := hex.DecodeString(parts[2])
	if err != nil || len(salt) == 0 {
		return false
	}
	want, err := hex.DecodeString(parts[3])
	if err != nil || len(want) == 0 {
		return false
	}
	got := pbkdf2.Key([]byte(pw), salt, iter, len(want), sha256.New)
	return subtle.ConstantTimeCompare(got, want) == 1
}

func checkLegacyHex(hash, pw string) bool {
	switch len(hash) {
	case 40: // SHA1(password)
		sum := sha1.Sum([]byte(pw))
		return subtle.ConstantTimeCompare([]byte(hex.EncodeToString(sum[:])), []byte(hash)) == 1
	case 64: // SHA256(password + fixed salt)
		h := sha256.New()
		h.Write([]byte(pw))
		h.Write(legacySalt)
		return subtle.ConstantTimeCompare([]byte(hex.EncodeToString(h.Sum(nil))), []byte(hash)) == 1
	}
	return false
}

// OfficialHashUsable reports whether a hash copied from an official database
// can be verified here (used by the importer to decide what to warn about).
func OfficialHashUsable(hash string) bool {
	if hash == "" || hash == "!" {
		return false
	}
	if strings.HasPrefix(hash, "$2") || strings.HasPrefix(hash, officialPBKDF2Prefix) {
		return true
	}
	return legacyHash(hash)
}
