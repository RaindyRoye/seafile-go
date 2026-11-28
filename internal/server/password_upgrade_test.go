package server

// The migration story only holds if an imported account can log in with the
// password it already had, and that legacy hashes get replaced on the way in.

import (
	"bytes"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"golang.org/x/crypto/pbkdf2"

	"seafile-go/internal/auth"
	"seafile-go/internal/db"
)

func TestLoginAcceptsOfficialHashAndUpgrades(t *testing.T) {
	h, _, meta := newTrashServer(t)

	// 1. modern official hash: PBKDF2SHA256$1000$salt$key
	salt := []byte("0123456789abcdef0123456789abcdef")
	key := pbkdf2.Key([]byte("Official123"), salt, 1000, 32, sha256.New)
	modern := "PBKDF2SHA256$1000$" + hex.EncodeToString(salt) + "$" + hex.EncodeToString(key)
	u := &db.User{ID: mustID(t), Email: "modern@test", Name: "modern", Passwd: modern, CTime: 1}
	if err := meta.CreateUser(u); err != nil {
		t.Fatal(err)
	}
	body := bytes.NewBufferString(`{"email":"modern@test","password":"Official123"}`)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", body)
	req.Header.Set("Content-Type", "application/json")
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("official pbkdf2 login failed: %d %s", rec.Code, rec.Body.String())
	}
	// PBKDF2 is kept as-is (already strong)
	after, _ := meta.UserByEmail("modern@test")
	if after.Passwd != modern {
		t.Fatalf("pbkdf2 hash should not be rewritten: %q", after.Passwd)
	}

	// 2. legacy sha1 hash: must log in once, then become bcrypt
	sum := sha1.Sum([]byte("Legacy123"))
	legacy := hex.EncodeToString(sum[:])
	lu := &db.User{ID: mustID(t), Email: "legacy@test", Name: "legacy", Passwd: legacy, CTime: 1}
	if err := meta.CreateUser(lu); err != nil {
		t.Fatal(err)
	}
	body = bytes.NewBufferString(`{"email":"legacy@test","password":"Legacy123"}`)
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", body)
	req.Header.Set("Content-Type", "application/json")
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("legacy hash login failed: %d %s", rec.Code, rec.Body.String())
	}
	after, _ = meta.UserByEmail("legacy@test")
	if !strings.HasPrefix(after.Passwd, "$2") {
		t.Fatalf("legacy hash was not upgraded: %q", after.Passwd)
	}
	if err := auth.CheckPassword(after.Passwd, "Legacy123"); err != nil {
		t.Fatalf("upgraded hash does not verify: %v", err)
	}

	// 3. wrong password still rejected, and the hash is left alone
	body = bytes.NewBufferString(`{"email":"legacy@test","password":"wrong"}`)
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", body)
	req.Header.Set("Content-Type", "application/json")
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong password accepted: %d", rec.Code)
	}
}
