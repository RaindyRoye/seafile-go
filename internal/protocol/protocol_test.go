package protocol

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"seafile-go/internal/auth"
	"seafile-go/internal/core"
	"seafile-go/internal/db"
	"seafile-go/internal/store"
)

type harness struct {
	t    *testing.T
	h    http.Handler
	meta *db.Store
	obj  *store.Local
	srv  *Server
	api  string // api token
}

func newHarness(t *testing.T) *harness {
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

	srv := New(meta, obj, discardLogger(), nil)
	mux := http.NewServeMux()
	srv.Mount(mux)

	if err := meta.CreateUser(&db.User{
		ID: "1111111111111111111111111111111111111111", Email: "alice@test",
		Name: "alice", Passwd: mustHash(t, "secret123"), IsAdmin: true, CTime: 1,
	}); err != nil {
		t.Fatal(err)
	}

	h := &harness{t: t, h: mux, meta: meta, obj: obj, srv: srv}

	// step 1: the client logs in with form-encoded credentials
	form := url.Values{"username": {"alice@test"}, "password": {"secret123"}}.Encode()
	rec := h.do("POST", "/api2/auth-token/", strings.NewReader(form), "application/x-www-form-urlencoded", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("auth-token: %d %s", rec.Code, rec.Body.String())
	}
	var tok struct {
		Token string `json:"token"`
	}
	json.Unmarshal(rec.Body.Bytes(), &tok)
	if tok.Token == "" {
		t.Fatal("no api token")
	}
	h.api = tok.Token
	return h
}

func (h *harness) do(method, path string, body io.Reader, ctype, token string) *httptest.ResponseRecorder {
	h.t.Helper()
	req := httptest.NewRequest(method, path, body)
	if ctype != "" {
		req.Header.Set("Content-Type", ctype)
	}
	if token != "" {
		req.Header.Set("Authorization", "Token "+token)
	}
	rec := httptest.NewRecorder()
	h.h.ServeHTTP(rec, req)
	return rec
}

func (h *harness) createRepo(name string) string {
	h.t.Helper()
	rec := h.do("POST", "/api2/repos/", strings.NewReader(url.Values{"name": {name}}.Encode()),
		"application/x-www-form-urlencoded", h.api)
	if rec.Code/100 != 2 {
		h.t.Fatalf("create repo: %d %s", rec.Code, rec.Body.String())
	}
	var repo struct {
		ID string `json:"id"`
	}
	json.Unmarshal(rec.Body.Bytes(), &repo)
	return repo.ID
}

// repoToken performs the download-info handshake the client does before syncing.
func (h *harness) repoToken(repoID string) string {
	h.t.Helper()
	rec := h.do("GET", "/api2/repos/"+repoID+"/download-info/", nil, "", h.api)
	if rec.Code != http.StatusOK {
		h.t.Fatalf("download-info: %d %s", rec.Code, rec.Body.String())
	}
	var info struct {
		Token        string `json:"token"`
		HeadCommitID string `json:"head_commit_id"`
	}
	json.Unmarshal(rec.Body.Bytes(), &info)
	if info.Token == "" {
		h.t.Fatal("download-info returned no repo token")
	}
	return info.Token
}

// sync does a request the way the daemon does: repo token in Seafile-Repo-Token.
func (h *harness) syncDo(method, path, repoToken string, body io.Reader) *httptest.ResponseRecorder {
	h.t.Helper()
	req := httptest.NewRequest(method, path, body)
	req.Header.Set("Seafile-Repo-Token", repoToken)
	rec := httptest.NewRecorder()
	h.h.ServeHTTP(rec, req)
	return rec
}

// TestClientDownloadConversation replays the exact request sequence seaf-daemon
// uses to clone a library, and checks the response shapes it parses.
func TestClientDownloadConversation(t *testing.T) {
	h := newHarness(t)
	repoID := h.createRepo("lib1")
	repoToken := h.repoToken(repoID)

	// check-head
	rec := h.syncDo("GET", "/seafhttp/repo/"+repoID+"/commit/HEAD", repoToken, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("commit/HEAD: %d %s", rec.Code, rec.Body.String())
	}
	var head struct {
		HeadCommitID string `json:"head_commit_id"`
	}
	json.Unmarshal(rec.Body.Bytes(), &head)
	if len(head.HeadCommitID) != 40 {
		t.Fatalf("head_commit_id = %q", head.HeadCommitID)
	}

	// fetch the commit object
	rec = h.syncDo("GET", "/seafhttp/repo/"+repoID+"/commit/"+head.HeadCommitID, repoToken, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("get commit: %d", rec.Code)
	}
	c, err := core.ParseCommit(rec.Body.Bytes())
	if err != nil {
		t.Fatalf("commit body: %v", err)
	}
	if c.RootID != core.EmptyID {
		t.Fatalf("fresh library root = %s, want EMPTY_SHA1", c.RootID)
	}

	// pack-fs for a non-empty tree: build one file with one block first
	data := []byte("content the client would fetch")
	blkID := core.FSObjectDigest(data)
	if err := h.obj.Put(store.Blocks, repoID, blkID, data); err != nil {
		t.Fatal(err)
	}
	f := &core.File{BlockIDs: []string{blkID}, Size: int64(len(data))}
	if err := core.SaveFileObject(h.obj, repoID, f); err != nil {
		t.Fatal(err)
	}
	d := &core.Dir{Entries: []core.Dirent{{
		ID: f.ID(), Mode: core.ModeFile, Name: "a.txt", Mtime: 1, Modifier: "alice", Size: f.Size,
	}}}
	rootID, err := core.SaveDirObject(h.obj, repoID, d)
	if err != nil {
		t.Fatal(err)
	}

	rec = h.syncDo("POST", "/seafhttp/repo/"+repoID+"/pack-fs/", repoToken,
		strings.NewReader(`["`+rootID+`"]`))
	if rec.Code != http.StatusOK {
		t.Fatalf("pack-fs: %d %s", rec.Code, rec.Body.String())
	}
	payload := rec.Body.Bytes()
	if len(payload) < 44 || string(payload[:40]) != rootID {
		t.Fatalf("pack-fs framing broken")
	}
	size := int(binary.BigEndian.Uint32(payload[40:44]))
	if size != len(payload)-44 {
		t.Fatalf("pack-fs size field %d, payload %d", size, len(payload)-44)
	}
	if payload[44] != 0x78 {
		t.Fatalf("fs objects must be sent zlib-compressed, first byte 0x%02x", payload[44])
	}
	// and it must decompress to the JSON that hashes to the id
	plain, err := core.DecompressFSForTest(payload[44:])
	if err != nil {
		t.Fatalf("decompress: %v", err)
	}
	if core.FSObjectDigest(plain) != rootID {
		t.Fatal("packed object does not hash to its id")
	}

	// download the block the dirent points at
	rec = h.syncDo("GET", "/seafhttp/repo/"+repoID+"/block/"+blkID, repoToken, nil)
	if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), data) {
		t.Fatalf("get block: %d", rec.Code)
	}
}

// TestClientUploadConversation replays an upload: PUT commit, check-fs,
// recv-fs, check-blocks, PUT block, update-branch.
func TestClientUploadConversation(t *testing.T) {
	h := newHarness(t)
	repoID := h.createRepo("lib2")
	repoToken := h.repoToken(repoID)

	headRec := h.syncDo("GET", "/seafhttp/repo/"+repoID+"/commit/HEAD", repoToken, nil)
	var head struct {
		HeadCommitID string `json:"head_commit_id"`
	}
	json.Unmarshal(headRec.Body.Bytes(), &head)

	// build the objects a client would have locally
	data := []byte("uploaded block")
	blkID := core.FSObjectDigest(data)
	f := &core.File{BlockIDs: []string{blkID}, Size: int64(len(data))}
	fileJSON := f.Marshal()
	if core.FSObjectDigest(fileJSON) != f.ID() {
		t.Fatal("file object id mismatch")
	}
	dir := &core.Dir{Entries: []core.Dirent{{
		ID: f.ID(), Mode: core.ModeFile, Name: "u.txt", Mtime: 2, Modifier: "alice", Size: f.Size,
	}}}
	dirJSON := dir.Marshal()
	rootID := core.FSObjectDigest(dirJSON)

	c := core.NewCommit(rootID, repoID, "1111111111111111111111111111111111111111", "alice",
		"Added or modified \"u.txt\".\n", 1000, head.HeadCommitID, "lib2", "")
	commitJSON := c.Marshal()

	// 1. the commit object goes first
	if rec := h.syncDo("PUT", "/seafhttp/repo/"+repoID+"/commit/"+c.CommitID, repoToken,
		bytes.NewReader(commitJSON)); rec.Code != http.StatusOK {
		t.Fatalf("put commit: %d %s", rec.Code, rec.Body.String())
	}

	// 2. which fs objects does the server miss?
	rec := h.syncDo("POST", "/seafhttp/repo/"+repoID+"/check-fs/", repoToken,
		strings.NewReader(`["`+rootID+`","`+f.ID()+`"]`))
	if rec.Code != http.StatusOK {
		t.Fatalf("check-fs: %d", rec.Code)
	}
	var missing []string
	json.Unmarshal(rec.Body.Bytes(), &missing)
	if len(missing) != 2 {
		t.Fatalf("expected both fs objects missing, got %v", missing)
	}

	// 3. send them as one compressed record stream
	var body bytes.Buffer
	for _, o := range []struct {
		id   string
		json []byte
	}{{rootID, dirJSON}, {f.ID(), fileJSON}} {
		zip, err := core.CompressFSForTest(o.json)
		if err != nil {
			t.Fatal(err)
		}
		body.WriteString(o.id)
		var sz [4]byte
		binary.BigEndian.PutUint32(sz[:], uint32(len(zip)))
		body.Write(sz[:])
		body.Write(zip)
	}
	if rec := h.syncDo("POST", "/seafhttp/repo/"+repoID+"/recv-fs/", repoToken,
		bytes.NewReader(body.Bytes())); rec.Code != http.StatusOK {
		t.Fatalf("recv-fs: %d %s", rec.Code, rec.Body.String())
	}

	// 4. now they are present, so check-fs must return an empty array
	rec = h.syncDo("POST", "/seafhttp/repo/"+repoID+"/check-fs/", repoToken,
		strings.NewReader(`["`+rootID+`"]`))
	if strings.TrimSpace(rec.Body.String()) != "[]" {
		t.Fatalf("check-fs after upload = %q", rec.Body.String())
	}

	// 5. the block, then the branch
	if rec := h.syncDo("PUT", "/seafhttp/repo/"+repoID+"/block/"+blkID, repoToken,
		bytes.NewReader(data)); rec.Code != http.StatusOK {
		t.Fatalf("put block: %d %s", rec.Code, rec.Body.String())
	}
	if rec := h.syncDo("PUT", "/seafhttp/repo/"+repoID+"/commit/HEAD/?head="+c.CommitID,
		repoToken, nil); rec.Code != http.StatusOK {
		t.Fatalf("update-branch: %d %s", rec.Code, rec.Body.String())
	}

	// the library must now serve that tree through the web API
	repo, err := h.meta.RepoByID(repoID, "", true)
	if err != nil || repo.Head != c.CommitID {
		t.Fatalf("head did not move: %v %s", err, repo.Head)
	}
	if repo.Files != 1 || repo.Size != int64(len(data)) {
		t.Fatalf("stats not updated: files=%d size=%d", repo.Files, repo.Size)
	}
	if _, err := core.LoadDir(h.obj, repoID, rootID); err != nil {
		t.Fatalf("stored dir unreadable: %v", err)
	}
}

// TestQuotaCheckIsGet guards the regression where the client's GET
// quota-check returned 404 and the upload aborted with "not enough quota".
func TestQuotaCheckIsGet(t *testing.T) {
	h := newHarness(t)
	repoID := h.createRepo("lib3")
	repoToken := h.repoToken(repoID)
	rec := h.syncDo("GET", "/seafhttp/repo/"+repoID+"/quota-check/?delta=10", repoToken, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("quota-check GET: %d", rec.Code)
	}
	var out struct {
		Quota int64 `json:"quota"`
	}
	json.Unmarshal(rec.Body.Bytes(), &out)
	if out.Quota != 0 {
		t.Fatalf("quota = %d, want 0 (unlimited)", out.Quota)
	}
}

// TestBadRepoToken checks that a token for another library is rejected.
func TestBadRepoToken(t *testing.T) {
	h := newHarness(t)
	repoA := h.createRepo("a")
	repoB := h.createRepo("b")
	tokenA := h.repoToken(repoA)
	rec := h.syncDo("GET", "/seafhttp/repo/"+repoB+"/commit/HEAD", tokenA, nil)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("cross-repo token accepted: %d", rec.Code)
	}
}

func mustHash(t *testing.T, pw string) string {
	t.Helper()
	h, err := auth.HashPassword(pw)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func discardLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }
