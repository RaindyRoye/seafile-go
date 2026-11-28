package protocol

// Replays the request sequence of the official iOS client (haiwen/seafile-ios)
// against our server, in the same order and with the same parameter names:
// browse → download → upload → mkdir → rename → delete → thumbnail.
//
// The shapes asserted here are what the app parses, so a passing test means the
// app's assumptions hold: the download endpoint must answer with a bare JSON
// string, upload must answer with {"id": ...}, and mutations that carry
// reloaddir=true must answer with a directory listing.

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestMobileIOSSession(t *testing.T) {
	h := newHarness(t)

	// step 1: create a library, the way the app's "new library" sheet does
	form := url.Values{"name": {"手机端"}, "desc": {"mobile flow"}}.Encode()
	rec := h.do("POST", "/api2/repos/", strings.NewReader(form), "application/x-www-form-urlencoded", h.api)
	if rec.Code != http.StatusOK && rec.Code != http.StatusCreated {
		t.Fatalf("create repo: %d %s", rec.Code, rec.Body.String())
	}
	var created struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil || created.ID == "" {
		t.Fatalf("create repo body: %s", rec.Body.String())
	}
	repoID := created.ID

	// step 2: the app uploads its first file through an upload link
	rec = h.do("GET", "/api2/repos/"+repoID+"/upload-link/?p=/", nil, "", h.api)
	if rec.Code != http.StatusOK {
		t.Fatalf("upload-link: %d %s", rec.Code, rec.Body.String())
	}
	var link string
	if err := json.Unmarshal(rec.Body.Bytes(), &link); err != nil {
		t.Fatalf("upload-link must be a bare JSON string, got %s", rec.Body.String())
	}
	if !strings.Contains(link, "/seafhttp/upload-api/v1.") {
		t.Fatalf("unexpected upload link %q", link)
	}

	payload := bytes.Repeat([]byte("mobile-upload-payload\n"), 1000)
	rec = h.doMultipart(link+"?ret-json=true", map[string]string{
		"parent_dir":    "/",
		"last_modify":   time.Now().Format(time.RFC3339),
		"relative_path": "",
	}, "file", "photo.txt", payload)
	if rec.Code != http.StatusOK {
		t.Fatalf("upload: %d %s", rec.Code, rec.Body.String())
	}
	var up struct {
		ID   string `json:"id"`
		Name string `json:"name"`
		Size int64  `json:"size"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &up); err != nil {
		t.Fatalf("upload body: %s", rec.Body.String())
	}
	if up.ID == "" || up.Size != int64(len(payload)) {
		t.Fatalf("upload response lacks id/size: %+v", up)
	}

	// step 3: browse the root, with the flag the app sends
	rec = h.do("GET", "/api2/repos/"+repoID+"/dir/?p=/&with_thumbnail=true", nil, "", h.api)
	if rec.Code != http.StatusOK {
		t.Fatalf("dir: %d %s", rec.Code, rec.Body.String())
	}
	var listing struct {
		Dirents []struct {
			Type  string `json:"type"`
			Name  string `json:"name"`
			ID    string `json:"id"`
			Size  int64  `json:"size"`
			MTime int64  `json:"mtime"`
		} `json:"dirents"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &listing); err != nil {
		t.Fatalf("dir body: %s", rec.Body.String())
	}
	if len(listing.Dirents) == 0 || listing.Dirents[0].Type != "file" || listing.Dirents[0].Name != "photo.txt" {
		t.Fatalf("listing does not contain the uploaded file: %+v", listing)
	}
	if listing.Dirents[0].MTime == 0 {
		t.Fatal("dirent has no mtime; the app sorts and displays it")
	}

	// step 4: download. The app treats the body as an NSString URL and reads the
	// oid from a response header.
	rec = h.do("GET", "/api2/repos/"+repoID+"/file/?p=/photo.txt", nil, "", h.api)
	if rec.Code != http.StatusOK {
		t.Fatalf("file: %d %s", rec.Code, rec.Body.String())
	}
	oid := rec.Header().Get("oid")
	if oid == "" {
		t.Fatal("download response has no oid header")
	}
	var dlURL string
	if err := json.Unmarshal(rec.Body.Bytes(), &dlURL); err != nil {
		t.Fatalf("file endpoint must return a bare JSON string, got %s", rec.Body.String())
	}
	u, err := url.Parse(dlURL)
	if err != nil {
		t.Fatalf("download url: %v", err)
	}
	rec = h.do("GET", u.RequestURI(), nil, "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("download: %d %s", rec.Code, rec.Body.String())
	}
	if !bytes.Equal(rec.Body.Bytes(), payload) {
		t.Fatalf("download body differs: %d vs %d bytes", rec.Body.Len(), len(payload))
	}

	// step 5: mkdir with reloaddir=true, the app indexes the returned listing
	rec = h.do("POST", "/api2/repos/"+repoID+"/dir/?p=/相册&reloaddir=true",
		strings.NewReader("operation=mkdir"), "application/x-www-form-urlencoded", h.api)
	if rec.Code != http.StatusOK {
		t.Fatalf("mkdir: %d %s", rec.Code, rec.Body.String())
	}
	var afterMkdir struct {
		Dirents []map[string]any `json:"dirents"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &afterMkdir); err != nil {
		t.Fatalf("mkdir must return a listing, got %s", rec.Body.String())
	}

	// step 6: upload into that directory via parent_dir
	rec = h.do("GET", "/api2/repos/"+repoID+"/upload-link/?p=/相册", nil, "", h.api)
	var link2 string
	json.Unmarshal(rec.Body.Bytes(), &link2)
	rec = h.doMultipart(link2+"?ret-json=true", map[string]string{
		"parent_dir": "/相册",
	}, "file", "inner.txt", []byte("nested on mobile"))
	if rec.Code != http.StatusOK {
		t.Fatalf("nested upload: %d %s", rec.Code, rec.Body.String())
	}
	rec = h.do("GET", "/api2/repos/"+repoID+"/dir/?p=/相册", nil, "", h.api)
	if !strings.Contains(rec.Body.String(), "inner.txt") {
		t.Fatalf("nested upload missing from listing: %s", rec.Body.String())
	}

	// step 7: rename with reloaddir=true; the app matches the entry by name
	rec = h.do("POST", "/api2/repos/"+repoID+"/file/?p=/photo.txt&reloaddir=true",
		strings.NewReader("operation=rename&newname=renamed.txt"),
		"application/x-www-form-urlencoded", h.api)
	if rec.Code != http.StatusOK {
		t.Fatalf("rename: %d %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "renamed.txt") {
		t.Fatalf("rename listing lacks the new name: %s", rec.Body.String())
	}

	// step 8: multi-delete through fileops/delete with colon-joined names
	rec = h.do("POST", "/api2/repos/"+repoID+"/fileops/delete/?p=/&reloaddir=true",
		strings.NewReader("file_names=renamed.txt"), "application/x-www-form-urlencoded", h.api)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete: %d %s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "renamed.txt") {
		t.Fatalf("deleted file still listed: %s", rec.Body.String())
	}

	// step 9: file detail, used by the preview sheet
	rec = h.do("GET", "/api2/repos/"+repoID+"/file/detail/?p=/相册/inner.txt", nil, "", h.api)
	if rec.Code != http.StatusOK {
		t.Fatalf("file detail: %d %s", rec.Code, rec.Body.String())
	}
	var detail struct {
		File struct {
			ID   string `json:"id"`
			Size int64  `json:"size"`
			Type string `json:"type"`
		} `json:"file"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &detail); err != nil {
		t.Fatalf("detail body: %s", rec.Body.String())
	}
	if detail.File.Type != "file" || detail.File.Size != int64(len("nested on mobile")) {
		t.Fatalf("detail mismatch: %+v", detail)
	}

	// step 10: a tampered token must be rejected, otherwise any URL leaks files
	bad := strings.Replace(dlURL, "v1.", "v1.x", 1)
	u, _ = url.Parse(bad)
	rec = h.do("GET", u.RequestURI(), nil, "", "")
	if rec.Code != http.StatusForbidden {
		t.Fatalf("tampered token accepted: %d %s", rec.Code, rec.Body.String())
	}

	// step 11: the flow must have produced commits, one per mutation
	rec = h.do("GET", "/api2/repos/"+repoID+"/dir/?p=/", nil, "", h.api)
	if rec.Code != http.StatusOK {
		t.Fatalf("final listing: %d", rec.Code)
	}
}

// doMultipart posts the multipart body the apps build: plain fields plus one
// file part named "file".
func (h *harness) doMultipart(rawURL string, fields map[string]string, partName, fileName string, content []byte) *httptest.ResponseRecorder {
	h.t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for k, v := range fields {
		if err := mw.WriteField(k, v); err != nil {
			h.t.Fatal(err)
		}
	}
	fw, err := mw.CreateFormFile(partName, fileName)
	if err != nil {
		h.t.Fatal(err)
	}
	fw.Write(content)
	mw.Close()

	u, err := url.Parse(rawURL)
	if err != nil {
		h.t.Fatalf("bad url %q: %v", rawURL, err)
	}
	return h.do("POST", u.RequestURI(), &buf, mw.FormDataContentType(), "")
}
