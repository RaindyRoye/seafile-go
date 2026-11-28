package auth

import (
	"crypto/sha256"
	"encoding/hex"
	"testing"

	"golang.org/x/crypto/bcrypt"
)

const djangoPBKDF2 = "pbkdf2_sha256$1200$s4lts4lt$71ESBMvxsYPdKePHZPp2BYEod8hsD58RZE+TX7miWqw="

func TestDjangoPBKDF2(t *testing.T) {
	if !VerifyDjangoPassword(djangoPBKDF2, "LinkPass1") {
		t.Fatal("correct password rejected")
	}
	if VerifyDjangoPassword(djangoPBKDF2, "wrong") {
		t.Fatal("wrong password accepted")
	}
	if !DjangoHashSupported(djangoPBKDF2) {
		t.Fatal("pbkdf2 should be supported")
	}
}

func TestDjangoBcryptSHA256(t *testing.T) {
	sum := sha256.Sum256([]byte("LinkPass2"))
	h, err := bcrypt.GenerateFromPassword([]byte(hex.EncodeToString(sum[:])), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	encoded := "bcrypt_sha256$$" + string(h)
	if !VerifyDjangoPassword(encoded, "LinkPass2") {
		t.Fatal("correct password rejected")
	}
	if VerifyDjangoPassword(encoded, "wrong") {
		t.Fatal("wrong password accepted")
	}
}

func TestUnknownDjangoHashIsRefused(t *testing.T) {
	if VerifyDjangoPassword("argon2$whatever", "x") {
		t.Fatal("unknown algorithm must not verify")
	}
	if DjangoHashSupported("argon2$whatever") {
		t.Fatal("unknown algorithm should be reported unsupported")
	}
	if !DjangoHashSupported("") {
		t.Fatal("open links must be supported")
	}
}
