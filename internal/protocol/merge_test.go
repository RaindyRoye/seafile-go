package protocol

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"seafile-go/internal/core"
)

// TestUpdateBranchMergesDivergedHeads covers what the official server does in
// put_update_branch_cb: when the pushed commit is not based on the current head,
// the server merges instead of overwriting.
func TestUpdateBranchMergesDivergedHeads(t *testing.T) {
	h := newHarness(t)
	repoID := h.createRepo("diverge")
	token := h.repoToken(repoID)

	headRec := h.syncDo("GET", "/seafhttp/repo/"+repoID+"/commit/HEAD", token, nil)
	var head struct {
		HeadCommitID string `json:"head_commit_id"`
	}
	if err := json.Unmarshal(headRec.Body.Bytes(), &head); err != nil {
		t.Fatal(err)
	}
	seed := head.HeadCommitID

	dirWith := func(name, content string) string {
		f := &core.File{BlockIDs: []string{core.FSObjectDigest([]byte(content))}, Size: int64(len(content))}
		if err := core.SaveFileObject(h.obj, repoID, f); err != nil {
			t.Fatal(err)
		}
		id, err := core.SaveDirObject(h.obj, repoID, &core.Dir{Entries: []core.Dirent{{
			ID: f.ID(), Mode: core.ModeFile, Name: name, Mtime: 1000, Modifier: "alice@test", Size: f.Size,
		}}})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	push := func(root, parent string) *core.Commit {
		c := core.NewCommit(root, repoID, "1111111111111111111111111111111111111111", "alice",
			"commit", 1000, parent, "diverge", "")
		if rec := h.syncDo("PUT", "/seafhttp/repo/"+repoID+"/commit/"+c.CommitID, token,
			bytes.NewReader(c.Marshal())); rec.Code != http.StatusOK {
			t.Fatalf("put commit: %d", rec.Code)
		}
		return c
	}

	// client A replaces the head with its own commit
	a := push(dirWith("a.txt", "from A"), seed)
	if rec := h.syncDo("PUT", "/seafhttp/repo/"+repoID+"/commit/HEAD/?head="+a.CommitID, token, nil); rec.Code != http.StatusOK {
		t.Fatalf("update-branch A: %d %s", rec.Code, rec.Body.String())
	}

	// client B pushes a sibling commit based on the old head
	b := push(dirWith("b.txt", "from B"), seed)
	if rec := h.syncDo("PUT", "/seafhttp/repo/"+repoID+"/commit/HEAD/?head="+b.CommitID, token, nil); rec.Code != http.StatusOK {
		t.Fatalf("update-branch B: %d %s", rec.Code, rec.Body.String())
	}

	repo, err := h.meta.RepoByID(repoID, "", true)
	if err != nil {
		t.Fatal(err)
	}
	if repo.Head == b.CommitID {
		t.Fatal("server accepted a stale head and lost A's work")
	}
	merged, err := core.LoadCommit(h.obj, repoID, repo.Head)
	if err != nil {
		t.Fatal(err)
	}
	if !merged.NewMerge || merged.SecondParentID != b.CommitID || merged.ParentID != a.CommitID {
		t.Fatalf("not a merge commit: %+v", merged)
	}
	d, err := core.LoadDir(h.obj, repoID, merged.RootID)
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Entries) != 2 {
		t.Fatalf("merged tree should keep both files, got %d", len(d.Entries))
	}

	// a conflicting push on the same file must produce a conflict copy
	c := push(dirWith("a.txt", "from C"), b.CommitID)
	if rec := h.syncDo("PUT", "/seafhttp/repo/"+repoID+"/commit/HEAD/?head="+c.CommitID, token, nil); rec.Code != http.StatusOK {
		t.Fatalf("update-branch C: %d %s", rec.Code, rec.Body.String())
	}
	repo, _ = h.meta.RepoByID(repoID, "", true)
	merged, err = core.LoadCommit(h.obj, repoID, repo.Head)
	if err != nil {
		t.Fatal(err)
	}
	if !merged.Conflict {
		t.Fatal("merge commit must carry the conflict flag")
	}
	d, err = core.LoadDir(h.obj, repoID, merged.RootID)
	if err != nil {
		t.Fatal(err)
	}
	conflictCopy := false
	for _, e := range d.Entries {
		if strings.Contains(e.Name, "SFConflict") {
			conflictCopy = true
		}
	}
	if !conflictCopy {
		t.Fatal("no SFConflict copy in the merged tree")
	}
}
