package server

// Recycle bin: deletions keep the object ids, so a restore is a pointer move
// and the bytes are never rewritten. Reclaiming the space is gc's job, which is
// a separate command because it has to walk every library.
//
// Retention is a wall-clock window (SEAFILE_TRASH_DAYS, default 30). A sweeper
// drops expired rows; the objects they pointed at become unreachable and the
// next gc run frees them.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"seafile-go/internal/core"
	"seafile-go/internal/db"
)

// DefaultTrashDays is how long a deleted entry stays restorable.
const DefaultTrashDays = 30

// trashDays reads SEAFILE_TRASH_DAYS, falling back to the default.
func trashDays() int {
	if v := os.Getenv("SEAFILE_TRASH_DAYS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			return n
		}
	}
	return DefaultTrashDays
}

func newTrashID() string {
	b := make([]byte, 8)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// recordTrash snapshots a dirent before it disappears from the tree. It must be
// called while the caller still holds the repo lock and before the commit that
// removes the entry, otherwise a crash between the two loses the pointer.
func (s *Server) recordTrash(repo *db.Repo, u *db.User, parts []string) error {
	if len(parts) == 0 {
		return fmt.Errorf("cannot trash the library root")
	}
	root, err := s.rootID(repo.ID, repo.Head)
	if err != nil {
		return err
	}
	tree := &core.Tree{St: s.Obj, RepoID: repo.ID}
	e, err := tree.Resolve(root, parts)
	if err != nil {
		return err
	}

	item := &db.TrashItem{
		ID:        newTrashID(),
		RepoID:    repo.ID,
		Path:      "/" + strings.Join(parts, "/"),
		Name:      e.Name,
		ObjID:     e.ID,
		MTime:     e.Mtime,
		DeletedAt: time.Now().Unix(),
		DeletedBy: u.ID,
	}
	if e.IsDir() {
		item.Kind = "dir"
		// an empty directory has no object on disk, but it still counts as a
		// restore-able entry
		if e.ID != core.EmptyID {
			st, err := tree.Stats(e.ID)
			if err == nil {
				item.Size = st.Bytes
			}
		}
	} else {
		item.Kind = "file"
		item.Size = e.Size
	}
	return s.Meta.AddTrash(item)
}

// ---- HTTP -----------------------------------------------------------------

func (s *Server) handleTrashList(w http.ResponseWriter, r *http.Request, u *db.User) {
	repo, err := s.Meta.RepoByID(r.PathValue("id"), u.ID, u.IsAdmin)
	if err != nil {
		fail(w, http.StatusNotFound, "library not found")
		return
	}
	// the recycle bin of a shared library is the owner's business: a read-only
	// member must not learn which files were deleted
	if repo.Owner != u.ID && !u.IsAdmin {
		fail(w, http.StatusForbidden, "only the owner can see this library's recycle bin")
		return
	}
	items, err := s.Meta.ListTrash(repo.ID)
	if err != nil {
		fail(w, http.StatusInternalServerError, "could not read the recycle bin")
		return
	}

	days := trashDays()
	out := make([]map[string]any, 0, len(items))
	for _, it := range items {
		expires := it.DeletedAt + int64(days)*86400
		left := int64(0)
		if days > 0 {
			left = (expires - time.Now().Unix()) / 86400
			if left < 0 {
				left = 0
			}
		}
		out = append(out, map[string]any{
			"id": it.ID, "path": it.Path, "name": it.Name, "kind": it.Kind,
			"size": it.Size, "mtime": it.MTime,
			"deleted_at": it.DeletedAt, "days_left": left, "expires_at": expires,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"entries":        out,
		"retention_days": days,
	})
}

func (s *Server) handleTrashRestore(w http.ResponseWriter, r *http.Request, u *db.User) {
	repo, err := s.Meta.RepoByID(r.PathValue("id"), u.ID, u.IsAdmin)
	if err != nil {
		fail(w, http.StatusNotFound, "library not found")
		return
	}
	if !writeAllowed(w, repo, u) {
		return
	}
	var req struct {
		ID string `json:"id"`
	}
	if err := readJSON(r, &req); err != nil || req.ID == "" {
		fail(w, http.StatusBadRequest, "id is required")
		return
	}
	item, err := s.Meta.TrashByID(repo.ID, req.ID)
	if err != nil {
		fail(w, http.StatusNotFound, "no such entry in the recycle bin")
		return
	}

	unlock := s.repoLock(repo.ID)
	defer unlock()

	root, err := s.rootID(repo.ID, repo.Head)
	if err != nil {
		fail(w, http.StatusInternalServerError, "library head is unreadable")
		return
	}
	tree := &core.Tree{St: s.Obj, RepoID: repo.ID}

	parts := core.SplitPath(item.Path)
	name := item.Name
	// the parent may have been deleted too; fall back to the root rather than
	// refusing the restore outright
	if len(parts) > 1 {
		parent := parts[:len(parts)-1]
		if _, err := tree.ResolveDir(root, parent); err != nil {
			parts = []string{name}
		}
	}
	if len(parts) == 0 {
		parts = []string{name}
	}

	// a file created at the same path after the delete must not be clobbered
	parts[len(parts)-1] = s.freeName(tree, root, parts[:len(parts)-1], name, item.ObjID)

	de := core.Dirent{ID: item.ObjID, Name: parts[len(parts)-1], Mtime: item.MTime}
	if item.Kind == "dir" {
		de.Mode = core.ModeDir
	} else {
		de.Mode = core.ModeFile
		de.Size = item.Size
		de.IsRegular = true
	}
	if item.ObjID == "" {
		de.ID = core.EmptyID
	}

	newRoot, err := tree.Upsert(root, parts, de)
	if err != nil {
		fail(w, http.StatusInternalServerError, "could not restore the entry")
		return
	}
	commitID, err := s.commitTree(repo, u, newRoot, "Restore "+item.Path)
	if err != nil {
		fail(w, http.StatusInternalServerError, "could not commit")
		return
	}
	if err := s.Meta.DeleteTrash(repo.ID, item.ID); err != nil {
		s.Log.Error("restore: drop trash row", "err", err)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "path": "/" + strings.Join(parts, "/"), "commit": commitID,
	})
}

// freeName returns name, or "name (2)" / "name (3)" …, whichever is unused.
func (s *Server) freeName(tree *core.Tree, root string, dir []string, name, objID string) string {
	try := func(n string) bool {
		e, err := tree.Resolve(root, append(append([]string{}, dir...), n))
		if err != nil {
			return true
		}
		return e.ID == objID
	}
	if try(name) {
		return name
	}
	base, ext := name, ""
	if i := strings.LastIndex(name, "."); i > 0 {
		base, ext = name[:i], name[i:]
	}
	for i := 2; i < 200; i++ {
		n := fmt.Sprintf("%s (%d)%s", base, i, ext)
		if try(n) {
			return n
		}
	}
	return fmt.Sprintf("%s (copy)%s", base, ext)
}

func (s *Server) handleTrashDelete(w http.ResponseWriter, r *http.Request, u *db.User) {
	repo, err := s.Meta.RepoByID(r.PathValue("id"), u.ID, u.IsAdmin)
	if err != nil {
		fail(w, http.StatusNotFound, "library not found")
		return
	}
	if !writeAllowed(w, repo, u) {
		return
	}
	id := r.PathValue("trashID")
	if id == "" {
		// DELETE on the collection empties the bin
		n, err := s.Meta.EmptyTrash(repo.ID)
		if err != nil {
			fail(w, http.StatusInternalServerError, "could not empty the recycle bin")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "removed": n})
		return
	}
	if err := s.Meta.DeleteTrash(repo.ID, id); err != nil {
		if errors.Is(err, db.ErrNoTrashEntry) {
			fail(w, http.StatusNotFound, "no such entry in the recycle bin")
			return
		}
		fail(w, http.StatusInternalServerError, "could not delete the entry")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// ---- retention sweeper ----------------------------------------------------

// StartTrashSweeper drops expired entries now and then every six hours.
func (s *Server) StartTrashSweeper(ctx context.Context) {
	sweep := func() {
		days := trashDays()
		if days <= 0 {
			return // 0 disables automatic purging
		}
		cutoff := time.Now().Add(-time.Duration(days) * 24 * time.Hour).Unix()
		repos, err := s.Meta.RepoIDs()
		if err != nil {
			s.Log.Error("trash sweep: list libraries", "err", err)
			return
		}
		total := 0
		for _, id := range repos {
			items, err := s.Meta.PurgeTrashBefore(id, cutoff)
			if err != nil {
				s.Log.Error("trash sweep", "repo", id, "err", err)
				continue
			}
			total += len(items)
		}
		if total > 0 {
			s.Log.Info("trash sweep expired entries", "count", total, "retention_days", days)
		}
	}
	sweep()
	go func() {
		t := time.NewTicker(6 * time.Hour)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				sweep()
			}
		}
	}()
}
