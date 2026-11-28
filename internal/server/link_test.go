package server

// Public share links, exercised the way a recipient would: create the link
// through the API, then fetch the page and the bytes with no credentials at all.

import (
	"bytes"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func linkFixture(t *testing.T, password, permission string) (http.Handler, string, string, string) {
	t.Helper()
	h, tok := newTestServer(t)
	rec, out := do(t, h, tok, http.MethodPost, "/api/v1/repos", bytes.NewReader([]byte(`{"name":"分享"}`)), "application/json")
	if rec.Code/100 != 2 {
		t.Fatalf("create repo: %d %s", rec.Code, out)
	}
	repoID := decode[struct {
		Repo struct {
			ID string `json:"id"`
		} `json:"repo"`
	}](t, out).Repo.ID

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for _, f := range []struct{ name, body string }{{"a.txt", "hello link"}, {"b.txt", "second"}} {
		w, _ := mw.CreateFormFile("file", f.name)
		w.Write([]byte(f.body))
	}
	mw.Close()
	rec, out = do(t, h, tok, http.MethodPost, "/api/v1/repos/"+repoID+"/files", &buf, mw.FormDataContentType())
	if rec.Code/100 != 2 {
		t.Fatalf("upload: %d %s", rec.Code, out)
	}

	body := `{"path":"/a.txt","password":"` + password + `","permission":"` + permission + `"}`
	rec, out = do(t, h, tok, http.MethodPost, "/api/v1/repos/"+repoID+"/links", bytes.NewReader([]byte(body)), "application/json")
	if rec.Code != http.StatusCreated {
		t.Fatalf("create link: %d %s", rec.Code, out)
	}
	link := decode[struct {
		URL  string `json:"url"`
		Link struct {
			Token string `json:"token"`
			Kind  string `json:"kind"`
		} `json:"link"`
	}](t, out)
	return h, tok, link.Link.Token, link.URL
}

func anon(h http.Handler, method, target string, form url.Values) *httptest.ResponseRecorder {
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req := httptest.NewRequest(method, target, body)
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestOpenLinkServesFileWithoutLogin(t *testing.T) {
	h, _, token, u := linkFixture(t, "", "view_download")
	if u != "/f/"+token {
		t.Fatalf("file link url %q, want /f/%s", u, token)
	}
	rec := anon(h, http.MethodGet, "/f/"+token, nil)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "下载文件") {
		t.Fatalf("page: %d %s", rec.Code, rec.Body.String())
	}
	rec = anon(h, http.MethodGet, "/s/"+token+"/raw", nil)
	if rec.Code != 200 || rec.Body.String() != "hello link" {
		t.Fatalf("raw download: %d %q", rec.Code, rec.Body.String())
	}
	if cd := rec.Header().Get("Content-Disposition"); !strings.Contains(cd, "a.txt") {
		t.Fatalf("content disposition: %q", cd)
	}
}

func TestPasswordLinkNeedsThePassword(t *testing.T) {
	h, _, token, _ := linkFixture(t, "OpenSesame1", "view_download")

	rec := anon(h, http.MethodGet, "/f/"+token, nil)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "输入链接密码") {
		t.Fatalf("should ask for the password: %d %s", rec.Code, rec.Body.String())
	}
	// the bytes must not be reachable before the password is entered
	if rec := anon(h, http.MethodGet, "/s/"+token+"/raw", nil); rec.Code != http.StatusForbidden {
		t.Fatalf("raw without password: %d", rec.Code)
	}
	// wrong password keeps the form
	rec = anon(h, http.MethodPost, "/f/"+token, url.Values{"password": {"wrong"}})
	if !strings.Contains(rec.Body.String(), "密码不正确") {
		t.Fatalf("wrong password should be reported: %s", rec.Body.String())
	}
	// right password sets the cookie and redirects
	rec = anon(h, http.MethodPost, "/f/"+token, url.Values{"password": {"OpenSesame1"}})
	if rec.Code != http.StatusFound {
		t.Fatalf("good password should redirect: %d %s", rec.Code, rec.Body.String())
	}
	ck := rec.Result().Cookies()
	if len(ck) == 0 {
		t.Fatal("no auth cookie set")
	}
	req := httptest.NewRequest(http.MethodGet, "/s/"+token+"/raw", nil)
	req.AddCookie(ck[0])
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	if rr.Code != 200 || rr.Body.String() != "hello link" {
		t.Fatalf("download with cookie: %d %q", rr.Code, rr.Body.String())
	}
}

func TestViewOnlyLinkHidesDownload(t *testing.T) {
	h, _, token, _ := linkFixture(t, "", "view_only")
	rec := anon(h, http.MethodGet, "/f/"+token, nil)
	if rec.Code != 200 {
		t.Fatalf("page: %d", rec.Code)
	}
	if rec := anon(h, http.MethodGet, "/s/"+token+"/raw", nil); rec.Code != http.StatusForbidden {
		t.Fatalf("view-only link must not serve bytes: %d", rec.Code)
	}
}

func TestDirectoryLinkListsAndNavigates(t *testing.T) {
	h, tok := newTestServer(t)
	rec, out := do(t, h, tok, http.MethodPost, "/api/v1/repos", bytes.NewReader([]byte(`{"name":"目录分享"}`)), "application/json")
	repoID := decode[struct {
		Repo struct{ ID string } `json:"repo"`
	}](t, out).Repo.ID

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	w, _ := mw.CreateFormFile("file", "root.txt")
	w.Write([]byte("root file"))
	mw.Close()
	do(t, h, tok, http.MethodPost, "/api/v1/repos/"+repoID+"/files?path=/", &buf, mw.FormDataContentType())
	do(t, h, tok, http.MethodPost, "/api/v1/repos/"+repoID+"/mkdir", bytes.NewReader([]byte(`{"path":"/sub"}`)), "application/json")

	rec, out = do(t, h, tok, http.MethodPost, "/api/v1/repos/"+repoID+"/links",
		bytes.NewReader([]byte(`{"path":"/"}`)), "application/json")
	if rec.Code != http.StatusCreated {
		t.Fatalf("dir link: %d %s", rec.Code, out)
	}
	token := decode[struct {
		Link struct{ Token string } `json:"link"`
	}](t, out).Link.Token

	rec = anon(h, http.MethodGet, "/d/"+token, nil)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "root.txt") || !strings.Contains(rec.Body.String(), "sub") {
		t.Fatalf("dir page: %d %s", rec.Code, rec.Body.String())
	}
	if rec := anon(h, http.MethodGet, "/s/"+token+"/raw?p=root.txt", nil); rec.Code != 200 || rec.Body.String() != "root file" {
		t.Fatalf("dir raw: %d %q", rec.Code, rec.Body.String())
	}
	// traversal out of the link root is refused
	if rec := anon(h, http.MethodGet, "/s/"+token+"/raw?p=../../etc/passwd", nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("traversal should be refused: %d", rec.Code)
	}
}

func TestLinkIsRemovable(t *testing.T) {
	h, tok, token, _ := linkFixture(t, "", "view_download")
	repoID := ""
	rec, _ := do(t, h, tok, http.MethodGet, "/api/v1/repos", nil, "")
	if rec.Code != 200 {
		t.Fatalf("list repos: %d", rec.Code)
	}
	// find the library through the API, then delete the link by token
	_, out2 := do(t, h, tok, http.MethodGet, "/api/v1/repos", nil, "")
	list := decode[struct {
		Repos []struct{ ID string } `json:"repos"`
	}](t, out2)
	for _, r := range list.Repos {
		repoID = r.ID
	}
	rec, out := do(t, h, tok, http.MethodDelete, "/api/v1/repos/"+repoID+"/links/"+token, nil, "")
	if rec.Code != 200 {
		t.Fatalf("delete link: %d %s", rec.Code, out)
	}
	if rec := anon(h, http.MethodGet, "/f/"+token, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("deleted link should 404: %d", rec.Code)
	}
}
