package server

import (
	"bytes"
	"net/http"
	"testing"
)

func TestSearchFindsNestedFilesAndPaths(t *testing.T) {
	h, tok := newTestServer(t)

	rec, out := do(t, h, tok, http.MethodPost, "/api/v1/repos",
		bytes.NewReader([]byte(`{"name":"设计库"}`)), "application/json")
	if rec.Code/100 != 2 {
		t.Fatalf("create repo: %d %s", rec.Code, out)
	}
	repoID := decode[struct {
		Repo struct{ ID string } `json:"repo"`
	}](t, out).Repo.ID

	rec, out = do(t, h, tok, http.MethodPost, "/api/v1/repos/"+repoID+"/mkdir",
		bytes.NewReader([]byte(`{"path":"/文档/2026"}`)), "application/json")
	if rec.Code/100 != 2 {
		t.Fatalf("mkdir: %d %s", rec.Code, out)
	}
	rec, out = do(t, h, tok, http.MethodPut,
		"/api/v1/repos/"+repoID+"/file?path=/文档/2026&name=产品手册.pdf",
		bytes.NewReader([]byte("pdf bytes")), "application/octet-stream")
	if rec.Code/100 != 2 {
		t.Fatalf("upload: %d %s", rec.Code, out)
	}

	rec, out = do(t, h, tok, http.MethodGet, "/api/v1/search?q=%E6%89%8B%E5%86%8C", nil, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("search name: %d %s", rec.Code, out)
	}
	got := decode[struct {
		Count   int `json:"count"`
		Results []struct {
			RepoID   string `json:"repo_id"`
			RepoName string `json:"repo_name"`
			Path     string `json:"path"`
			Name     string `json:"name"`
			IsDir    bool   `json:"is_dir"`
		} `json:"results"`
	}](t, out)
	if got.Count != 1 || len(got.Results) != 1 {
		t.Fatalf("results: %+v", got)
	}
	r := got.Results[0]
	if r.RepoID != repoID || r.RepoName != "设计库" || r.Path != "/文档/2026/产品手册.pdf" || r.Name != "产品手册.pdf" || r.IsDir {
		t.Fatalf("hit: %+v", r)
	}

	// A directory name is searchable too, and the path is returned without a
	// trailing slash so the web UI can navigate to it directly.
	rec, out = do(t, h, tok, http.MethodGet, "/api/v1/search?q=2026", nil, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("search dir: %d %s", rec.Code, out)
	}
	dir := decode[struct {
		Results []struct {
			Path  string `json:"path"`
			Name  string `json:"name"`
			IsDir bool   `json:"is_dir"`
		} `json:"results"`
	}](t, out)
	found := false
	for _, h := range dir.Results {
		if h.Path == "/文档/2026" && h.IsDir {
			found = true
		}
	}
	if !found {
		t.Fatalf("dir hit: %+v", dir)
	}

	if rec, _ := do(t, h, tok, http.MethodGet, "/api/v1/search?q=", nil, ""); rec.Code != http.StatusBadRequest {
		t.Fatalf("empty query should be 400, got %d", rec.Code)
	}
}
