package server

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"seafile-go/internal/db"
	"seafile-go/internal/store"
)

// newTestServer builds a fully wired server on a throwaway store + sqlite file
// holding one admin account, and returns the HTTP handler plus a live token.
func newTestServer(t *testing.T) (http.Handler, string) {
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

	srv := New(meta, obj, http.NotFoundHandler(), testLogger())
	srv.SetSeadocKey("test-seadoc-key")
	srv.SetSeadocURL("https://files.example.com/sdoc-server")
	if err := EnsureAdmin(meta, "admin@test", "admin1234", "管理员"); err != nil {
		t.Fatal(err)
	}
	h := srv.Routes()

	body, _ := json.Marshal(map[string]string{"email": "admin@test", "password": "admin1234"})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", bytes.NewReader(body)))
	if rec.Code/100 != 2 {
		t.Fatalf("login failed: %d %s", rec.Code, rec.Body.String())
	}
	var out struct {
		Token string `json:"token"`
	}
	if err := json.NewDecoder(rec.Body).Decode(&out); err != nil || out.Token == "" {
		t.Fatalf("no token: %v", err)
	}
	return h, out.Token
}

func do(t *testing.T, h http.Handler, token, method, target string, body io.Reader, ctype string) (*httptest.ResponseRecorder, string) {
	t.Helper()
	req := httptest.NewRequest(method, target, body)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if ctype != "" {
		req.Header.Set("Content-Type", ctype)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec, rec.Body.String()
}

func decode[T any](t *testing.T, s string) T {
	t.Helper()
	var v T
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		t.Fatalf("bad json %q: %v", s, err)
	}
	return v
}

// TestUploadBatchIsOneCommit covers the M1 regression where a multipart upload
// produced one commit per file, and the follow-up where an unrelated upload
// still showed up in a file's version history.
func TestUploadBatchIsOneCommit(t *testing.T) {
	h, tok := newTestServer(t)

	rec, out := do(t, h, tok, http.MethodPost, "/api/v1/repos", bytes.NewReader([]byte(`{"name":"t1"}`)), "application/json")
	if rec.Code/100 != 2 {
		t.Fatalf("create repo: %d %s", rec.Code, out)
	}
	repoID := decode[struct {
		Repo struct {
			ID string `json:"id"`
		} `json:"repo"`
	}](t, out).Repo.ID

	// nested mkdir in one shot
	rec, out = do(t, h, tok, http.MethodPost,
		"/api/v1/repos/"+repoID+"/mkdir", bytes.NewReader([]byte(`{"path":"/docs/2026/q1"}`)), "application/json")
	if rec.Code/100 != 2 {
		t.Fatalf("mkdir: %d %s", rec.Code, out)
	}

	// multipart upload of two files into the nested dir
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for _, f := range []struct{ name, body string }{{"a.txt", "aaa"}, {"b.txt", "bbb"}} {
		w, err := mw.CreateFormFile("file", f.name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(f.body)); err != nil {
			t.Fatal(err)
		}
	}
	mw.Close()
	rec, out = do(t, h, tok, http.MethodPost,
		"/api/v1/repos/"+repoID+"/files?path=/docs/2026/q1", &buf, mw.FormDataContentType())
	if rec.Code/100 != 2 {
		t.Fatalf("multipart: %d %s", rec.Code, out)
	}
	if got := decode[struct {
		Files int `json:"files"`
	}](t, out).Files; got != 2 {
		t.Fatalf("expected 2 files, got %d", got)
	}

	// exactly one commit should describe the whole batch
	_, out = do(t, h, tok, http.MethodGet, "/api/v1/repos/"+repoID+"/commits?limit=5", nil, "")
	commits := decode[struct {
		Commits []struct {
			Desc   string `json:"desc"`
			Parent string `json:"parent"`
		} `json:"commits"`
	}](t, out).Commits
	if len(commits) != 3 { // create repo + mkdir + one batch commit
		t.Fatalf("expected 3 commits, got %d: %+v", len(commits), commits)
	}
	if commits[0].Parent == "" || commits[2].Parent != "" {
		t.Fatalf("broken commit chain: %+v", commits)
	}

	// history of a.txt: one real version (the batch); the unrelated upload below
	// must not add a row
	_, out = do(t, h, tok, http.MethodGet, "/api/v1/repos/"+repoID+"/history?path=/docs/2026/q1/a.txt", nil, "")
	if got := decode[struct {
		Versions []struct {
			Size int64 `json:"size"`
		} `json:"versions"`
	}](t, out).Versions; len(got) != 1 || got[0].Size != 3 {
		t.Fatalf("history of a.txt: %+v", got)
	}

	rec, _ = do(t, h, tok, http.MethodPut, "/api/v1/repos/"+repoID+"/file?path=/&name=other.txt",
		bytes.NewReader([]byte("unrelated")), "application/octet-stream")
	if rec.Code/100 != 2 {
		t.Fatalf("raw upload: %d", rec.Code)
	}
	_, out = do(t, h, tok, http.MethodGet, "/api/v1/repos/"+repoID+"/history?path=/docs/2026/q1/a.txt", nil, "")
	if got := decode[struct {
		Versions []struct {
			Size int64 `json:"size"`
		} `json:"versions"`
	}](t, out).Versions; len(got) != 1 {
		t.Fatalf("unrelated commit leaked into history: %+v", got)
	}
}

// TestRangeAndDownload checks byte-range downloads incl. the suffix form.
func TestRangeAndDownload(t *testing.T) {
	h, tok := newTestServer(t)
	rec, out := do(t, h, tok, http.MethodPost, "/api/v1/repos", bytes.NewReader([]byte(`{"name":"t2"}`)), "application/json")
	if rec.Code/100 != 2 {
		t.Fatalf("create repo: %d %s", rec.Code, out)
	}
	repoID := decode[struct {
		Repo struct {
			ID string `json:"id"`
		} `json:"repo"`
	}](t, out).Repo.ID

	payload := []byte("0123456789abcdefghij")
	rec, _ = do(t, h, tok, http.MethodPut, "/api/v1/repos/"+repoID+"/file?path=/&name=r.bin",
		bytes.NewReader(payload), "application/octet-stream")
	if rec.Code/100 != 2 {
		t.Fatalf("upload: %d", rec.Code)
	}

	check := func(rangeHeader, want string, wantCode int) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/repos/"+repoID+"/file?path=/r.bin", nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Range", rangeHeader)
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, req)
		if rr.Code != wantCode {
			t.Fatalf("%s: code %d want %d", rangeHeader, rr.Code, wantCode)
		}
		if wantCode != http.StatusOK && rr.Code != http.StatusPartialContent && rr.Code != http.StatusRequestedRangeNotSatisfiable {
			t.Fatalf("%s: got body %q", rangeHeader, rr.Body.String())
		}
		if got := rr.Body.String(); wantCode == http.StatusPartialContent && got != want {
			t.Fatalf("%s: got %q want %q", rangeHeader, got, want)
		}
	}
	check("bytes=2-5", "2345", http.StatusPartialContent)
	check("bytes=-4", "ghij", http.StatusPartialContent)
	check("bytes=7-", "789abcdefghij", http.StatusPartialContent)
	check("bytes=99-", "", http.StatusRequestedRangeNotSatisfiable)
}

func testLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }
