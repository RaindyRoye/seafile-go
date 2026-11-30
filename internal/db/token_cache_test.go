package db

import (
	"errors"
	"testing"
	"time"
)

func TestTokenCacheInvalidatesOnDelete(t *testing.T) {
	s, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	u := &User{ID: "u1", Email: "u1@example.com", Name: "U1", Passwd: "x", CTime: time.Now().Unix()}
	if err := s.CreateUser(u); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateToken("tok", u.ID, "test", 0); err != nil {
		t.Fatal(err)
	}
	got, err := s.TokenUser("tok")
	if err != nil || got.ID != u.ID {
		t.Fatalf("first lookup: %v %#v", err, got)
	}
	// Populate the cache, then revoke. A revoked token must not survive the
	// short cache window.
	if _, err := s.TokenUser("tok"); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteToken("tok"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.TokenUser("tok"); !errors.Is(err, ErrNoRows) {
		t.Fatalf("revoked token still accepted: %v", err)
	}
}

func TestExpiredTokenNeverCached(t *testing.T) {
	s, err := Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	u := &User{ID: "u2", Email: "u2@example.com", Name: "U2", Passwd: "x", CTime: time.Now().Unix()}
	if err := s.CreateUser(u); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateToken("old", u.ID, "test", time.Now().Add(-time.Minute).Unix()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.TokenUser("old"); !errors.Is(err, ErrNoRows) {
		t.Fatalf("expired token accepted: %v", err)
	}
	if _, err := s.TokenUser("old"); !errors.Is(err, ErrNoRows) {
		t.Fatalf("expired token accepted from cache: %v", err)
	}
}
