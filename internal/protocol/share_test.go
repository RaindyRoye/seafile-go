package protocol

// The desktop client discovers rights through download-info and permission-check,
// and it will still try to push if we let it. A read-only share must answer "r"
// in both places and refuse every write route.

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"seafile-go/internal/auth"
	"seafile-go/internal/db"
)

func addSecondUser(t *testing.T, h *harness, email, name string) (*db.User, string) {
	t.Helper()
	hash, err := auth.HashPassword("bob12345")
	if err != nil {
		t.Fatal(err)
	}
	id, err := auth.NewOID()
	if err != nil {
		t.Fatal(err)
	}
	u := &db.User{ID: id, Email: email, Name: name, Passwd: hash, CTime: 1}
	if err := h.meta.CreateUser(u); err != nil {
		t.Fatal(err)
	}
	form := url.Values{"username": {email}, "password": {"bob12345"}}.Encode()
	rec := h.do("POST", "/api2/auth-token/", strings.NewReader(form), "application/x-www-form-urlencoded", "")
	var tok struct {
		Token string `json:"token"`
	}
	json.Unmarshal(rec.Body.Bytes(), &tok)
	if tok.Token == "" {
		t.Fatalf("auth-token for %s: %s", email, rec.Body.String())
	}
	return u, tok.Token
}

func TestReadOnlyShareOnSyncProtocol(t *testing.T) {
	h := newHarness(t)
	bob, bobTok := addSecondUser(t, h, "bob@test", "Bob")

	// alice creates a library and puts one file in it
	form := url.Values{"name": {"只读共享"}}.Encode()
	rec := h.do("POST", "/api2/repos/", strings.NewReader(form), "application/x-www-form-urlencoded", h.api)
	var created struct {
		ID   string `json:"id"`
		Head string `json:"head_commit_id"`
	}
	json.Unmarshal(rec.Body.Bytes(), &created)
	repoID := created.ID
	if repoID == "" {
		t.Fatalf("create: %s", rec.Body.String())
	}

	// bob has nothing yet
	rec = h.do("GET", "/api2/repos/", nil, "", bobTok)
	if strings.Contains(rec.Body.String(), repoID) {
		t.Fatal("unshared library visible to bob")
	}
	rec = h.do("GET", "/api2/repos/"+repoID+"/download-info/", nil, "", bobTok)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("download-info without a share: %d %s", rec.Code, rec.Body.String())
	}

	// share read-only
	if err := h.meta.UpsertShare(&db.Share{RepoID: repoID, ShareType: "user", TargetID: bob.ID, Permission: db.PermRO}); err != nil {
		t.Fatal(err)
	}

	// now bob sees it, with permission "r" in the listing and in download-info
	rec = h.do("GET", "/api2/repos/", nil, "", bobTok)
	var list []map[string]any
	json.Unmarshal(rec.Body.Bytes(), &list)
	found := false
	for _, item := range list {
		if item["id"] == repoID {
			found = true
			if item["permission"] != "r" {
				t.Fatalf("listing permission should be r, got %v", item["permission"])
			}
		}
	}
	if !found {
		t.Fatalf("shared library missing from bob's listing: %s", rec.Body.String())
	}

	rec = h.do("GET", "/api2/repos/"+repoID+"/download-info/", nil, "", bobTok)
	if rec.Code != http.StatusOK {
		t.Fatalf("download-info: %d %s", rec.Code, rec.Body.String())
	}
	w := map[string]any{}
	json.Unmarshal(rec.Body.Bytes(), &w)
	if w["permission"] != "r" {
		t.Fatalf("download-info permission should be r, got %v", w["permission"])
	}

	// permission-check agrees
	rec = h.do("GET", "/seafhttp/repo/"+repoID+"/permission-check", nil, "", bobTok)
	if !strings.Contains(rec.Body.String(), `"r"`) {
		t.Fatalf("permission-check: %s", rec.Body.String())
	}

	// writes are refused: branch update, commit push, block push, recv-fs,
	// and the upload link the mobile apps use
	writes := []struct {
		name, method, path, body, ctype string
	}{
		{"update-branch", "PUT", "/seafhttp/repo/" + repoID + "/commit/HEAD/?head=" + strings.Repeat("0", 40), "", ""},
		{"put-commit", "PUT", "/seafhttp/repo/" + repoID + "/commit/" + strings.Repeat("a", 40), `{"root_id":"x"}`, "application/json"},
		{"put-block", "PUT", "/seafhttp/repo/" + repoID + "/block/" + strings.Repeat("b", 40), "bytes", "application/octet-stream"},
		{"recv-fs", "POST", "/seafhttp/repo/" + repoID + "/recv-fs", "", "application/octet-stream"},
		{"upload-link", "GET", "/api2/repos/" + repoID + "/upload-link/?p=/", "", ""},
	}
	for _, c := range writes {
		var body *strings.Reader
		if c.body == "" {
			body = strings.NewReader("")
		} else {
			body = strings.NewReader(c.body)
		}
		rec := h.do(c.method, c.path, body, c.ctype, bobTok)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("%s should be 403 on a read-only share, got %d %s", c.name, rec.Code, rec.Body.String())
		}
	}

	// reads still work: the head commit is visible
	rec = h.do("GET", "/seafhttp/repo/"+repoID+"/commit/HEAD", nil, "", bobTok)
	if rec.Code != http.StatusOK {
		t.Fatalf("read of head commit failed: %d", rec.Code)
	}
}
