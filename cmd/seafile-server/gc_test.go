package main

// gc must free exactly the unreachable objects: superseded uploads and manual
// orphans go, while live files, version history and the recycle bin stay.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"seafile-go/internal/core"
	"seafile-go/internal/db"
	"seafile-go/internal/server"
	"seafile-go/internal/store"
)

func quietLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func TestGCKeepsReachableObjects(t *testing.T) {
	dir := t.TempDir()

	meta, err := db.Open(filepath.Join(dir, "meta.db"))
	if err != nil {
		t.Fatal(err)
	}
	obj, err := store.NewLocal(filepath.Join(dir, "objects"))
	if err != nil {
		t.Fatal(err)
	}
	obj.SetRelaxed(true)

	srv := server.New(meta, obj, http.NotFoundHandler(), quietLogger())
	if err := server.EnsureAdmin(meta, "admin@test", "admin1234", "管理员"); err != nil {
		t.Fatal(err)
	}
	h := srv.Routes()

	body, _ := json.Marshal(map[string]string{"email": "admin@test", "password": "admin1234"})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", bytes.NewReader(body)))
	var login struct {
		Token string `json:"token"`
	}
	json.Unmarshal(rec.Body.Bytes(), &login)
	if login.Token == "" {
		t.Fatal("no token")
	}

	body, _ = json.Marshal(map[string]string{"name": "gc测试"})
	rec = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/repos", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+login.Token)
	h.ServeHTTP(rec, req)
	var created struct {
		Repo struct {
			ID   string `json:"id"`
			Head string `json:"head"`
		} `json:"repo"`
	}
	json.Unmarshal(rec.Body.Bytes(), &created)
	repoID := created.Repo.ID
	if repoID == "" {
		t.Fatalf("create repo: %s", rec.Body.String())
	}

	upload := func(name string, content []byte) {
		req := httptest.NewRequest(http.MethodPut,
			fmt.Sprintf("/api/v1/repos/%s/file?path=/&name=%s", repoID, name),
			bytes.NewReader(content))
		req.Header.Set("Authorization", "Bearer "+login.Token)
		req.Header.Set("Content-Type", "application/octet-stream")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code/100 != 2 {
			t.Fatalf("upload %s: %d %s", name, rec.Code, rec.Body.String())
		}
	}

	keep := bytes.Repeat([]byte("keep this block alive\n"), 2000)
	drop := bytes.Repeat([]byte("drop this later\n"), 1000)
	upload("keep.txt", keep)
	upload("drop.txt", drop)

	// delete one file: its objects must survive inside the recycle bin
	req = httptest.NewRequest(http.MethodDelete,
		fmt.Sprintf("/api/v1/repos/%s/entry?path=/drop.txt", repoID), nil)
	req.Header.Set("Authorization", "Bearer "+login.Token)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code/100 != 2 {
		t.Fatalf("delete: %d %s", rec.Code, rec.Body.String())
	}
	trash, err := meta.ListTrash(repoID)
	if err != nil || len(trash) != 1 {
		t.Fatalf("trash: %v %d", err, len(trash))
	}
	trashFileID := trash[0].ObjID

	keepFile, err := core.LoadFile(obj, repoID, keepFileID(t, obj, repoID, keep))
	if err != nil {
		t.Fatal(err)
	}

	// two orphans no commit can reach: one block, one file object
	orphanBlock := "1111111111111111111111111111111111111111"
	if err := obj.Put(store.Blocks, repoID, orphanBlock, []byte("orphan block")); err != nil {
		t.Fatal(err)
	}
	orphan := &core.File{BlockIDs: []string{orphanBlock}, Size: 12, Version: 1}
	if err := core.SaveFileObject(obj, repoID, orphan); err != nil {
		t.Fatal(err)
	}

	meta.Close()

	if err := cmdGC([]string{"--data", dir, "--min-age", "1ns"}); err != nil {
		t.Fatalf("gc: %v", err)
	}

	// reopen and inspect
	obj2, err := store.NewLocal(filepath.Join(dir, "objects"))
	if err != nil {
		t.Fatal(err)
	}
	if has, _ := obj2.Has(store.Blocks, repoID, orphanBlock); has {
		t.Fatal("orphan block survived gc")
	}
	if has, _ := obj2.Has(store.Fs, repoID, orphan.ID()); has {
		t.Fatal("orphan file object survived gc")
	}
	if has, _ := obj2.Has(store.Fs, repoID, trashFileID); !has {
		t.Fatal("gc freed an object the recycle bin still points at")
	}
	for _, b := range keepFile.BlockIDs {
		if has, _ := obj2.Has(store.Blocks, repoID, b); !has {
			t.Fatal("gc freed a live block")
		}
	}
}

func keepFileID(t *testing.T, obj *store.Local, repoID string, content []byte) string {
	t.Helper()
	f, err := core.WriteFile(obj, repoID, bytes.NewReader(content))
	if err != nil {
		t.Fatal(err)
	}
	return f.ID()
}

func TestGCTwiceIsIdempotent(t *testing.T) {
	dir := t.TempDir()
	meta, err := db.Open(filepath.Join(dir, "meta.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer meta.Close()

	if err := cmdGC([]string{"--data", dir, "--dry-run"}); err != nil {
		t.Fatalf("dry run on an empty store: %v", err)
	}
	if err := cmdGC([]string{"--data", dir, "--dry-run"}); err != nil {
		t.Fatalf("second dry run: %v", err)
	}
}
