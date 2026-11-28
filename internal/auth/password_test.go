package auth

// A migrated account has to be able to log in with the password it already
// knows. These cases mirror the exact strings the C server writes.

import (
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"

	"golang.org/x/crypto/pbkdf2"
)

func mustPBKDF2(t *testing.T, pw string, iter int, salt []byte) string {
	t.Helper()
	key := pbkdf2.Key([]byte(pw), salt, iter, 32, sha256.New)
	return "PBKDF2SHA256$" + itoa(iter) + "$" + hex.EncodeToString(salt) + "$" + hex.EncodeToString(key)
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return string(b)
}

func TestCheckOfficialPBKDF2(t *testing.T) {
	salt := []byte("0123456789abcdef0123456789abcdef")
	hash := mustPBKDF2(t, "s3cret-pass", 1000, salt)
	if err := CheckPassword(hash, "s3cret-pass"); err != nil {
		t.Fatalf("official pbkdf2 hash rejected: %v", err)
	}
	if err := CheckPassword(hash, "wrong"); err != ErrBadPassword {
		t.Fatalf("wrong password accepted: %v", err)
	}
	// PBKDF2 is already strong: no upgrade on login
	if len(hash) > 0 {
		if newHash, err := CheckAndUpgrade(hash, "s3cret-pass"); err != nil || newHash != "" {
			t.Fatalf("pbkdf2 should not be rewritten: %q %v", newHash, err)
		}
	}
}

func TestCheckLegacyOfficialHashes(t *testing.T) {
	pw := "oldpass"

	sum := sha1.Sum([]byte(pw))
	sha1Hex := hex.EncodeToString(sum[:])
	if err := CheckPassword(sha1Hex, pw); err != nil {
		t.Fatalf("sha1 legacy hash rejected: %v", err)
	}

	h := sha256.New()
	h.Write([]byte(pw))
	h.Write(legacySalt)
	sha256Hex := hex.EncodeToString(h.Sum(nil))
	if err := CheckPassword(sha256Hex, pw); err != nil {
		t.Fatalf("salted-sha256 legacy hash rejected: %v", err)
	}

	// both must be upgraded to bcrypt on the next successful login
	for _, legacy := range []string{sha1Hex, sha256Hex} {
		newHash, err := CheckAndUpgrade(legacy, pw)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(newHash, "$2") {
			t.Fatalf("legacy hash not upgraded to bcrypt: %q", newHash)
		}
		if err := CheckPassword(newHash, pw); err != nil {
			t.Fatalf("upgraded hash does not verify: %v", err)
		}
	}
}

func TestCheckBcryptAndJunk(t *testing.T) {
	h, err := HashPassword("bcrypt-pass")
	if err != nil {
		t.Fatal(err)
	}
	if err := CheckPassword(h, "bcrypt-pass"); err != nil {
		t.Fatalf("bcrypt rejected: %v", err)
	}
	if err := CheckPassword(h, "nope"); err != ErrBadPassword {
		t.Fatalf("wrong bcrypt password accepted")
	}
	// "!" is the official unusable marker; nothing may match it
	if err := CheckPassword("!", ""); err != ErrBadPassword {
		t.Fatalf("unusable password accepted")
	}
	if err := CheckPassword("not-a-hash", "not-a-hash"); err != ErrBadPassword {
		t.Fatalf("garbage hash accepted")
	}
}

func TestOfficialHashUsable(t *testing.T) {
	usable := []string{
		"PBKDF2SHA256$1000$" + strings.Repeat("ab", 32) + "$" + strings.Repeat("cd", 32),
		strings.Repeat("a1", 20),
		strings.Repeat("b2", 32),
	}
	for _, h := range usable {
		if !OfficialHashUsable(h) {
			t.Fatalf("should be usable: %s", h)
		}
	}
	if OfficialHashUsable("!") || OfficialHashUsable("") {
		t.Fatal("unusable marker reported as usable")
	}
}
