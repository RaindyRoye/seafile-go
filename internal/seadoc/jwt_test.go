package seadoc

import (
	"strings"
	"testing"
	"time"
)

func TestSignParse(t *testing.T) {
	key := []byte("k")
	tok := Sign(key, Claims{FileUUID: "abc", Permission: "rw", Username: "a@b"})
	c, err := Parse(key, tok)
	if err != nil || c.FileUUID != "abc" || c.Permission != "rw" || c.Username != "a@b" {
		t.Fatalf("round trip: %+v %v", c, err)
	}
	if _, err := Parse([]byte("other"), tok); err == nil {
		t.Fatal("wrong key accepted")
	}
	parts := strings.Split(tok, ".")
	if _, err := Parse(key, parts[0]+"."+parts[1]+"."+parts[2][:len(parts[2])-2]+"AA"); err == nil {
		t.Fatal("tampered signature accepted")
	}
	expired := Sign(key, Claims{FileUUID: "abc", Exp: time.Now().Add(-time.Minute).Unix()})
	if _, err := Parse(key, expired); err != ErrExpired {
		t.Fatalf("expired: %v", err)
	}
	if UUID36("00112233445566778899aabbccddeeff") != "00112233-4455-6677-8899-aabbccddeeff" {
		t.Fatal("uuid normalisation")
	}
}
