package server

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestFileLinkPreviewsPDFAndKeepsDownload(t *testing.T) {
	h, tok := newTestServer(t)
	rec, out := do(t, h, tok, http.MethodPost, "/api/v1/repos",
		bytes.NewReader([]byte(`{"name":"公开手册"}`)), "application/json")
	if rec.Code/100 != 2 {
		t.Fatalf("create repo: %d %s", rec.Code, out)
	}
	repoID := decode[struct {
		Repo struct{ ID string } `json:"repo"`
	}](t, out).Repo.ID

	body := []byte("%PDF-1.4\n1 0 obj\n<<>>\nendobj\n")
	rec, out = do(t, h, tok, http.MethodPut,
		"/api/v1/repos/"+repoID+"/file?path=/&name=手册.pdf", bytes.NewReader(body), "application/octet-stream")
	if rec.Code/100 != 2 {
		t.Fatalf("upload: %d %s", rec.Code, out)
	}
	rec, out = do(t, h, tok, http.MethodPost, "/api/v1/repos/"+repoID+"/links",
		bytes.NewReader([]byte(`{"path":"/手册.pdf","permission":"view_download"}`)), "application/json")
	if rec.Code != http.StatusCreated {
		t.Fatalf("create link: %d %s", rec.Code, out)
	}
	token := decode[struct {
		Link struct{ Token string } `json:"link"`
	}](t, out).Link.Token

	rec = anon(h, http.MethodGet, "/f/"+token, nil)
	page := rec.Body.String()
	if rec.Code != 200 || !strings.Contains(page, "<iframe") || !strings.Contains(page, "/s/"+token+"/preview") {
		t.Fatalf("file page should embed a preview: %d %s", rec.Code, page)
	}
	if !strings.Contains(page, "下载文件") {
		t.Fatalf("download link missing from page: %s", page)
	}

	rec = anon(h, http.MethodGet, "/s/"+token+"/preview", nil)
	if rec.Code != 200 || rec.Body.String() != string(body) {
		t.Fatalf("preview bytes: %d %q", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/pdf" {
		t.Fatalf("preview content type: %q", ct)
	}
	if cd := rec.Header().Get("Content-Disposition"); !strings.HasPrefix(cd, "inline") {
		t.Fatalf("preview disposition: %q", cd)
	}

	req := httptest.NewRequest(http.MethodGet, "/s/"+token+"/preview", nil)
	req.Header.Set("Range", "bytes=0-3")
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusPartialContent || rr.Body.String() != "%PDF" {
		t.Fatalf("range preview: %d %q", rr.Code, rr.Body.String())
	}
}

func TestViewOnlyFileLinkStillPreviewsButCannotDownload(t *testing.T) {
	h, tok := newTestServer(t)
	rec, out := do(t, h, tok, http.MethodPost, "/api/v1/repos",
		bytes.NewReader([]byte(`{"name":"只读预览"}`)), "application/json")
	repoID := decode[struct {
		Repo struct{ ID string } `json:"repo"`
	}](t, out).Repo.ID
	rec, out = do(t, h, tok, http.MethodPut,
		"/api/v1/repos/"+repoID+"/file?path=/&name=note.txt", bytes.NewReader([]byte("preview me")), "application/octet-stream")
	if rec.Code/100 != 2 {
		t.Fatalf("upload: %d %s", rec.Code, out)
	}
	rec, out = do(t, h, tok, http.MethodPost, "/api/v1/repos/"+repoID+"/links",
		bytes.NewReader([]byte(`{"path":"/note.txt","permission":"view_only"}`)), "application/json")
	if rec.Code != http.StatusCreated {
		t.Fatalf("create link: %d %s", rec.Code, out)
	}
	token := decode[struct {
		Link struct{ Token string } `json:"link"`
	}](t, out).Link.Token

	page := anon(h, http.MethodGet, "/f/"+token, nil).Body.String()
	if !strings.Contains(page, "仅预览，不提供下载") || strings.Contains(page, "下载文件") {
		t.Fatalf("view-only page should not offer download: %s", page)
	}
	if rec := anon(h, http.MethodGet, "/s/"+token+"/preview", nil); rec.Code != 200 || rec.Body.String() != "preview me" {
		t.Fatalf("view-only preview: %d %q", rec.Code, rec.Body.String())
	}
	if rec := anon(h, http.MethodGet, "/s/"+token+"/raw", nil); rec.Code != http.StatusForbidden {
		t.Fatalf("view-only raw must be forbidden: %d", rec.Code)
	}
}
