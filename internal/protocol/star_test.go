package protocol

// Starred items are consumed by two different clients: the 9.x desktop client
// reads /api/v2.1/starred-items/ (a {starred_item_list} object grouped into
// repos/folders/files) and the file browser toggle still posts to the older
// /api2/starredfiles/ form endpoint. Both must see the same table.

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

func (h *harness) uploadFile(repoID, name string, content []byte) {
	h.t.Helper()
	rec := h.do("GET", "/api2/repos/"+repoID+"/upload-link/?p=/", nil, "", h.api)
	var link string
	if err := json.Unmarshal(rec.Body.Bytes(), &link); err != nil {
		h.t.Fatalf("upload link: %s", rec.Body.String())
	}
	rec = h.doMultipart(link+"?ret-json=true", map[string]string{
		"parent_dir":    "/",
		"last_modify":   time.Now().Format(time.RFC3339),
		"relative_path": "",
	}, "file", name, content)
	if rec.Code != http.StatusOK {
		h.t.Fatalf("upload %s: %d %s", name, rec.Code, rec.Body.String())
	}
}

func TestStarredItems(t *testing.T) {
	h := newHarness(t)
	repoID := h.createRepo("收藏库")
	h.uploadFile(repoID, "photo.txt", bytes.Repeat([]byte("star me\n"), 100))

	// the file browser toggle: form post to the legacy endpoint
	form := url.Values{"repo_id": {repoID}, "p": {"/photo.txt"}}.Encode()
	rec := h.do("POST", "/api2/starredfiles/", strings.NewReader(form),
		"application/x-www-form-urlencoded", h.api)
	if rec.Code != http.StatusCreated {
		t.Fatalf("legacy star: %d %s", rec.Code, rec.Body.String())
	}

	rec = h.do("GET", "/api2/starredfiles/", nil, "", h.api)
	var legacy []struct {
		RepoID string `json:"repo_id"`
		Path   string `json:"path"`
		Dir    bool   `json:"dir"`
		OID    string `json:"oid"`
		Size   int64  `json:"size"`
		Org    int    `json:"org"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &legacy); err != nil {
		t.Fatalf("legacy list: %s", rec.Body.String())
	}
	if len(legacy) != 1 || legacy[0].RepoID != repoID || legacy[0].Path != "/photo.txt" ||
		legacy[0].Dir || legacy[0].OID == "" || legacy[0].Size != 800 || legacy[0].Org != -1 {
		t.Fatalf("legacy list mapped wrong: %+v", legacy)
	}

	// 9.x client POST: JSON repo_id+path, then the grouped listing
	body := `{"repo_id":"` + repoID + `","path":"/docs/"}`
	rec = h.do("POST", "/api/v2.1/starred-items/", strings.NewReader(body), "application/json", h.api)
	if rec.Code != http.StatusNotFound {
		// /docs/ does not exist yet, so this must be rejected, not silently stored
		t.Fatalf("star missing dir: %d %s", rec.Code, rec.Body.String())
	}
	mk := h.do("POST", "/api2/repos/"+repoID+"/dir/?p=/docs", strings.NewReader(url.Values{"operation": {"mkdir"}}.Encode()),
		"application/x-www-form-urlencoded", h.api)
	rec = h.do("POST", "/api/v2.1/starred-items/", strings.NewReader(body), "application/json", h.api)
	if rec.Code != http.StatusOK {
		t.Fatalf("star dir after create (mkdir gave %d): %d %s", mk.Code, rec.Code, rec.Body.String())
	}

	rec = h.do("GET", "/api/v2.1/starred-items/", nil, "", h.api)
	var list struct {
		Items []struct {
			RepoID  string `json:"repo_id"`
			Name    string `json:"obj_name"`
			Path    string `json:"path"`
			IsDir   bool   `json:"is_dir"`
			Deleted bool   `json:"deleted"`
			MTime   string `json:"mtime"`
		} `json:"starred_item_list"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatalf("v2.1 list: %s", rec.Body.String())
	}
	if len(list.Items) != 2 {
		t.Fatalf("expected file+dir, got %+v", list.Items)
	}
	var file, dir bool
	for _, it := range list.Items {
		if it.RepoID != repoID || it.Deleted {
			t.Fatalf("unexpected item: %+v", it)
		}
		if _, err := time.Parse(time.RFC3339, it.MTime); err != nil {
			t.Fatalf("mtime is not ISO: %q", it.MTime)
		}
		switch {
		case it.Path == "/photo.txt":
			file = true
			if it.IsDir || it.Name != "photo.txt" {
				t.Fatalf("file item wrong: %+v", it)
			}
		case it.Path == "/docs/":
			dir = true
			if !it.IsDir || it.Name != "docs" {
				t.Fatalf("dir item wrong: %+v", it)
			}
		default:
			t.Fatalf("unexpected path %q", it.Path)
		}
	}
	if !file || !dir {
		t.Fatalf("missing file or dir: file=%v dir=%v", file, dir)
	}

	// unstar via the 9.x route, then again: the second one is a 404
	rec = h.do("DELETE", "/api/v2.1/starred-items/?repo_id="+repoID+"&path=/photo.txt", nil, "", h.api)
	if rec.Code != http.StatusOK {
		t.Fatalf("unstar: %d %s", rec.Code, rec.Body.String())
	}
	rec = h.do("DELETE", "/api/v2.1/starred-items/?repo_id="+repoID+"&path=/photo.txt", nil, "", h.api)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unstar twice should 404, got %d", rec.Code)
	}

	// dir path without the trailing slash is normalised on delete
	rec = h.do("DELETE", "/api/v2.1/starred-items/?repo_id="+repoID+"&path=/docs", nil, "", h.api)
	if rec.Code != http.StatusOK {
		t.Fatalf("unstar dir: %d %s", rec.Code, rec.Body.String())
	}
	rec = h.do("GET", "/api/v2.1/starred-items/", nil, "", h.api)
	json.Unmarshal(rec.Body.Bytes(), &list)
	if len(list.Items) != 0 {
		t.Fatalf("expected empty list, got %+v", list.Items)
	}
}
