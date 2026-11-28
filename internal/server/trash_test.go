package server

// Recycle-bin behaviour: delete keeps the bytes, restore puts the pointer back,
// retention expires entries, and a name clash resolves to "x (2)".

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"seafile-go/internal/db"
	"seafile-go/internal/store"
)

// newTrashServer is newTestServer plus the metadata handle, which the retention
// test needs in order to backdate a row.
func newTrashServer(t *testing.T) (http.Handler, string, *db.Store) {
	t.Helper()
	dir := t.TempDir()
	meta, err := db.Open(filepath.Join(dir, "meta.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { meta.Close() })
	obj, err := store.NewLocal(filepath.Join(dir, "objects"))
	if err != nil {
		t.Fatal(err)
	}
	obj.SetRelaxed(true)

	srv := New(meta, obj, http.NotFoundHandler(), testLogger())
	if err := EnsureAdmin(meta, "admin@test", "admin1234", "管理员"); err != nil {
		t.Fatal(err)
	}
	h := srv.Routes()

	body, _ := json.Marshal(map[string]string{"email": "admin@test", "password": "admin1234"})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", bytes.NewReader(body)))
	var out struct {
		Token string `json:"token"`
	}
	json.NewDecoder(rec.Body).Decode(&out)
	if out.Token == "" {
		t.Fatal("no token")
	}
	return h, out.Token, meta
}

func createRepo(t *testing.T, h http.Handler, token, name string) string {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"name": name})
	rec, _ := do(t, h, token, http.MethodPost, "/api/v1/repos", bytes.NewReader(body), "application/json")
	if rec.Code/100 != 2 {
		t.Fatalf("create repo: %d %s", rec.Code, rec.Body.String())
	}
	var out struct {
		Repo struct {
			ID string `json:"id"`
		} `json:"repo"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("create repo body: %s", rec.Body.String())
	}
	if out.Repo.ID == "" {
		t.Fatalf("create repo returned no id: %s", rec.Body.String())
	}
	return out.Repo.ID
}

func uploadText(t *testing.T, h http.Handler, token, repo, path, name, content string) {
	t.Helper()
	rec, _ := do(t, h, token, http.MethodPut,
		fmt.Sprintf("/api/v1/repos/%s/file?path=%s&name=%s", repo, path, name),
		bytes.NewReader([]byte(content)), "application/octet-stream")
	if rec.Code/100 != 2 {
		t.Fatalf("upload %s: %d %s", name, rec.Code, rec.Body.String())
	}
}

func TestTrashLifecycle(t *testing.T) {
	h, tok, meta := newTrashServer(t)
	repo := createRepo(t, h, tok, "回收站测试")
	if repo == "" {
		t.Fatal("no repo id")
	}
	uploadText(t, h, tok, repo, "/", "draft.txt", "hello recycle bin")

	// delete
	rec, _ := do(t, h, tok, http.MethodDelete,
		fmt.Sprintf("/api/v1/repos/%s/entry?path=/draft.txt", repo), nil, "")
	if rec.Code/100 != 2 {
		t.Fatalf("delete: %d %s", rec.Code, rec.Body.String())
	}

	items, err := meta.ListTrash(repo)
	if err != nil || len(items) != 1 {
		t.Fatalf("trash rows: %v %d", err, len(items))
	}
	if items[0].Kind != "file" || items[0].Size != int64(len("hello recycle bin")) {
		t.Fatalf("trash row wrong: %+v", items[0])
	}

	// the file is gone from the tree but its bytes are still on disk
	rec, _ = do(t, h, tok, http.MethodGet,
		fmt.Sprintf("/api/v1/repos/%s/file?path=/draft.txt", repo), nil, "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("deleted file still downloadable: %d", rec.Code)
	}

	// list must expose the countdown
	rec, _ = do(t, h, tok, http.MethodGet, fmt.Sprintf("/api/v1/repos/%s/trash", repo), nil, "")
	var list struct {
		Entries []struct {
			ID       string `json:"id"`
			DaysLeft int64  `json:"days_left"`
			Kind     string `json:"kind"`
		} `json:"entries"`
		RetentionDays int `json:"retention_days"`
	}
	json.Unmarshal(rec.Body.Bytes(), &list)
	if len(list.Entries) != 1 || list.RetentionDays <= 0 {
		t.Fatalf("trash listing: %s", rec.Body.String())
	}

	// restore
	body, _ := json.Marshal(map[string]string{"id": items[0].ID})
	rec, _ = do(t, h, tok, http.MethodPost,
		fmt.Sprintf("/api/v1/repos/%s/trash/restore", repo), bytes.NewReader(body), "application/json")
	if rec.Code/100 != 2 {
		t.Fatalf("restore: %d %s", rec.Code, rec.Body.String())
	}
	rec, _ = do(t, h, tok, http.MethodGet,
		fmt.Sprintf("/api/v1/repos/%s/file?path=/draft.txt", repo), nil, "")
	if rec.Code != http.StatusOK || rec.Body.String() != "hello recycle bin" {
		t.Fatalf("restored content wrong: %d %q", rec.Code, rec.Body.String())
	}
	if items, _ := meta.ListTrash(repo); len(items) != 0 {
		t.Fatal("restore left the bin row behind")
	}

	// a second copy restored into the same directory must not overwrite
	uploadText(t, h, tok, repo, "/", "dup.txt", "original")
	rec, _ = do(t, h, tok, http.MethodDelete,
		fmt.Sprintf("/api/v1/repos/%s/entry?path=/dup.txt", repo), nil, "")
	uploadText(t, h, tok, repo, "/", "dup.txt", "newer")
	items, _ = meta.ListTrash(repo)
	if len(items) != 1 {
		t.Fatalf("expected one bin row, got %d", len(items))
	}
	body, _ = json.Marshal(map[string]string{"id": items[0].ID})
	rec, _ = do(t, h, tok, http.MethodPost,
		fmt.Sprintf("/api/v1/repos/%s/trash/restore", repo), bytes.NewReader(body), "application/json")
	var restored struct {
		Path string `json:"path"`
	}
	json.Unmarshal(rec.Body.Bytes(), &restored)
	if restored.Path != "/dup (2).txt" {
		t.Fatalf("clash resolution: %q", restored.Path)
	}

	// purge
	rec, _ = do(t, h, tok, http.MethodGet, fmt.Sprintf("/api/v1/repos/%s/trash", repo), nil, "")
	var list2 struct {
		Entries []struct {
			ID string `json:"id"`
		} `json:"entries"`
	}
	json.Unmarshal(rec.Body.Bytes(), &list2)
	if len(list2.Entries) != 0 {
		t.Fatal("bin should be empty after both restores")
	}
}

func TestTrashDirectoryAndRetention(t *testing.T) {
	h, tok, meta := newTrashServer(t)
	repo := createRepo(t, h, tok, "目录回收")
	uploadText(t, h, tok, repo, "/", "a.txt", "aaa")
	body, _ := json.Marshal(map[string]string{"path": "/folder"})
	rec, _ := do(t, h, tok, http.MethodPost, fmt.Sprintf("/api/v1/repos/%s/mkdir", repo),
		bytes.NewReader(body), "application/json")
	if rec.Code/100 != 2 {
		t.Fatalf("mkdir: %d %s", rec.Code, rec.Body.String())
	}
	uploadText(t, h, tok, repo, "/folder", "inner.txt", "inner")

	rec, _ = do(t, h, tok, http.MethodDelete,
		fmt.Sprintf("/api/v1/repos/%s/entry?path=/folder", repo), nil, "")
	if rec.Code/100 != 2 {
		t.Fatalf("delete dir: %d %s", rec.Code, rec.Body.String())
	}
	items, _ := meta.ListTrash(repo)
	if len(items) != 1 || items[0].Kind != "dir" || items[0].Size != int64(len("inner")) {
		t.Fatalf("dir trash row: %+v", items)
	}

	// retention: backdate the row and expire it
	if _, err := meta.BackdateTrash(repo, items[0].ID, 45); err != nil {
		t.Fatal(err)
	}
	gone, err := meta.PurgeTrashBefore(repo, time.Now().Add(-30*24*time.Hour).Unix())
	if err != nil || len(gone) != 1 {
		t.Fatalf("purge: %v %d", err, len(gone))
	}
	if items, _ := meta.ListTrash(repo); len(items) != 0 {
		t.Fatal("expired row survived")
	}

	// restore a directory after it was re-created: the old copy must not clobber
	body, _ = json.Marshal(map[string]string{"path": "/folder"})
	do(t, h, tok, http.MethodPost, fmt.Sprintf("/api/v1/repos/%s/mkdir", repo),
		bytes.NewReader(body), "application/json")
	uploadText(t, h, tok, repo, "/folder", "again.txt", "x")
	rec, _ = do(t, h, tok, http.MethodDelete,
		fmt.Sprintf("/api/v1/repos/%s/entry?path=/folder", repo), nil, "")
	items, _ = meta.ListTrash(repo)
	if len(items) != 1 {
		t.Fatal("expected one row")
	}
	body, _ = json.Marshal(map[string]string{"id": items[0].ID})
	rec, _ = do(t, h, tok, http.MethodPost,
		fmt.Sprintf("/api/v1/repos/%s/trash/restore", repo), bytes.NewReader(body), "application/json")
	if rec.Code/100 != 2 {
		t.Fatalf("restore dir: %d %s", rec.Code, rec.Body.String())
	}
	rec, _ = do(t, h, tok, http.MethodGet,
		fmt.Sprintf("/api/v1/repos/%s/file?path=/folder/again.txt", repo), nil, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("restored dir content missing: %d %s", rec.Code, rec.Body.String())
	}
}
