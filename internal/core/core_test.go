package core

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"seafile-go/internal/store"
)

func TestFileMarshalExact(t *testing.T) {
	f := &File{
		BlockIDs: []string{
			"0000000000000000000000000000000000000001",
			"0000000000000000000000000000000000000002",
		},
		Size: 123, Version: 1,
	}
	want := `{"block_ids":["0000000000000000000000000000000000000001","0000000000000000000000000000000000000002"],"size":123,"type":1,"version":1}`
	if got := string(f.Marshal()); got != want {
		t.Fatalf("file JSON mismatch:\n got=%s\nwant=%s", got, want)
	}
	if got, want2 := f.ID(), "9efec49b6a2150c8188214397ba5e2c0ed5c0da3"; got != want2 {
		t.Fatalf("file id = %s, want %s", got, want2)
	}
	if _, err := ParseFile(f.ID(), []byte(want)); err != nil {
		t.Fatalf("parse: %v", err)
	}
}

func TestDirMarshalExactAndOrder(t *testing.T) {
	d := &Dir{Version: 1}
	// Inserted out of order on purpose: seafile stores dirents descending.
	d.Entries = append(d.Entries,
		Dirent{ID: "2222222222222222222222222222222222222222", Mode: ModeFile, Name: "b.txt",
			Mtime: 1700000000, Modifier: "alice", Size: 42, IsRegular: true},
		Dirent{ID: "1111111111111111111111111111111111111111", Mode: ModeDir, Name: "sub", Mtime: 1699999999},
	)
	want := `{"dirents":[{"id":"1111111111111111111111111111111111111111","mode":16384,"mtime":1699999999,"name":"sub"},{"id":"2222222222222222222222222222222222222222","mode":33188,"modifier":"alice","mtime":1700000000,"name":"b.txt","size":42}],"type":3,"version":1}`
	if got := string(d.Marshal()); got != want {
		t.Fatalf("dir JSON mismatch:\n got=%s\nwant=%s", got, want)
	}
	if got, want2 := d.ID(), "acbd6961fd2b548e52d9392c333f45895c7295be"; got != want2 {
		t.Fatalf("dir id = %s, want %s", got, want2)
	}
	if _, err := ParseDir(d.ID(), []byte(want)); err != nil {
		t.Fatalf("parse: %v", err)
	}
	if id := (&Dir{Version: 1}).ID(); id != EmptyID {
		t.Fatalf("empty dir id = %s, want %s", id, EmptyID)
	}
}

func TestCommitIDRuleAndJSON(t *testing.T) {
	c := NewCommit(
		"1111111111111111111111111111111111111111",
		"abcdefabcdefabcdefabcdefabcdefabcdefabcd",
		"2222222222222222222222222222222222222222",
		"alice", "initial commit", 1700000000, "", "lib", "test library")
	c.DeviceName = "linux"
	if got := c.ComputeID(); got != c.CommitID {
		t.Fatalf("commit id not stable: %s vs %s", got, c.CommitID)
	}
	b := c.Marshal()
	if !bytes.HasPrefix(b, []byte(`{"client_version"`)) {
		t.Logf("commit json: %s", b)
	}
	// keys must be in sorted order
	for _, pair := range [][2]string{
		{`"commit_id"`, `"ctime"`}, {`"ctime"`, `"creator"`},
		{`"creator"`, `"creator_name"`}, {`"description"`, `"device_name"`},
		{`"parent_id"`, `"repo_category"`}, {`"repo_name"`, `"root_id"`},
		{`"root_id"`, `"second_parent_id"`}, {`"second_parent_id"`, `"version"`},
	} {
		if bytes.Index(b, []byte(pair[0])) > bytes.Index(b, []byte(pair[1])) {
			t.Fatalf("commit json key order broken: %s after %s\n%s", pair[0], pair[1], b)
		}
	}
	got, err := ParseCommit(b)
	if err != nil {
		t.Fatalf("parse commit: %v", err)
	}
	if got.CommitID != c.CommitID || got.RootID != c.RootID || got.CreatorName != "alice" {
		t.Fatalf("roundtrip mismatch: %+v", got)
	}
	if got.ParentID != "" {
		t.Fatalf("parent should be null/empty, got %q", got.ParentID)
	}
}

func TestTreeRoundTripAndFsck(t *testing.T) {
	dir := t.TempDir()
	st, err := store.NewLocal(filepath.Join(dir, "store"))
	if err != nil {
		t.Fatal(err)
	}
	repoID := "abcdefabcdefabcdefabcdefabcdefabcdefabcd"
	src := filepath.Join(dir, "src")
	if err := os.MkdirAll(filepath.Join(src, "docs", "deep"), 0o755); err != nil {
		t.Fatal(err)
	}
	big := make([]byte, 5<<20)
	for i := range big {
		big[i] = byte((i * 31) % 251)
	}
	if err := os.WriteFile(filepath.Join(src, "big.bin"), big, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "docs", "a.txt"), []byte("hello seafile"), 0o644); err != nil {
		t.Fatal(err)
	}
	// two identical files must share the same object id
	if err := os.WriteFile(filepath.Join(src, "docs", "a-copy.txt"), []byte("hello seafile"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "docs", "deep", "empty.txt"), nil, 0o644); err != nil {
		t.Fatal(err)
	}

	rootID, err := WriteTreeFromDisk(st, repoID, src, "alice")
	if err != nil {
		t.Fatal(err)
	}
	c := NewCommit(rootID, repoID, "2222222222222222222222222222222222222222", "alice", "init", NowUnix(), "", "lib", "test")
	if err := SaveCommit(st, c); err != nil {
		t.Fatal(err)
	}

	rep, err := Fsck(st, repoID, c.CommitID)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Missing) != 0 {
		t.Fatalf("unexpected missing objects: %v", rep.Missing)
	}
	if rep.Files != 3 { // a.txt and a-copy.txt dedup to one object
		t.Fatalf("files = %d, want 3", rep.Files)
	}

	out := filepath.Join(dir, "out")
	if err := Export(st, repoID, c.CommitID, out); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(out, "big.bin"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, big) {
		t.Fatalf("big.bin mismatch: %d vs %d bytes", len(got), len(big))
	}
	if b, _ := os.ReadFile(filepath.Join(out, "docs", "a.txt")); string(b) != "hello seafile" {
		t.Fatalf("a.txt mismatch: %q", b)
	}
	if st, err := os.Stat(filepath.Join(out, "docs", "deep")); err != nil || !st.IsDir() {
		t.Fatalf("deep dir missing: %v", err)
	}

	// dedup: a.txt and a-copy.txt must have the same file id
	d, err := LoadDir(st, repoID, mustEntry(t, st, repoID, rootID, "docs").ID)
	if err != nil {
		t.Fatal(err)
	}
	e1, _ := d.Find("a.txt")
	e2, _ := d.Find("a-copy.txt")
	if e1.ID != e2.ID {
		t.Fatalf("identical content produced different ids: %s vs %s", e1.ID, e2.ID)
	}
}

func mustEntry(t *testing.T, st store.Store, repoID, dirID, name string) Dirent {
	t.Helper()
	d, err := LoadDir(st, repoID, dirID)
	if err != nil {
		t.Fatal(err)
	}
	e, ok := d.Find(name)
	if !ok {
		t.Fatalf("%s not found in dir %s", name, dirID)
	}
	return e
}

func TestFsckDetectsMissingAndOrphans(t *testing.T) {
	dir := t.TempDir()
	st, err := store.NewLocal(filepath.Join(dir, "store"))
	if err != nil {
		t.Fatal(err)
	}
	repoID := "abcdefabcdefabcdefabcdefabcdefabcdefabcd"
	src := filepath.Join(dir, "src")
	os.MkdirAll(src, 0o755)
	os.WriteFile(filepath.Join(src, "x.txt"), []byte("x"), 0o644)
	rootID, err := WriteTreeFromDisk(st, repoID, src, "alice")
	if err != nil {
		t.Fatal(err)
	}
	c := NewCommit(rootID, repoID, "2222222222222222222222222222222222222222", "alice", "init", NowUnix(), "", "lib", "test")
	if err := SaveCommit(st, c); err != nil {
		t.Fatal(err)
	}

	// orphan block
	orphan := "3333333333333333333333333333333333333333"
	if err := st.Put(store.Blocks, repoID, orphan, []byte("garbage")); err != nil {
		t.Fatal(err)
	}
	rep, err := Fsck(st, repoID, c.CommitID)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Orphans) == 0 {
		t.Fatal("expected orphan block to be reported")
	}

	// remove a file object -> missing
	d, _ := LoadDir(st, repoID, rootID)
	e, _ := d.Find("x.txt")
	p, _ := st.Size(store.Fs, repoID, e.ID)
	_ = p
	if err := os.RemoveAll(filepath.Join(dir, "store", "fs", repoID, e.ID[:2], e.ID[2:])); err != nil {
		t.Fatal(err)
	}
	rep, err = Fsck(st, repoID, c.CommitID)
	if err != nil {
		t.Fatal(err)
	}
	missing := false
	for _, m := range rep.Missing {
		if m == "fs:"+e.ID {
			missing = true
		}
	}
	if !missing {
		t.Fatalf("missing file object not reported: %v", rep.Missing)
	}
	if !errors.Is(store.ErrNotFound, store.ErrNotFound) {
		t.Fatal("sanity")
	}
}

// Regression: mkdir of a multi-level path used to lose the last component
// because the empty-directory rule was applied one level too high.
func TestMkdirNestedChain(t *testing.T) {
	st, err := store.NewLocal(filepath.Join(t.TempDir(), "store"))
	if err != nil {
		t.Fatal(err)
	}
	tr := &Tree{St: st, RepoID: "0123456789012345678901234567890123456789"}
	mtime := int64(1700000000)

	root, changed, err := tr.Mkdir(EmptyID, SplitPath("/docs/2026/notes"), mtime)
	if err != nil {
		t.Fatal(err)
	}
	if !changed || root == EmptyID {
		t.Fatalf("expected a new root object, changed=%v id=%s", changed, root)
	}

	// every level must be reachable and the leaf must be a real directory entry
	for _, p := range []string{"/docs", "/docs/2026", "/docs/2026/notes"} {
		id, err := tr.ResolveDir(root, SplitPath(p))
		if err != nil {
			t.Fatalf("%s: %v", p, err)
		}
		if p == "/docs/2026/notes" && id != EmptyID {
			t.Fatalf("leaf dir should be empty, got %s", id)
		}
	}

	// parent chain stores the child under the right name
	d, err := LoadDir(st, tr.RepoID, mustDir(t, tr, root, "/docs"))
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Entries) != 1 || d.Entries[0].Name != "2026" || d.Entries[0].Mode != ModeDir {
		t.Fatalf("docs should hold exactly 2026, got %+v", d.Entries)
	}

	// an existing path is a no-op and must not create a new commit
	again, changed2, err := tr.Mkdir(root, SplitPath("/docs/2026"), mtime)
	if err != nil {
		t.Fatal(err)
	}
	if changed2 || again != root {
		t.Fatalf("mkdir on existing path changed the tree: changed=%v id=%s", changed2, again)
	}

	// a partially existing path fills in only the missing tail
	root2, changed3, err := tr.Mkdir(root, SplitPath("/docs/2026/extra"), mtime)
	if err != nil {
		t.Fatal(err)
	}
	if !changed3 {
		t.Fatal("expected a change")
	}
	kids, err := LoadDir(st, tr.RepoID, mustDir(t, tr, root2, "/docs/2026"))
	if err != nil {
		t.Fatal(err)
	}
	if len(kids.Entries) != 2 {
		t.Fatalf("2026 should now hold notes+extra, got %d", len(kids.Entries))
	}
	// untouched subtree keeps its id (functional update)
	if id, _ := tr.ResolveDir(root2, SplitPath("/docs/2026/notes")); id != EmptyID {
		t.Fatalf("untouched subtree id drifted: %s", id)
	}
}

func mustDir(t *testing.T, tr *Tree, root, p string) string {
	t.Helper()
	id, err := tr.ResolveDir(root, SplitPath(p))
	if err != nil {
		t.Fatalf("%s: %v", p, err)
	}
	return id
}
