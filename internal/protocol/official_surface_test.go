package protocol

// The official desktop client speaks both /api2 and /api/v2.1. These tests pin
// the response shape that the newer prefix depends on, and make sure a
// read-only member is never told the folder is writable.

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"seafile-go/internal/db"
)

func TestV21DirAndLibraryAliases(t *testing.T) {
	h := newHarness(t)
	bob, bobTok := addSecondUser(t, h, "bob@test", "Bob")

	form := url.Values{"name": {"v21-兼容库"}}.Encode()
	rec := h.do("POST", "/api/v2.1/repos/", strings.NewReader(form),
		"application/x-www-form-urlencoded", h.api)
	if rec.Code/100 != 2 {
		t.Fatalf("v2.1 create: %d %s", rec.Code, rec.Body.String())
	}
	var created struct {
		ID string `json:"id"`
	}
	json.Unmarshal(rec.Body.Bytes(), &created)
	if created.ID == "" {
		t.Fatalf("v2.1 create returned no id: %s", rec.Body.String())
	}

	if err := h.meta.UpsertShare(&db.Share{
		RepoID: created.ID, ShareType: "user", TargetID: bob.ID, Permission: db.PermRO,
	}); err != nil {
		t.Fatal(err)
	}

	rec = h.do("GET", "/api/v2.1/repos/", nil, "", bobTok)
	if !strings.Contains(rec.Body.String(), created.ID) ||
		!strings.Contains(rec.Body.String(), `"permission":"r"`) {
		t.Fatalf("v2.1 repo list: %s", rec.Body.String())
	}

	rec = h.do("GET", "/api/v2.1/repos/"+created.ID+"/", nil, "", bobTok)
	for _, field := range []string{`"repo_name":"v21-兼容库"`, `"owner_email":"alice@test"`, `"permission":"r"`} {
		if !strings.Contains(rec.Body.String(), field) {
			t.Fatalf("repo detail missing %s: %s", field, rec.Body.String())
		}
	}
	rec = h.do("GET", "/api2/repos/"+created.ID+"/owner/", nil, "", h.api)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"owner":"alice@test"`) {
		t.Fatalf("repo owner: %d %s", rec.Code, rec.Body.String())
	}

	rec = h.do("GET", "/api/v2.1/repos/"+created.ID+"/dir/?p=/", nil, "", bobTok)
	if rec.Code != http.StatusOK {
		t.Fatalf("v2.1 dir: %d %s", rec.Code, rec.Body.String())
	}
	var dir struct {
		UserPerm   string           `json:"user_perm"`
		DirPerm    string           `json:"dir_perm"`
		Dirents    []map[string]any `json:"dirents"`
		DirentList []map[string]any `json:"dirent_list"`
		ParentDir  string           `json:"parent_dir"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &dir); err != nil {
		t.Fatal(err)
	}
	if dir.UserPerm != "r" || dir.DirPerm != "r" {
		t.Fatalf("read-only member got %q/%q: %s", dir.UserPerm, dir.DirPerm, rec.Body.String())
	}
	if dir.Dirents == nil || dir.DirentList == nil || dir.ParentDir != "/" {
		t.Fatalf("official dirent_list/parent_dir missing: %s", rec.Body.String())
	}

	// A read-only member must not be able to create a directory through the
	// newer prefix either.
	rec = h.do("POST", "/api/v2.1/repos/"+created.ID+"/dir/?p=/",
		strings.NewReader(url.Values{"operation": {"mkdir"}, "p": {"/nope"}}.Encode()),
		"application/x-www-form-urlencoded", bobTok)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("read-only v2.1 mkdir: %d %s", rec.Code, rec.Body.String())
	}
}
