package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"testing"
)

// An admin must be able to inspect every library without having those foreign
// libraries silently injected into the normal "shared with me" sidebar. Writes
// require a real share, not the admin flag.
func TestAdminAllReposAreReadOnlyByDefault(t *testing.T) {
	h, adminTok, meta := newTrashServer(t)
	addUser(t, meta, "bob@test", "Bob")
	bobTok := loginAs(t, h, "bob@test", "bob12345")

	repo := createRepo(t, h, bobTok, "Bob 的私有库")
	uploadText(t, h, bobTok, repo, "/", "private.txt", "bob only")

	// Only administrators may open the all-library console endpoint.
	rec, body := do(t, h, bobTok, http.MethodGet, "/api/v1/admin/repos", nil, "")
	if rec.Code != http.StatusForbidden {
		t.Fatalf("non-admin reached admin list: %d %s", rec.Code, body)
	}

	// The normal endpoint must not leak another user's library to the admin.
	rec, body = do(t, h, adminTok, http.MethodGet, "/api/v1/repos", nil, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("admin normal list: %d %s", rec.Code, body)
	}
	list := decode[struct {
		Repos []struct {
			ID string `json:"id"`
		} `json:"repos"`
	}](t, body)
	for _, r := range list.Repos {
		if r.ID == repo {
			t.Fatalf("foreign library leaked into the normal list: %s", body)
		}
	}

	// The dedicated admin view sees it, labelled admin-view/read-only.
	rec, body = do(t, h, adminTok, http.MethodGet, "/api/v1/admin/repos", nil, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("admin all list: %d %s", rec.Code, body)
	}
	all := decode[struct {
		Repos []struct {
			ID         string `json:"id"`
			OwnerName  string `json:"owner_name"`
			Permission string `json:"permission"`
			ShareType  string `json:"share_type"`
			AdminView  bool   `json:"admin_view"`
		} `json:"repos"`
	}](t, body)
	if len(all.Repos) != 1 || all.Repos[0].ID != repo {
		t.Fatalf("admin all list = %+v", all.Repos)
	}
	ar := all.Repos[0]
	if ar.Permission != "r" || ar.ShareType != "admin" || !ar.AdminView || ar.OwnerName != "Bob" {
		t.Fatalf("foreign repo should be admin read-only: %+v", ar)
	}

	// Reading works, writing is rejected until the owner shares write access.
	rec, body = do(t, h, adminTok, http.MethodGet, "/api/v1/repos/"+repo+"/dir?path=/", nil, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("admin read foreign repo: %d %s", rec.Code, body)
	}
	rec, body = do(t, h, adminTok, http.MethodPut,
		"/api/v1/repos/"+repo+"/file?path=/&name=admin-added.txt",
		bytes.NewReader([]byte("should fail")), "application/octet-stream")
	if rec.Code != http.StatusForbidden {
		t.Fatalf("admin write should be forbidden: %d %s", rec.Code, body)
	}

	// Bob explicitly grants rw; now the admin gets a normal shared rw entry and
	// the write gate opens.
	shareBody, _ := json.Marshal(map[string]string{
		"share_type": "user", "target": "admin@test", "permission": "rw",
	})
	rec, body = do(t, h, bobTok, http.MethodPost, "/api/v1/repos/"+repo+"/shares",
		bytes.NewReader(shareBody), "application/json")
	if rec.Code != http.StatusOK {
		t.Fatalf("share to admin: %d %s", rec.Code, body)
	}
	rec, body = do(t, h, adminTok, http.MethodGet, "/api/v1/repos", nil, "")
	visible := decode[struct {
		Repos []struct {
			ID         string `json:"id"`
			Permission string `json:"permission"`
		} `json:"repos"`
	}](t, body)
	found := false
	for _, r := range visible.Repos {
		if r.ID == repo && r.Permission == "rw" {
			found = true
		}
	}
	if !found {
		t.Fatalf("explicitly shared repo missing from normal list: %s", body)
	}
	rec, body = do(t, h, adminTok, http.MethodPut,
		"/api/v1/repos/"+repo+"/file?path=/&name=admin-added.txt",
		bytes.NewReader([]byte("explicitly shared")), "application/octet-stream")
	if rec.Code/100 != 2 {
		t.Fatalf("admin write after explicit share: %d %s", rec.Code, body)
	}
}
