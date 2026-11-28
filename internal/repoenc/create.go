package repoenc

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
)

// Generate makes a fresh encrypted library: a random repo key, the password
// fingerprint and the repo key encrypted with the password. Version 2 is the
// scheme the official server uses for libraries created from seahub and what
// every client since 4.x understands; higher versions only change derivation,
// which Unlock already handles for libraries imported from elsewhere.
func Generate(repoID, password string, version int) (Params, *Cipher, error) {
	if password == "" {
		return Params{}, nil, errors.New("empty password")
	}
	if version == 0 {
		version = 2
	}
	if version != 2 {
		return Params{}, nil, errors.New("only enc_version 2 can be generated")
	}
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		return Params{}, nil, err
	}
	// 仓库密钥用口令本身派生（magic 才混入 repo_id），与 seafile-crypt.c 一致
	magicKey, _, err := derive([]byte(repoID+password), version, "")
	if err != nil {
		return Params{}, nil, err
	}
	pwKey, pwIV, err := derive([]byte(password), version, "")
	if err != nil {
		return Params{}, nil, err
	}
	pwCipher := &Cipher{version: version, key: pwKey, iv: pwIV}
	encKey, err := pwCipher.EncryptBlock(secret)
	if err != nil {
		return Params{}, nil, err
	}
	p := Params{
		Encrypted: true,
		Version:   version,
		Magic:     hex.EncodeToString(magicKey[:32]),
		Key:       hex.EncodeToString(encKey),
	}
	key, iv, err := derive(secret, version, "")
	if err != nil {
		return Params{}, nil, err
	}
	return p, &Cipher{version: version, key: key, iv: iv}, nil
}
