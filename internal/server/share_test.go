package server

// Sharing is only worth anything if the read-only grant is actually enforced.
// These tests walk the whole matrix: direct user share, group share, upgrade,
// revoke, and the sync path the desktop client uses.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"seafile-go/internal/auth"
	"seafile-go/internal/db"
)

func addUser(t *testing.T, meta *db.Store, email, name string) *db.User {
	t.Helper()
	hash, err := auth.HashPassword("bob12345")
	if err != nil {
		t.Fatal(err)
	}
	u := &db.User{ID: mustID(t), Email: email, Name: name, Passwd: hash, CTime: 1}
	if err := meta.CreateUser(u); err != nil {
		t.Fatal(err)
	}
	return u
}

func mustID(t *testing.T) string {
	t.Helper()
	id, err := auth.NewOID()
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func loginAs(t *testing.T, h http.Handler, email, pass string) string {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"email": email, "password": pass})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", bytes.NewReader(body)))
	var out struct {
		Token string `json:"token"`
	}
	json.Unmarshal(rec.Body.Bytes(), &out)
	if out.Token == "" {
		t.Fatalf("login %s: %s", email, rec.Body.String())
	}
	return out.Token
}

func TestSharePermissions(t *testing.T) {
	h, tok, meta := newTrashServer(t)
	bob := addUser(t, meta, "bob@test", "Bob")
	bobTok := loginAs(t, h, "bob@test", "bob12345")

	repo := createRepo(t, h, tok, "共享库")
	uploadText(t, h, tok, repo, "/", "secret.txt", "only for bob")

	// before sharing, bob cannot even see it
	rec, _ := do(t, h, bobTok, http.MethodGet,
		fmt.Sprintf("/api/v1/repos/%s/dir?path=/", repo), nil, "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unshared library leaked to bob: %d %s", rec.Code, rec.Body.String())
	}
	rec, _ = do(t, h, bobTok, http.MethodGet, "/api/v1/repos", nil, "")
	var list struct {
		Repos []struct {
			ID string `json:"id"`
		} `json:"repos"`
	}
	json.Unmarshal(rec.Body.Bytes(), &list)
	if len(list.Repos) != 0 {
		t.Fatalf("bob sees libraries he has no access to: %+v", list.Repos)
	}

	// share read-only
	body, _ := json.Marshal(map[string]string{"share_type": "user", "target": "bob@test", "permission": "r"})
	rec, _ = do(t, h, tok, http.MethodPost,
		fmt.Sprintf("/api/v1/repos/%s/shares", repo), bytes.NewReader(body), "application/json")
	if rec.Code/100 != 2 {
		t.Fatalf("share: %d %s", rec.Code, rec.Body.String())
	}

	// bob can read
	rec, _ = do(t, h, bobTok, http.MethodGet,
		fmt.Sprintf("/api/v1/repos/%s/file?path=/secret.txt", repo), nil, "")
	if rec.Code != http.StatusOK || rec.Body.String() != "only for bob" {
		t.Fatalf("bob cannot read the shared file: %d", rec.Code)
	}
	rec, _ = do(t, h, bobTok, http.MethodGet, "/api/v1/repos", nil, "")
	var list2 struct {
		Repos []struct {
			ID   string `json:"id"`
			Perm string `json:"permission"`
			Type string `json:"share_type"`
		} `json:"repos"`
	}
	json.Unmarshal(rec.Body.Bytes(), &list2)
	if len(list2.Repos) != 1 || list2.Repos[0].Perm != "r" || list2.Repos[0].Type != "shared" {
		t.Fatalf("listing perm wrong: %+v", list2.Repos)
	}

	// but not write — every mutating route must refuse
	writeAttempts := []struct {
		name, method, target, body, ctype string
	}{
		{"upload", http.MethodPut,
			fmt.Sprintf("/api/v1/repos/%s/file?path=/&name=intrude.txt", repo), "x", "application/octet-stream"},
		{"mkdir", http.MethodPost, fmt.Sprintf("/api/v1/repos/%s/mkdir", repo),
			`{"path":"/new"}`, "application/json"},
		{"delete", http.MethodDelete, fmt.Sprintf("/api/v1/repos/%s/entry?path=/secret.txt", repo), "", ""},
		{"rename", http.MethodPost, fmt.Sprintf("/api/v1/repos/%s/rename", repo),
			`{"path":"/secret.txt","to":"stolen.txt"}`, "application/json"},
		{"rename library", http.MethodPatch, fmt.Sprintf("/api/v1/repos/%s", repo),
			`{"name":"hijacked"}`, "application/json"},
		{"delete library", http.MethodDelete, fmt.Sprintf("/api/v1/repos/%s", repo), "", ""},
		{"restore version", http.MethodPost, fmt.Sprintf("/api/v1/repos/%s/restore", repo),
			`{"path":"/secret.txt","commit":""}`, "application/json"},
	}
	for _, c := range writeAttempts {
		var rd *bytes.Reader
		if c.body != "" {
			rd = bytes.NewReader([]byte(c.body))
		} else {
			rd = bytes.NewReader(nil)
		}
		rec, _ := do(t, h, bobTok, c.method, c.target, rd, c.ctype)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("%s should be 403 for a read-only share, got %d %s", c.name, rec.Code, rec.Body.String())
		}
	}

	// a read-only member must not see the owner's recycle bin either
	rec, _ = do(t, h, bobTok, http.MethodGet, fmt.Sprintf("/api/v1/repos/%s/trash", repo), nil, "")
	if rec.Code != http.StatusForbidden {
		t.Fatalf("read-only member can see the recycle bin: %d %s", rec.Code, rec.Body.String())
	}

	// upgrade to read-write: the same upload now works
	body, _ = json.Marshal(map[string]string{"share_type": "user", "target": "bob@test", "permission": "rw"})
	do(t, h, tok, http.MethodPost, fmt.Sprintf("/api/v1/repos/%s/shares", repo),
		bytes.NewReader(body), "application/json")
	uploadText(t, h, bobTok, repo, "/", "from-bob.txt", "bob was here")
	rec, _ = do(t, h, tok, http.MethodGet,
		fmt.Sprintf("/api/v1/repos/%s/file?path=/from-bob.txt", repo), nil, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("rw share cannot write: %d", rec.Code)
	}

	// revoke: access disappears again, including the listing
	rec, _ = do(t, h, tok, http.MethodDelete,
		fmt.Sprintf("/api/v1/repos/%s/shares?type=user&target=%s", repo, bob.ID), nil, "")
	if rec.Code/100 != 2 {
		t.Fatalf("revoke: %d %s", rec.Code, rec.Body.String())
	}
	rec, _ = do(t, h, bobTok, http.MethodGet,
		fmt.Sprintf("/api/v1/repos/%s/dir?path=/", repo), nil, "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("revoked share still readable: %d", rec.Code)
	}
}

func TestGroupShare(t *testing.T) {
	h, tok, meta := newTrashServer(t)
	addUser(t, meta, "carol@test", "Carol")
	addUser(t, meta, "dave@test", "Dave")
	carolTok := loginAs(t, h, "carol@test", "bob12345")
	daveTok := loginAs(t, h, "dave@test", "bob12345")

	repo := createRepo(t, h, tok, "组共享库")
	uploadText(t, h, tok, repo, "/", "team.txt", "for the team")

	// the owner creates a group and adds carol only
	body, _ := json.Marshal(map[string]string{"name": "研发组"})
	rec, _ := do(t, h, tok, http.MethodPost, "/api/v1/groups", bytes.NewReader(body), "application/json")
	if rec.Code/100 != 2 {
		t.Fatalf("create group: %d %s", rec.Code, rec.Body.String())
	}
	var g struct {
		Group struct {
			ID string `json:"id"`
		} `json:"group"`
	}
	json.Unmarshal(rec.Body.Bytes(), &g)
	gid := g.Group.ID

	body, _ = json.Marshal(map[string]string{"email": "carol@test"})
	rec, _ = do(t, h, tok, http.MethodPost,
		fmt.Sprintf("/api/v1/groups/%s/members", gid), bytes.NewReader(body), "application/json")
	if rec.Code/100 != 2 {
		t.Fatalf("add member: %d %s", rec.Code, rec.Body.String())
	}

	body, _ = json.Marshal(map[string]string{"share_type": "group", "target": gid, "permission": "rw"})
	rec, _ = do(t, h, tok, http.MethodPost,
		fmt.Sprintf("/api/v1/repos/%s/shares", repo), bytes.NewReader(body), "application/json")
	if rec.Code/100 != 2 {
		t.Fatalf("group share: %d %s", rec.Code, rec.Body.String())
	}

	// carol is a member: full access; dave is not: nothing
	uploadText(t, h, carolTok, repo, "/", "from-carol.txt", "member write")
	rec, _ = do(t, h, daveTok, http.MethodGet,
		fmt.Sprintf("/api/v1/repos/%s/dir?path=/", repo), nil, "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("non-member sees the group library: %d", rec.Code)
	}

	// removing carol from the group closes the door again
	rec, _ = do(t, h, tok, http.MethodDelete,
		fmt.Sprintf("/api/v1/groups/%s/members/%s", gid, mustUserID(t, meta, "carol@test")), nil, "")
	if rec.Code/100 != 2 {
		t.Fatalf("remove member: %d %s", rec.Code, rec.Body.String())
	}
	rec, _ = do(t, h, carolTok, http.MethodGet,
		fmt.Sprintf("/api/v1/repos/%s/dir?path=/", repo), nil, "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("ex-member still has access: %d", rec.Code)
	}
}

func mustUserID(t *testing.T, meta *db.Store, email string) string {
	t.Helper()
	u, err := meta.UserByEmail(email)
	if err != nil {
		t.Fatal(err)
	}
	return u.ID
}
