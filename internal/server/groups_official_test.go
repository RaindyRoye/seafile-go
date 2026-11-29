package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

type createdGroup struct {
	ID      int64    `json:"id"`
	Name    string   `json:"name"`
	Owner   string   `json:"owner"`
	Admins  []string `json:"admins"`
	Created string   `json:"created_at"`
}

func createOfficialGroup(t *testing.T, h http.Handler, tok, name string) createdGroup {
	t.Helper()
	rec, body := do(t, h, tok, http.MethodPost, "/api2/groups",
		bytes.NewReader([]byte(`{"name":"`+name+`"}`)), "application/json")
	if rec.Code != http.StatusCreated {
		t.Fatalf("create group: %d %s", rec.Code, body)
	}
	return decode[createdGroup](t, body)
}

func TestOfficialGroupAPI(t *testing.T) {
	h, tok, meta := newTrashServer(t)
	addUser(t, meta, "bob@test", "Bob")
	bobTok := loginAs(t, h, "bob@test", "bob12345")
	addUser(t, meta, "charlie@test", "Charlie")
	charlieTok := loginAs(t, h, "charlie@test", "bob12345")

	g := createOfficialGroup(t, h, tok, "研发组")
	if g.ID <= 0 || g.Owner != "admin@test" || g.Created == "" {
		t.Fatalf("group shape wrong: %+v", g)
	}
	if len(g.Admins) != 1 || g.Admins[0] != "admin@test" {
		t.Fatalf("owner should be the implicit admin: %+v", g.Admins)
	}

	// The same list is reachable through both official prefixes.
	rec, body := do(t, h, tok, http.MethodGet, "/api/v2.1/groups", nil, "")
	if rec.Code != http.StatusOK || !strings.Contains(body, "研发组") {
		t.Fatalf("v2.1 list: %d %s", rec.Code, body)
	}

	// A non-member cannot read the group.
	rec, _ = do(t, h, charlieTok, http.MethodGet, fmt.Sprintf("/api/v2.1/groups/%d", g.ID), nil, "")
	if rec.Code != http.StatusForbidden {
		t.Fatalf("outsider read group: %d", rec.Code)
	}

	// Owner adds Bob; Bob is a plain member and cannot rename or add others.
	rec, body = do(t, h, tok, http.MethodPost, fmt.Sprintf("/api/v2.1/groups/%d/members", g.ID),
		bytes.NewReader([]byte(`{"email":"bob@test"}`)), "application/json")
	if rec.Code != http.StatusOK || !strings.Contains(body, `"is_admin":false`) {
		t.Fatalf("add bob: %d %s", rec.Code, body)
	}
	rec, _ = do(t, h, bobTok, http.MethodPut, fmt.Sprintf("/api/v2.1/groups/%d", g.ID),
		bytes.NewReader([]byte(`{"name":"hijack"}`)), "application/json")
	if rec.Code != http.StatusForbidden {
		t.Fatalf("member renamed group: %d", rec.Code)
	}
	rec, _ = do(t, h, bobTok, http.MethodPut, fmt.Sprintf("/api/v2.1/groups/%d/members/bob@test", g.ID),
		bytes.NewReader([]byte(`{"is_admin":"true"}`)), "application/json")
	if rec.Code != http.StatusForbidden {
		t.Fatalf("member promoted himself: %d", rec.Code)
	}

	// Owner promotes Bob. Now Bob can add Charlie and create a group library.
	rec, body = do(t, h, tok, http.MethodPut, fmt.Sprintf("/api/v2.1/groups/%d/members/bob@test", g.ID),
		bytes.NewReader([]byte(`{"is_admin":"true"}`)), "application/json")
	if rec.Code != http.StatusOK || !strings.Contains(body, `"is_admin":true`) {
		t.Fatalf("promote bob: %d %s", rec.Code, body)
	}
	rec, _ = do(t, h, bobTok, http.MethodPost, fmt.Sprintf("/api/v2.1/groups/%d/members", g.ID),
		bytes.NewReader([]byte(`{"email":"charlie@test"}`)), "application/json")
	if rec.Code != http.StatusOK {
		t.Fatalf("group admin could not add member: %d", rec.Code)
	}

	rec, body = do(t, h, bobTok, http.MethodPost, fmt.Sprintf("/api/v2.1/groups/%d/libraries", g.ID),
		bytes.NewReader([]byte(`{"repo_name":"团队资料","permission":"r"}`)), "application/json")
	if rec.Code != http.StatusOK {
		t.Fatalf("create group library: %d %s", rec.Code, body)
	}
	groupRepo := decode[struct {
		ID   string `json:"id"`
		Perm string `json:"permission"`
	}](t, body)
	if groupRepo.ID == "" || groupRepo.Perm != "r" {
		t.Fatalf("group library shape: %s", body)
	}

	// Charlie, as a member, sees the library through the group endpoint and
	// through the ordinary repo list with read-only permission.
	for _, target := range []string{
		fmt.Sprintf("/api/v2.1/groups/%d/libraries", g.ID),
		"/api2/groups/" + fmt.Sprint(g.ID) + "/repos",
	} {
		rec, body = do(t, h, charlieTok, http.MethodGet, target, nil, "")
		if rec.Code != http.StatusOK || !strings.Contains(body, groupRepo.ID) {
			t.Fatalf("group repo list %s: %d %s", target, rec.Code, body)
		}
	}
	rec, body = do(t, h, charlieTok, http.MethodGet, "/api/v1/repos", nil, "")
	if rec.Code != http.StatusOK || !strings.Contains(body, groupRepo.ID) {
		t.Fatalf("repo list for member: %d %s", rec.Code, body)
	}

	// Rename and transfer ownership.
	rec, body = do(t, h, tok, http.MethodPut, fmt.Sprintf("/api/v2.1/groups/%d", g.ID),
		bytes.NewReader([]byte(`{"name":"研发一组","owner":"bob@test"}`)), "application/json")
	if rec.Code != http.StatusOK || !strings.Contains(body, `"owner":"bob@test"`) {
		t.Fatalf("rename/transfer: %d %s", rec.Code, body)
	}
	rec, body = do(t, h, tok, http.MethodGet, fmt.Sprintf("/api2/groups/%d/", g.ID), nil, "")
	if rec.Code != http.StatusOK || !strings.Contains(body, "研发一组") {
		t.Fatalf("detail after transfer: %d %s", rec.Code, body)
	}

	// Removing the owner is refused; removing a normal member is allowed.
	rec, _ = do(t, h, bobTok, http.MethodDelete, fmt.Sprintf("/api/v2.1/groups/%d/members/bob@test", g.ID), nil, "")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("owner left group: %d", rec.Code)
	}
	rec, _ = do(t, h, bobTok, http.MethodDelete, fmt.Sprintf("/api/v2.1/groups/%d/members/charlie@test", g.ID), nil, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("remove member: %d", rec.Code)
	}

	// Dismissing the group revokes the group share too.
	rec, body = do(t, h, bobTok, http.MethodDelete, fmt.Sprintf("/api/v2.1/groups/%d", g.ID), nil, "")
	if rec.Code != http.StatusOK || !strings.Contains(body, `"success":true`) {
		t.Fatalf("delete group: %d %s", rec.Code, body)
	}
	rec, _ = do(t, h, charlieTok, http.MethodGet, "/api/v1/repos", nil, "")
	if strings.Contains(rec.Body.String(), groupRepo.ID) {
		t.Fatalf("group share survived group deletion: %s", rec.Body.String())
	}
	rec, _ = do(t, h, tok, http.MethodGet, fmt.Sprintf("/api2/groups/%d/", g.ID), nil, "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("deleted group still visible: %d", rec.Code)
	}
}

func TestUnknownAPIPathIsJSON404(t *testing.T) {
	h, tok, _ := newTrashServer(t)
	rec, body := do(t, h, tok, http.MethodGet, "/api2/groups-not-real", nil, "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown api path: %d %s", rec.Code, body)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "application/json") {
		t.Fatalf("unknown api path returned %q, not JSON", ct)
	}
	var e map[string]any
	if err := json.Unmarshal([]byte(body), &e); err != nil || e["error"] == nil {
		t.Fatalf("bad error body: %q", body)
	}
}
