package server

// End-to-end test of an encrypted library: the fixture uses the reference
// vectors of internal/repoenc (v3, password "LiBr4ryPass", repo id
// d16a8d03-...), and the block is stored the way a client would upload it —
// ciphertext on disk, id = SHA1(ciphertext).

import (
	"bytes"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"seafile-go/internal/core"
	"seafile-go/internal/db"
	"seafile-go/internal/repoenc"
	"seafile-go/internal/store"
)

const (
	encRepoID = "d16a8d03-052c-455f-8cb3-cf35844dd716"
	encPass   = "LiBr4ryPass"
	encSalt   = "0102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f20"
	encMagic  = "9bdb1da415955856116145e203f1ecab12b5c10847eb827fa0cc11dccb43f22e"
	encKey    = "467eb9a8bce5ee60e7ec4bdb647d1b4edfb1a33836d3436c56eb40ddc111a28d83c67855a0b8b2e7b612b622e079df66"
)

func encFixture(t *testing.T) (http.Handler, string, []byte) {
	t.Helper()
	dir := t.TempDir()
	meta, err := db.Open(filepath.Join(dir, "meta.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { meta.Close() })
	obj, err := store.NewLocal(filepath.Join(dir, "objects"))
	if err != nil {
		t.Fatal(err)
	}
	obj.SetRelaxed(true)

	srv := New(meta, obj, http.NewServeMux(), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err := EnsureAdmin(meta, "admin@test", "admin1234", "管理员"); err != nil {
		t.Fatal(err)
	}

	params := repoenc.Params{Encrypted: true, Version: 3, Magic: encMagic, Key: encKey, Salt: encSalt}
	c, err := params.Unlock(encRepoID, encPass)
	if err != nil {
		t.Fatal(err)
	}
	plain := []byte("top secret payload, encrypted at rest")
	cipherText, err := c.EncryptBlock(plain)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha1.Sum(cipherText)
	blockID := hex.EncodeToString(sum[:])
	if err := obj.Put(store.Blocks, encRepoID, blockID, cipherText); err != nil {
		t.Fatal(err)
	}
	f := &core.File{BlockIDs: []string{blockID}, Size: int64(len(plain)), Version: 1}
	if err := core.SaveFileObject(obj, encRepoID, f); err != nil {
		t.Fatal(err)
	}
	d := &core.Dir{Entries: []core.Dirent{{
		ID: f.ID(), Mode: core.ModeFile, Name: "secret.txt", Mtime: time.Now().Unix(),
		Modifier: "admin@test", Size: int64(len(plain)), IsRegular: true,
	}}, Version: 1}
	d.Sort()
	root, err := core.SaveDirObject(obj, encRepoID, d)
	if err != nil {
		t.Fatal(err)
	}

	now := time.Now().Unix()
	commit := core.NewCommit(root, encRepoID, "admin@test", "管理员", "encrypted library", now, "", "加密库", "")
	commit.Encrypted = true
	commit.EncVersion = 3
	commit.Magic = encMagic
	commit.EncKey = encKey
	commit.Salt = encSalt
	commit.CommitID = commit.ComputeID()
	if err := core.SaveCommit(obj, commit); err != nil {
		t.Fatal(err)
	}
	admin, err := meta.UserByEmail("admin@test")
	if err != nil {
		t.Fatal(err)
	}
	if err := meta.CreateRepo(&db.Repo{
		ID: encRepoID, Owner: admin.ID, Name: "加密库", Head: commit.CommitID,
		CTime: now, MTime: now, Size: int64(len(plain)), Files: 1, Encrypted: true,
	}); err != nil {
		t.Fatal(err)
	}

	h := srv.Routes()
	body, _ := json.Marshal(map[string]string{"email": "admin@test", "password": "admin1234"})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", bytes.NewReader(body)))
	if rec.Code != 200 {
		t.Fatalf("login: %d %s", rec.Code, rec.Body.String())
	}
	var out struct {
		Token string `json:"token"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&out); err != nil || out.Token == "" {
		t.Fatalf("token: %v", err)
	}
	return h, out.Token, plain
}

func TestEncryptedLibraryLocksAndUnlocks(t *testing.T) {
	h, token, plain := encFixture(t)

	// the listing tells the UI that this library still asks for a password
	rec, body := do(t, h, token, http.MethodGet, "/api/v1/repos", nil, "")
	if rec.Code != 200 {
		t.Fatalf("list: %d %s", rec.Code, body)
	}
	var list struct {
		Repos []db.Repo `json:"repos"`
	}
	list = decode[struct {
		Repos []db.Repo `json:"repos"`
	}](t, body)
	if len(list.Repos) != 1 || !list.Repos[0].Encrypted || !list.Repos[0].LibNeedDecrypt {
		t.Fatalf("encrypted library should be flagged locked: %+v", list.Repos)
	}

	// download before unlocking must not leak ciphertext, let alone plaintext
	rec, _ = do(t, h, token, http.MethodGet, "/api/v1/repos/"+encRepoID+"/file?path=secret.txt", nil, "")
	if rec.Code != 440 {
		t.Fatalf("locked download should answer 440, got %d", rec.Code)
	}

	// wrong password does not unlock
	rec, _ = do(t, h, token, http.MethodPost, "/api/v1/repos/"+encRepoID+"/unlock",
		bytes.NewReader([]byte(`{"password":"nope"}`)), "application/json")
	if rec.Code != 400 {
		t.Fatalf("wrong password should be rejected: %d %s", rec.Code, rec.Body.String())
	}

	// right password unlocks, then the plaintext comes back
	rec, _ = do(t, h, token, http.MethodPost, "/api/v1/repos/"+encRepoID+"/unlock",
		bytes.NewReader([]byte(`{"password":"`+encPass+`"}`)), "application/json")
	if rec.Code != 200 {
		t.Fatalf("unlock failed: %d %s", rec.Code, rec.Body.String())
	}
	rec, body = do(t, h, token, http.MethodGet, "/api/v1/repos/"+encRepoID+"/file?path=secret.txt", nil, "")
	if rec.Code != 200 {
		t.Fatalf("download after unlock: %d %s", rec.Code, body)
	}
	if body != string(plain) {
		t.Fatalf("download returned %q, want the plaintext", body)
	}

	// ranges slice the plaintext, not the ciphertext
	req := httptest.NewRequest(http.MethodGet, "/api/v1/repos/"+encRepoID+"/file?path=secret.txt", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Range", "bytes=4-13")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusPartialContent {
		t.Fatalf("range: %d", rr.Code)
	}
	if rr.Body.String() != string(plain[4:14]) {
		t.Fatalf("range body %q, want %q", rr.Body.String(), plain[4:14])
	}

	// writing over the web stays blocked; the client owns the key
	rec, _ = do(t, h, token, http.MethodPut, "/api/v1/repos/"+encRepoID+"/file?path=x.txt",
		bytes.NewReader([]byte("hi")), "application/octet-stream")
	if rec.Code != http.StatusForbidden {
		t.Fatalf("writing to an encrypted library over the web must be refused: %d", rec.Code)
	}
}

func TestEncryptedLibraryProtocolPasswordOps(t *testing.T) {
	h, token, _ := encFixture(t)

	// the client can check a magic it computed itself, without sending the password
	rec, body := do(t, h, token, http.MethodGet,
		"/api2/repos/"+encRepoID+"/?op=checkpassword&magic="+encMagic, nil, "")
	if rec.Code != 200 {
		t.Fatalf("checkpassword: %d %s", rec.Code, body)
	}
	rec, _ = do(t, h, token, http.MethodGet,
		"/api2/repos/"+encRepoID+"/?op=checkpassword&magic=deadbeef", nil, "")
	if rec.Code != 400 {
		t.Fatalf("a wrong magic must be rejected: %d", rec.Code)
	}

	// download-info carries the whole encryption header the client needs
	rec, body = do(t, h, token, http.MethodGet, "/api2/repos/"+encRepoID+"/download-info/", nil, "")
	if rec.Code != 200 {
		t.Fatalf("download-info: %d %s", rec.Code, body)
	}
	info := decode[map[string]any](t, body)
	if info["encrypted"] != float64(1) || info["magic"] != encMagic ||
		info["random_key"] != encKey || info["salt"] != encSalt || info["enc_version"] != float64(3) {
		t.Fatalf("download-info lacks the encryption header: %v", info)
	}

	// setpassword unlocks the REST side
	rec, body = do(t, h, token, http.MethodPost, "/api2/repos/"+encRepoID+"/",
		bytes.NewReader([]byte("op=setpassword&password="+encPass)), "application/x-www-form-urlencoded")
	if rec.Code != 200 {
		t.Fatalf("setpassword: %d %s", rec.Code, body)
	}
	// the detail view is readable now, and the stored block is still ciphertext
	rec, body = do(t, h, token, http.MethodGet, "/api2/repos/"+encRepoID+"/", nil, "")
	if rec.Code != 200 {
		t.Fatalf("detail after unlock: %d %s", rec.Code, body)
	}
	if !bytes.Contains([]byte(body), []byte(`"encrypted":true`)) {
		t.Fatalf("detail should keep the encrypted flag: %s", body)
	}
}
