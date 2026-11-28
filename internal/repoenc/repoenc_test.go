package repoenc

import (
	"bytes"
	"encoding/hex"
	"testing"
)

// Vectors produced with Python's hashlib/cryptography (an independent
// implementation of the same scheme), so a mistake in either side shows up.
const (
	vecRepo    = "d16a8d03-052c-455f-8cb3-cf35844dd716"
	vecPass    = "LiBr4ryPass"
	vecSalt    = "0102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f20"
	vecMagic   = "582c4d03caa6703b0e04594cd2b203f161cee5fc4bfc1cf164a9e58597a46970"
	vecRepoKey = "e7c453077b481d50105821425be22e67ce9b05a88635fb5d17b795355f7d21551431c01665716ca30d61acc76b77af8a"
	vecBlock   = "8fde1c91cf597a6a467aab6c76fa09ed5c9efb27f4eaab2742474c12920bae9e7a285e6660d0478e7f86a3fd22a50a93"
	vecPlain   = "hello seafile encrypted block payload"

	// version 3 uses AES-128-ECB, so it gets its own vectors
	v3Salt  = "0102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f20"
	v3Magic = "9bdb1da415955856116145e203f1ecab12b5c10847eb827fa0cc11dccb43f22e"
	v3Key   = "467eb9a8bce5ee60e7ec4bdb647d1b4edfb1a33836d3436c56eb40ddc111a28d83c67855a0b8b2e7b612b622e079df66"
	v3Block = "7f65f2e5a2ca63cf25daaf9a007bc61767df0caa263a97edea22ff19cf7f76b9bc9de7a16df23cc5be5585a15427fdb3"
)

func v2Params() Params {
	return Params{Encrypted: true, Version: 2, Magic: vecMagic, Key: vecRepoKey}
}

func TestUnlockAndDecryptV2(t *testing.T) {
	c, err := v2Params().Unlock(vecRepo, vecPass)
	if err != nil {
		t.Fatalf("unlock: %v", err)
	}
	ct, err := hex.DecodeString(vecBlock)
	if err != nil {
		t.Fatal(err)
	}
	pt, err := c.DecryptBlock(ct)
	if err != nil {
		t.Fatalf("decrypt: %v", err)
	}
	if string(pt) != vecPlain {
		t.Fatalf("plaintext mismatch: %q", pt)
	}
}

func TestWrongPasswordIsRejected(t *testing.T) {
	if _, err := v2Params().Unlock(vecRepo, "wrong"); err == nil {
		t.Fatal("wrong password must not unlock the library")
	}
}

func TestUnlockAndDecryptV3(t *testing.T) {
	p := Params{Encrypted: true, Version: 3, Magic: v3Magic, Key: v3Key, Salt: v3Salt}
	c, err := p.Unlock(vecRepo, vecPass)
	if err != nil {
		t.Fatalf("unlock: %v", err)
	}
	ct, err := hex.DecodeString(v3Block)
	if err != nil {
		t.Fatal(err)
	}
	pt, err := c.DecryptBlock(ct)
	if err != nil || string(pt) != vecPlain {
		t.Fatalf("decrypt: %v %q", err, pt)
	}
}

func TestEncryptDecryptRoundTrip(t *testing.T) {
	for _, ver := range []int{1, 2, 3, 4} {
		p := Params{Version: ver, Salt: v3Salt}
		key, iv, err := derive([]byte("pw"), ver, p.Salt)
		if err != nil {
			t.Fatalf("v%d derive: %v", ver, err)
		}
		c := &Cipher{version: ver, key: key, iv: iv}
		for _, n := range []int{1, 15, 16, 17, 4096, 12345} {
			plain := bytes.Repeat([]byte{0xab}, n)
			ct, err := c.EncryptBlock(plain)
			if err != nil {
				t.Fatalf("v%d encrypt %d: %v", ver, n, err)
			}
			if len(ct)%16 != 0 {
				t.Fatalf("v%d ciphertext length %d is not a block multiple", ver, len(ct))
			}
			back, err := c.DecryptBlock(ct)
			if err != nil {
				t.Fatalf("v%d decrypt %d: %v", ver, n, err)
			}
			if !bytes.Equal(back, plain) {
				t.Fatalf("v%d round trip failed at %d bytes", ver, n)
			}
		}
	}
}

func TestEmptyBlockStaysEmpty(t *testing.T) {
	c := &Cipher{version: 2, key: make([]byte, 32), iv: make([]byte, 16)}
	out, err := c.EncryptBlock(nil)
	if err != nil || len(out) != 0 {
		t.Fatalf("empty block should stay empty: %v %d", err, len(out))
	}
}

func TestPwdHashPBKDF2(t *testing.T) {
	// v3+ hashes repo_id+password with the repo salt; the same input must
	// verify, a different repo id must not.
	p := Params{Encrypted: true, Version: 3, Salt: v3Salt, PwdHashAlgo: "PBKDF2", PwdHashParams: "1000"}
	h, err := p.hashPassword(vecRepo, vecPass)
	if err != nil {
		t.Fatal(err)
	}
	if h != v3Magic {
		t.Fatalf("pwd hash %s != magic-derived %s", h, vecMagic)
	}
	p.PwdHash = h
	if err := p.verify(vecRepo, vecPass); err != nil {
		t.Fatalf("verify: %v", err)
	}
	if err := p.verify("00000000-0000-0000-0000-000000000000", vecPass); err == nil {
		t.Fatal("a different library id must not verify")
	}
}

func TestNotEncrypted(t *testing.T) {
	if _, err := (Params{}).Unlock("r", "p"); err == nil {
		t.Fatal("plain library has nothing to unlock")
	}
}
