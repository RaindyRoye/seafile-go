// Package repoenc implements the library-encryption scheme of Seafile.
//
// An encrypted library keeps its *metadata* in the clear — commits and
// directory objects are plain JSON, which is why the sync protocol and this
// server can walk a tree without any key. Only file blocks are encrypted,
// client-side, and the block id is the SHA1 of the ciphertext. So the server
// needs the key for exactly two things: decrypting blocks for the web/API
// reader, and re-encrypting blocks written from the web.
//
// Key material lives in the head commit (common/commit-mgr.c): "encrypted",
// "enc_version", "magic", "key" (repo key, encrypted with the library
// password), and for v3+ "salt"; v4 replaced "magic" with "pwd_hash".
package repoenc

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"golang.org/x/crypto/argon2"
	"golang.org/x/crypto/pbkdf2"
)

// fixedSalt is the constant salt of enc_version 1 and 2 (common/seafile-crypt.c).
var fixedSalt = []byte{0xda, 0x90, 0x45, 0xc3, 0x06, 0xc7, 0xcc, 0x26}

const (
	iterV2 = 1000 // KEYGEN_ITERATION2
	iterV1 = 1 << 19
)

// Params is the encryption header of an encrypted library, as stored in the
// head commit.
type Params struct {
	Encrypted     bool
	Version       int
	Magic         string // password fingerprint, absent when PwdHash is set
	Key           string // repo key encrypted with the library password (v2+)
	Salt          string // 32-byte salt as hex (v3+)
	PwdHash       string // v4: PBKDF2/argon2id hash of repo_id+password
	PwdHashAlgo   string
	PwdHashParams string
}

// Cipher encrypts and decrypts the blocks of one library.
type Cipher struct {
	version int
	key     []byte
	iv      []byte
}

// Wanted reports whether p carries enough information to unlock a library.
func (p Params) Wanted() bool { return p.Encrypted && p.Version > 0 }

// Unlock verifies the password and returns the block cipher. The password is
// never stored: the caller keeps only the Cipher, for a limited time.
func (p Params) Unlock(repoID, password string) (*Cipher, error) {
	if !p.Wanted() {
		return nil, errors.New("library is not encrypted")
	}
	if p.Version < 1 || p.Version > 4 {
		return nil, fmt.Errorf("unsupported enc_version %d", p.Version)
	}
	if err := p.verify(repoID, password); err != nil {
		return nil, err
	}

	key, iv, err := derive([]byte(password), p.Version, p.Salt)
	if err != nil {
		return nil, err
	}
	if p.Version == 1 {
		// v1 has no indirection: the derived key is the repo key.
		return &Cipher{version: p.Version, key: key, iv: iv}, nil
	}
	if p.Key == "" {
		return nil, errors.New("library has no repo key in its commit")
	}
	encKey, err := hex.DecodeString(p.Key)
	if err != nil || len(encKey) != 48 {
		return nil, errors.New("malformed repo key")
	}
	c := &Cipher{version: p.Version, key: key, iv: iv}
	secret, err := c.decryptRaw(encKey)
	if err != nil {
		return nil, fmt.Errorf("decrypt repo key: %w", err)
	}
	if len(secret) != 32 {
		return nil, errors.New("repo key has the wrong length")
	}
	key2, iv2, err := derive(secret, p.Version, p.Salt)
	if err != nil {
		return nil, err
	}
	return &Cipher{version: p.Version, key: key2, iv: iv2}, nil
}

// verify reproduces seafile_verify_repo_passwd / seafile_pwd_hash_verify_repo_passwd.
func (p Params) verify(repoID, password string) error {
	if p.PwdHash != "" {
		want, err := p.hashPassword(repoID, password)
		if err != nil {
			return err
		}
		if !strings.EqualFold(want, p.PwdHash) {
			return errors.New("incorrect password")
		}
		return nil
	}
	if p.Magic == "" {
		return errors.New("library carries no password fingerprint")
	}
	key, _, err := derive([]byte(repoID+password), p.Version, p.Salt)
	if err != nil {
		return err
	}
	n := 32
	if p.Version == 1 {
		n = 16
	}
	if !strings.EqualFold(hex.EncodeToString(key[:n]), p.Magic) {
		return errors.New("incorrect password")
	}
	return nil
}

func (p Params) hashPassword(repoID, password string) (string, error) {
	salt := p.Salt
	if p.Version <= 2 {
		salt = hex.EncodeToString(fixedSalt)
	}
	saltBin, err := hex.DecodeString(salt)
	if err != nil || len(saltBin) != 32 {
		return "", errors.New("malformed salt")
	}
	in := []byte(repoID + password)
	switch strings.ToUpper(p.PwdHashAlgo) {
	case "", "PBKDF2":
		iter := 1000
		if p.PwdHashParams != "" {
			if n, err := strconv.Atoi(strings.TrimSpace(strings.Split(p.PwdHashParams, ",")[0])); err == nil && n > 0 {
				iter = n
			}
		}
		return hex.EncodeToString(pbkdf2.Key(in, saltBin, iter, 32, sha256.New)), nil
	case "ARGON2ID":
		t, m, par := 2, uint32(102400), uint8(8)
		if parts := strings.Split(p.PwdHashParams, ","); len(parts) == 3 {
			if n, err := strconv.Atoi(strings.TrimSpace(parts[0])); err == nil && n > 0 {
				t = n
			}
			if n, err := strconv.Atoi(strings.TrimSpace(parts[1])); err == nil && n > 0 {
				m = uint32(n)
			}
			if n, err := strconv.Atoi(strings.TrimSpace(parts[2])); err == nil && n > 0 {
				par = uint8(n)
			}
		}
		return hex.EncodeToString(argon2.IDKey(in, saltBin, uint32(t), m, par, 32)), nil
	default:
		return "", fmt.Errorf("unsupported password hash %q", p.PwdHashAlgo)
	}
}

// EncryptBlock returns the ciphertext of one block. The block id is the SHA1 of
// this output, so ids and sizes change when the library is encrypted.
func (c *Cipher) EncryptBlock(plain []byte) ([]byte, error) {
	if len(plain) == 0 {
		return plain, nil // Seafile never encrypts empty blocks
	}
	pad := 16 - len(plain)%16
	buf := make([]byte, len(plain)+pad)
	copy(buf, plain)
	for i := len(plain); i < len(buf); i++ {
		buf[i] = byte(pad)
	}
	out := make([]byte, len(buf))
	if c.version == 3 {
		b, err := aes.NewCipher(c.key[:16])
		if err != nil {
			return nil, err
		}
		for off := 0; off < len(buf); off += 16 {
			b.Encrypt(out[off:off+16], buf[off:off+16])
		}
		return out, nil
	}
	block, err := aes.NewCipher(c.key)
	if err != nil {
		return nil, err
	}
	cipher.NewCBCEncrypter(block, c.iv).CryptBlocks(out, buf)
	return out, nil
}

// DecryptBlock undoes EncryptBlock and strips the PKCS#7 padding.
func (c *Cipher) DecryptBlock(data []byte) ([]byte, error) {
	if len(data) == 0 {
		return data, nil
	}
	if len(data)%16 != 0 {
		return nil, errors.New("encrypted block length is not a multiple of 16")
	}
	out := make([]byte, len(data))
	if c.version == 3 {
		b, err := aes.NewCipher(c.key[:16])
		if err != nil {
			return nil, err
		}
		for off := 0; off < len(data); off += 16 {
			b.Decrypt(out[off:off+16], data[off:off+16])
		}
	} else {
		block, err := aes.NewCipher(c.key)
		if err != nil {
			return nil, err
		}
		cipher.NewCBCDecrypter(block, c.iv).CryptBlocks(out, data)
	}
	pad := int(out[len(out)-1])
	if pad == 0 || pad > 16 || pad > len(out) {
		return nil, errors.New("bad padding")
	}
	for _, b := range out[len(out)-pad:] {
		if int(b) != pad {
			return nil, errors.New("bad padding")
		}
	}
	return out[:len(out)-pad], nil
}

func (c *Cipher) decryptRaw(in []byte) ([]byte, error) { return c.DecryptBlock(in) }

// derive reproduces seafile_derive_key.
func derive(data []byte, version int, saltHex string) ([]byte, []byte, error) {
	switch {
	case version >= 3:
		salt, err := hex.DecodeString(saltHex)
		if err != nil || len(salt) != 32 {
			return nil, nil, errors.New("malformed salt")
		}
		key := pbkdf2.Key(data, salt, iterV2, 32, sha256.New)
		iv := pbkdf2.Key(key, salt, 10, 16, sha256.New)
		return key, iv, nil
	case version == 2:
		key := pbkdf2.Key(data, fixedSalt, iterV2, 32, sha256.New)
		iv := pbkdf2.Key(key, fixedSalt, 10, 16, sha256.New)
		return key, iv, nil
	case version == 1:
		key, iv := evpBytesToKey(data, fixedSalt, iterV1, 16, 16)
		return key, iv, nil
	default:
		key, iv := evpBytesToKey(data, nil, 3, 16, 16)
		return key, iv, nil
	}
}

// evpBytesToKey is OpenSSL's EVP_BytesToKey with SHA1, as used by enc_version 1
// and by the pre-v1 scheme.
func evpBytesToKey(data, salt []byte, count, keyLen, ivLen int) ([]byte, []byte) {
	var out []byte
	var prev []byte
	for len(out) < keyLen+ivLen {
		h := sha1.New()
		h.Write(prev)
		h.Write(data)
		if salt != nil {
			h.Write(salt)
		}
		sum := h.Sum(nil)
		for i := 1; i < count; i++ {
			h.Reset()
			h.Write(sum)
			sum = h.Sum(nil)
		}
		prev = sum
		out = append(out, sum...)
	}
	return out[:keyLen], out[keyLen : keyLen+ivLen]
}
