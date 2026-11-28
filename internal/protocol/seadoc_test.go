package protocol

// The SeaDoc bridge is exercised the way sdoc-server uses it: a service JWT
// (no user token), a UUID from file_uuid_map, a signed download link, and a
// multipart save back into the same path.

import (
	"bytes"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"strings"
	"testing"

	"seafile-go/internal/seadoc"
)

func TestSeadocBridge(t *testing.T) {
	h := newHarness(t)
	key := []byte("seadoc-test-key")
	h.srv.SetSeadocKey(string(key))

	repoID := h.createRepo("文档库")
	h.uploadFile(repoID, "note.sdoc", []byte(`{"blocks":[]}`))
	f, err := h.meta.EnsureFileUUID(repoID, "/", "note.sdoc", false)
	if err != nil {
		t.Fatal(err)
	}
	if len(f.UUID) != 36 {
		t.Fatalf("uuid not dashed 36 chars: %q", f.UUID)
	}

	jwtRW := seadoc.Sign(key, seadoc.Claims{FileUUID: f.UUID, Permission: "rw", Username: "alice@test"})
	jwtR := seadoc.Sign(key, seadoc.Claims{FileUUID: f.UUID, Permission: "r", Username: "alice@test"})
	base := "/api/v2.1/seadoc/"

	// unauthenticated and wrong-uuid calls are refused
	if rec := h.do("GET", base+"download-link/"+f.UUID+"/", nil, "", ""); rec.Code != http.StatusForbidden {
		t.Fatalf("no token: %d %s", rec.Code, rec.Body.String())
	}
	if rec := h.do("GET", base+"download-link/"+strings.Repeat("0", 8)+"-0000-0000-0000-000000000000/", nil, "", jwtRW); rec.Code != http.StatusForbidden {
		t.Fatalf("uuid mismatch: %d %s", rec.Code, rec.Body.String())
	}

	// download link points at a signed /seafhttp URL and serves the bytes
	rec := h.do("GET", base+"download-link/"+f.UUID+"/", nil, "", jwtRW)
	if rec.Code != http.StatusOK {
		t.Fatalf("download-link: %d %s", rec.Code, rec.Body.String())
	}
	var dl struct {
		Link string `json:"download_link"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &dl); err != nil || dl.Link == "" {
		t.Fatalf("download-link body: %s", rec.Body.String())
	}
	rec = h.do("GET", dl.Link, nil, "", "")
	if rec.Code != http.StatusOK || rec.Body.String() != `{"blocks":[]}` {
		t.Fatalf("follow download link: %d %q", rec.Code, rec.Body.String())
	}

	// content endpoint mirrors the body
	rec = h.do("GET", base+"content/"+f.UUID+"/", nil, "", jwtRW)
	if rec.Code != http.StatusOK || rec.Body.String() != `{"blocks":[]}` {
		t.Fatalf("content: %d %q", rec.Code, rec.Body.String())
	}

	// upload link exists (sdoc-server asks for it before some saves)
	rec = h.do("GET", base+"upload-link/"+f.UUID+"/", nil, "", jwtRW)
	if rec.Code != http.StatusOK {
		t.Fatalf("upload-link: %d %s", rec.Code, rec.Body.String())
	}
	var ul struct {
		Link string `json:"upload_link"`
	}
	json.Unmarshal(rec.Body.Bytes(), &ul)
	if !strings.Contains(ul.Link, "/update-api/") {
		t.Fatalf("upload_link shape: %q", ul.Link)
	}

	// a read-only service token cannot save
	body, ctype := seadocBody(t, "note.sdoc", []byte(`{"blocks":[{"type":"x"}]}`))
	rec = h.do("POST", base+"upload-file/"+f.UUID+"/", body, ctype, jwtR)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("read-only save: %d %s", rec.Code, rec.Body.String())
	}

	// the editor save lands on the same path, committed through the normal tree
	body, ctype = seadocBody(t, "note.sdoc", []byte(`{"blocks":[{"type":"paragraph","text":"hello"}]}`))
	rec = h.do("POST", base+"upload-file/"+f.UUID+"/", body, ctype, jwtRW)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"success":true`) {
		t.Fatalf("save: %d %s", rec.Code, rec.Body.String())
	}
	rec = h.do("GET", base+"download-link/"+f.UUID+"/", nil, "", jwtRW)
	json.Unmarshal(rec.Body.Bytes(), &dl)
	rec = h.do("GET", dl.Link, nil, "", "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"text":"hello"`) {
		t.Fatalf("server content after save: %d %s", rec.Code, rec.Body.String())
	}

	// editor status callback is acknowledged
	rec = h.do("POST", base+"editor-status-callback/"+f.UUID+"/", strings.NewReader("status=editing"),
		"application/x-www-form-urlencoded", jwtRW)
	if rec.Code != http.StatusOK {
		t.Fatalf("status callback: %d %s", rec.Code, rec.Body.String())
	}

	// the 32-character token form resolves to the same document
	short := strings.ReplaceAll(f.UUID, "-", "")
	jwtShort := seadoc.Sign(key, seadoc.Claims{FileUUID: short, Permission: "rw"})
	rec = h.do("GET", base+"download-link/"+f.UUID+"/", nil, "", jwtShort)
	if rec.Code != http.StatusOK {
		t.Fatalf("32-char uuid: %d %s", rec.Code, rec.Body.String())
	}
}

func seadocBody(t *testing.T, name string, content []byte) (io.Reader, string) {
	t.Helper()
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	fw, err := w.CreateFormFile("file", name)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fw.Write(content); err != nil {
		t.Fatal(err)
	}
	w.WriteField("last_modify_user", "alice@test")
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return &buf, w.FormDataContentType()
}
