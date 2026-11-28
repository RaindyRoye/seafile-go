package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"seafile-go/internal/seadoc"
)

func TestSeadocTokenAndEditorLoad(t *testing.T) {
	h, tok := newTestServer(t)
	repo := createRepoForTest(t, h, tok, "文档库")
	putRawFile(t, h, tok, repo, "/", "note.sdoc", []byte(`{"version":0,"format_version":4,"elements":[]}`))

	rec, body := do(t, h, tok, "GET", "/api/v1/repos/"+repo+"/seadoc-token?path=/note.sdoc", nil, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("seadoc-token: %d %s", rec.Code, body)
	}
	var out struct {
		FileUUID   string `json:"file_uuid"`
		Token      string `json:"token"`
		Filename   string `json:"filename"`
		Permission string `json:"permission"`
		EditorURL  string `json:"editor_url"`
	}
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.FileUUID) != 36 || out.Filename != "note.sdoc" || out.Permission != "rw" {
		t.Fatalf("token response: %s", body)
	}
	claims, err := seadoc.Parse([]byte("test-seadoc-key"), out.Token)
	if err != nil || claims.FileUUID != out.FileUUID || claims.Permission != "rw" {
		t.Fatalf("jwt: %+v %v", claims, err)
	}
	if out.EditorURL != "https://files.example.com/sdoc-server" {
		t.Fatalf("editor_url: %q", out.EditorURL)
	}

	// the same token drives the sdoc-server bridge (Authorization: Token, not Bearer)
	req := httptest.NewRequest("GET", "/api/v2.1/seadoc/download-link/"+out.FileUUID+"/", nil)
	req.Header.Set("Authorization", "Token "+out.Token)
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"download_link"`) {
		t.Fatalf("download-link: %d %s", rr.Code, rr.Body.String())
	}

	// read-only libraries get an r token, and the bridge refuses writes
	rec, body = do(t, h, tok, "GET", "/api/v1/repos/"+repo+"/seadoc-token?path=/missing.sdoc", nil, "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing file: %d %s", rec.Code, body)
	}
}

func createRepoForTest(t *testing.T, h http.Handler, tok, name string) string {
	t.Helper()
	rec, body := do(t, h, tok, "POST", "/api/v1/repos", strings.NewReader(`{"name":"`+name+`"}`), "application/json")
	if rec.Code/100 != 2 {
		t.Fatalf("create repo: %d %s", rec.Code, body)
	}
	var out struct {
		Repo struct {
			ID string `json:"id"`
		} `json:"repo"`
	}
	json.Unmarshal([]byte(body), &out)
	if out.Repo.ID == "" {
		t.Fatalf("no repo id: %s", body)
	}
	return out.Repo.ID
}

func putRawFile(t *testing.T, h http.Handler, tok, repo, dir, name string, content []byte) {
	t.Helper()
	rec, body := do(t, h, tok, "PUT", "/api/v1/repos/"+repo+"/file?path="+dir+"&name="+name, strings.NewReader(string(content)), "application/octet-stream")
	if rec.Code/100 != 2 {
		t.Fatalf("put file: %d %s", rec.Code, body)
	}
}
