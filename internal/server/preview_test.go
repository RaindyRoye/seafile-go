package server

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestPDFInlinePreview(t *testing.T) {
	h, tok := newTestServer(t)
	rec, out := do(t, h, tok, http.MethodPost, "/api/v1/repos",
		bytes.NewBufferString(`{"name":"pdf-preview"}`), "application/json")
	if rec.Code/100 != 2 {
		t.Fatalf("create repo: %d %s", rec.Code, out)
	}
	repoID := decode[struct {
		Repo struct {
			ID string `json:"id"`
		} `json:"repo"`
	}](t, out).Repo.ID

	pdf := "%PDF-1.4\n1 0 obj<</Type/Catalog/Pages 2 0 R>>endobj\n2 0 obj<</Type/Pages/Count 0>>endobj\ntrailer<<<Root 1 0 R>>>\n%%EOF\n"
	rec, out = do(t, h, tok, http.MethodPut,
		"/api/v1/repos/"+repoID+"/file?path=/&name="+urlQuery("产品说明书.pdf"), bytes.NewBufferString(pdf), "application/pdf")
	if rec.Code/100 != 2 {
		t.Fatalf("upload pdf: %d %s", rec.Code, out)
	}

	// Preview is authenticated by the same HttpOnly cookie as the web session.
	req := httptest.NewRequest(http.MethodGet,
		"/api/v1/repos/"+repoID+"/preview?path="+urlQuery("/产品说明书.pdf"), nil)
	req.AddCookie(&http.Cookie{Name: "seafile_token", Value: tok})
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("preview: %d %s", rr.Code, rr.Body.String())
	}
	if ct := rr.Header().Get("Content-Type"); ct != "application/pdf" {
		t.Fatalf("content type = %q", ct)
	}
	if cd := rr.Header().Get("Content-Disposition"); !strings.HasPrefix(cd, "inline;") {
		t.Fatalf("content disposition = %q", cd)
	}
	if rr.Body.String() != pdf {
		t.Fatalf("preview body differs: %q", rr.Body.String())
	}

	// Range requests must work for the browser's built-in PDF viewer.
	req = httptest.NewRequest(http.MethodGet,
		"/api/v1/repos/"+repoID+"/preview?path="+urlQuery("/产品说明书.pdf"), nil)
	req.AddCookie(&http.Cookie{Name: "seafile_token", Value: tok})
	req.Header.Set("Range", "bytes=0-4")
	rr = httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusPartialContent || rr.Body.String() != "%PDF-" {
		t.Fatalf("range preview: %d %q", rr.Code, rr.Body.String())
	}
	if cr := rr.Header().Get("Content-Range"); !strings.HasPrefix(cr, "bytes 0-4/") {
		t.Fatalf("content range = %q", cr)
	}
}

func urlQuery(s string) string {
	return strings.ReplaceAll(s, " ", "%20")
}
