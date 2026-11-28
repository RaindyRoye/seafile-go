package core

import (
	"path/filepath"
	"strings"
	"testing"

	"seafile-go/internal/store"
)

func fileDir(t *testing.T, st store.Store, repoID string, files map[string]string) string {
	t.Helper()
	var es []Dirent
	for name, content := range files {
		f := &File{BlockIDs: []string{FSObjectDigest([]byte(content))}, Size: int64(len(content))}
		if err := SaveFileObject(st, repoID, f); err != nil {
			t.Fatal(err)
		}
		es = append(es, Dirent{ID: f.ID(), Mode: ModeFile, Name: name, Mtime: 100, Modifier: "alice@test", Size: f.Size})
	}
	id, err := SaveDirObject(st, repoID, &Dir{Entries: es})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func names(t *testing.T, st store.Store, repoID, root string) map[string]string {
	t.Helper()
	d, err := LoadDir(st, repoID, root)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, e := range d.Entries {
		if _, dup := out[e.Name]; dup {
			t.Fatalf("duplicate entry %q in merged tree", e.Name)
		}
		out[e.Name] = e.ID
	}
	return out
}

func TestMergeTreesThreeWay(t *testing.T) {
	st, err := store.NewLocal(filepath.Join(t.TempDir(), "objects"))
	if err != nil {
		t.Fatal(err)
	}
	repo := "r-merge"

	// base: a.txt, keep.txt, gone.txt
	base := fileDir(t, st, repo, map[string]string{"a.txt": "one", "keep.txt": "same", "gone.txt": "bye"})
	// head (server): a.txt changed, gone.txt deleted, new_head.txt added
	head := fileDir(t, st, repo, map[string]string{"a.txt": "server version", "keep.txt": "same", "new_head.txt": "h"})
	// remote (client): a.txt changed differently, gone.txt untouched, new_remote.txt added
	remote := fileDir(t, st, repo, map[string]string{"a.txt": "client version", "keep.txt": "same", "gone.txt": "bye", "new_remote.txt": "r"})

	root, conflict, err := MergeTrees(st, repo, base, head, remote, "bob@test")
	if err != nil {
		t.Fatal(err)
	}
	if !conflict {
		t.Fatal("expected a conflict copy for a.txt")
	}
	got := names(t, st, repo, root)
	if len(got) != 5 {
		t.Fatalf("merged entries = %d (%v)", len(got), got)
	}
	if got["a.txt"] != names(t, st, repo, head)["a.txt"] {
		t.Fatal("original name must keep the server version")
	}
	found := ""
	for name := range got {
		if name != "a.txt" && strings.HasPrefix(name, "a (SFConflict ") {
			found = name
		}
	}
	if found == "" {
		t.Fatalf("no conflict copy of a.txt in %v", got)
	}
	if got[found] != names(t, st, repo, remote)["a.txt"] {
		t.Fatal("conflict copy must hold the client version")
	}
	if _, present := got["gone.txt"]; present {
		t.Fatal("file deleted on the server side and unchanged remotely must stay deleted")
	}
	if _, ok := got["new_head.txt"]; !ok {
		t.Fatal("head addition lost")
	}
	if _, ok := got["new_remote.txt"]; !ok {
		t.Fatal("remote addition lost")
	}
}

func TestMergeTreesRemoteOnlyChangeWins(t *testing.T) {
	st, err := store.NewLocal(filepath.Join(t.TempDir(), "objects"))
	if err != nil {
		t.Fatal(err)
	}
	repo := "r-merge2"
	base := fileDir(t, st, repo, map[string]string{"f.txt": "v1", "other.txt": "o"})
	head := fileDir(t, st, repo, map[string]string{"f.txt": "v1", "other.txt": "o"})
	remote := fileDir(t, st, repo, map[string]string{"f.txt": "v2", "other.txt": "o"})

	root, conflict, err := MergeTrees(st, repo, base, head, remote, "bob")
	if err != nil {
		t.Fatal(err)
	}
	if conflict {
		t.Fatal("a one-sided change must not create a conflict copy")
	}
	got := names(t, st, repo, root)
	if got["f.txt"] != names(t, st, repo, remote)["f.txt"] {
		t.Fatal("remote-only change should win without conflict")
	}
	if len(got) != 2 {
		t.Fatalf("entries = %v", got)
	}
}
