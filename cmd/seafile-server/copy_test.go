package main

// The object copy is the one step a migration repeats: warm run, delta run,
// recovery run. It must be idempotent and must never leave a short file that a
// later run would mistake for a complete object.

import (
	"os"
	"path/filepath"
	"testing"

	"seafile-go/internal/core"
	"seafile-go/internal/store"
)

func buildSource(t *testing.T) (root, repoID string, ids map[string][]byte) {
	t.Helper()
	root = t.TempDir()
	st, err := store.NewLocal(filepath.Join(root, "objects"))
	if err != nil {
		t.Fatal(err)
	}
	st.SetRelaxed(true)

	repoID = "abcdefgh-0000-0000-0000-000000000001"
	tr := &core.Tree{St: st, RepoID: repoID}
	d := &core.Dir{Entries: []core.Dirent{
		{ID: "1111111111111111111111111111111111111111", Mode: core.ModeFile, Name: "a.txt", Mtime: 1, Size: 5, IsRegular: true},
	}}
	dirID, err := core.SaveDirObject(st, repoID, d)
	if err != nil {
		t.Fatal(err)
	}
	f := &core.File{Size: 5, BlockIDs: []string{"2222222222222222222222222222222222222222"}}
	if err := core.SaveFileObject(st, repoID, f); err != nil {
		t.Fatal(err)
	}
	if err := core.SaveBlock(st, repoID, "2222222222222222222222222222222222222222", []byte("hello")); err != nil {
		t.Fatal(err)
	}
	_ = dirID
	c := core.NewCommit(dirID, repoID, "tester", "tester", "init", 1, "", "repo", "")
	commitID := c.ComputeID()
	if err := core.SaveCommit(st, c); err != nil {
		t.Fatal(err)
	}
	_ = tr
	_ = f.ID()

	return root, repoID, map[string][]byte{
		"blocks/" + repoID + "/22/22222222222222222222222222222222222222": []byte("hello"),
		"commits/" + repoID + "/" + commitID[:2] + "/" + commitID[2:]:     coreCommitBytes(c),
	}
}

func coreCommitBytes(c *core.Commit) []byte { return c.Marshal() }

func TestCopyObjectsIdempotentAndResumable(t *testing.T) {
	srcRoot, repoID, want := buildSource(t)
	dst := filepath.Join(t.TempDir(), "objects")

	args := []string{"--from", filepath.Join(srcRoot, "objects"), "--to", dst, "--jobs", "2"}
	if err := cmdCopyObjects(args); err != nil {
		t.Fatalf("first copy: %v", err)
	}
	for rel, content := range want {
		got, err := os.ReadFile(filepath.Join(dst, rel))
		if err != nil {
			t.Fatalf("%s missing after copy: %v", rel, err)
		}
		if string(got) != string(content) {
			t.Fatalf("%s content differs", rel)
		}
	}

	// second run: everything skipped, nothing rewritten
	st1, _ := os.Stat(filepath.Join(dst, "blocks", repoID, "22", "22222222222222222222222222222222222222"))
	if err := cmdCopyObjects(args); err != nil {
		t.Fatalf("second copy: %v", err)
	}
	st2, _ := os.Stat(filepath.Join(dst, "blocks", repoID, "22", "22222222222222222222222222222222222222"))
	if !st1.ModTime().Equal(st2.ModTime()) {
		t.Fatal("existing object was rewritten on the second run")
	}

	// interruption recovery: delete one object, the next run must bring it back
	if err := os.Remove(filepath.Join(dst, "blocks", repoID, "22", "22222222222222222222222222222222222222")); err != nil {
		t.Fatal(err)
	}
	if err := cmdCopyObjects(args); err != nil {
		t.Fatalf("resume copy: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dst, "blocks", repoID, "22", "22222222222222222222222222222222222222")); err != nil {
		t.Fatalf("missing object was not restored: %v", err)
	}
}

func TestCopyObjectsFromOfficialLayoutAndDryRun(t *testing.T) {
	srcRoot, repoID, want := buildSource(t)

	// reshape into seafile-data/storage/... and copy from there
	official := filepath.Join(t.TempDir(), "seafile-data")
	if err := os.MkdirAll(filepath.Join(official, "storage"), 0o755); err != nil {
		t.Fatal(err)
	}
	for rel := range want {
		dst := filepath.Join(official, "storage", rel)
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			t.Fatal(err)
		}
		data, _ := os.ReadFile(filepath.Join(srcRoot, "objects", rel))
		if err := os.WriteFile(dst, data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	dst := filepath.Join(t.TempDir(), "objects")

	// dry run must not write
	if err := cmdCopyObjects([]string{"--from", official, "--to", dst, "--dry-run"}); err != nil {
		t.Fatalf("dry run: %v", err)
	}
	if entries, _ := os.ReadDir(dst); len(entries) != 0 {
		t.Fatalf("dry run wrote into the destination: %v", entries)
	}

	if err := cmdCopyObjects([]string{"--from", official, "--to", dst}); err != nil {
		t.Fatalf("copy from official layout: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dst, "blocks", repoID, "22", "22222222222222222222222222222222222222")); err != nil {
		t.Fatalf("official-layout copy lost the block: %v", err)
	}
}
