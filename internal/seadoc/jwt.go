// Package seadoc bridges the SeaDoc collaboration server (sdoc-server) to this
// Seafile implementation.
//
// sdoc-server never touches the file tree directly: it asks seahub for a
// download/upload link and saves documents through the seadoc HTTP API, signing
// every call with an HS256 JWT whose "file_uuid" claim names the document. The
// token is shared out of band as SEADOC_PRIVATE_KEY / JWT_PRIVATE_KEY.
package seadoc

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// Claims is the JWT payload sdoc-server uses and expects.
type Claims struct {
	Permission   string `json:"permission"`
	FileUUID     string `json:"file_uuid"`
	Username     string `json:"username,omitempty"`
	TokenType    string `json:"token_type,omitempty"`
	DefaultTitle string `json:"default_title,omitempty"`
	Filename     string `json:"filename,omitempty"`
	Exp          int64  `json:"exp"`
}

var (
	ErrBadToken = errors.New("invalid seadoc token")
	ErrExpired  = errors.New("expired seadoc token")
)

// Sign builds the token sdoc-server accepts: HS256 over a JSON payload.
func Sign(key []byte, c Claims) string {
	if c.Exp == 0 {
		c.Exp = time.Now().Add(5 * time.Minute).Unix()
	}
	raw, _ := json.Marshal(c)
	body := base64.RawURLEncoding.EncodeToString(raw)
	head := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`))
	signed := head + "." + body
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(signed))
	return signed + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// Parse verifies the signature and expiry and returns the payload.
func Parse(key []byte, token string) (*Claims, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil, ErrBadToken
	}
	head, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return nil, ErrBadToken
	}
	var h struct {
		Alg string `json:"alg"`
	}
	if err := json.Unmarshal(head, &h); err != nil || h.Alg != "HS256" {
		return nil, ErrBadToken
	}
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(parts[0] + "." + parts[1]))
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || !hmac.Equal(sig, mac.Sum(nil)) {
		return nil, ErrBadToken
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, ErrBadToken
	}
	var c Claims
	if err := json.Unmarshal(raw, &c); err != nil {
		return nil, ErrBadToken
	}
	if c.FileUUID == "" {
		return nil, ErrBadToken
	}
	if c.Exp != 0 && c.Exp < time.Now().Unix() {
		return nil, ErrExpired
	}
	return &c, nil
}

// UUID36 normalises the 32-character hex form seahub sometimes stores to the
// dashed 36-character form used in URLs and comparisons.
func UUID36(id string) string {
	id = strings.ToLower(strings.TrimSpace(id))
	if len(id) == 32 && !strings.Contains(id, "-") {
		return id[0:8] + "-" + id[8:12] + "-" + id[12:16] + "-" + id[16:20] + "-" + id[20:]
	}
	return id
}
