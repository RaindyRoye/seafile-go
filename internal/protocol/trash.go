package protocol

// The apps delete files through api2, so those operations must land in the same
// recycle bin as the web UI's. Same rule as the web layer: snapshot the dirent
// before the commit that removes it.

import (
	"crypto/rand"
	"encoding/hex"
	"time"

	"seafile-go/internal/core"
	"seafile-go/internal/db"
)

func newTrashID() string {
	b := make([]byte, 8)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// recordTrash keeps a deleted dirent restorable. The caller holds the repo lock
// and has not committed the removal yet.
func (s *Server) recordTrash(repo *db.Repo, u *db.User, parts []string) {
	if len(parts) == 0 {
		return
	}
	root, err := s.rootID(repo.ID, repo.Head)
	if err != nil {
		return
	}
	tree := &core.Tree{St: s.Obj, RepoID: repo.ID}
	e, err := tree.Resolve(root, parts)
	if err != nil {
		return
	}
	item := &db.TrashItem{
		ID: newTrashID(), RepoID: repo.ID, Path: "/" + joinParts(parts),
		Name: e.Name, ObjID: e.ID, MTime: e.Mtime,
		DeletedAt: time.Now().Unix(), DeletedBy: u.ID,
	}
	if e.IsDir() {
		item.Kind = "dir"
		if e.ID != core.EmptyID {
			if st, err := tree.Stats(e.ID); err == nil {
				item.Size = st.Bytes
			}
		}
	} else {
		item.Kind = "file"
		item.Size = e.Size
	}
	if err := s.Meta.AddTrash(item); err != nil {
		s.Log.Error("record trash", "err", err)
	}
}

func joinParts(parts []string) string {
	out := ""
	for i, p := range parts {
		if i > 0 {
			out += "/"
		}
		out += p
	}
	return out
}
