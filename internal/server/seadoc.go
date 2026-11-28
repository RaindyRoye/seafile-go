package server

// Browser-facing half of the SeaDoc bridge: given a .sdoc path it returns the
// document UUID and a short-lived JWT the editor page presents to sdoc-server.
// sdoc-server then calls back into /api/v2.1/seadoc/* with its own service
// token, so this endpoint is the only thing an editor page needs from us.

import (
	"net/http"
	"path"
	"strings"
	"time"

	"seafile-go/internal/core"
	"seafile-go/internal/db"
	"seafile-go/internal/seadoc"
)

func (s *Server) handleSeadocToken(w http.ResponseWriter, r *http.Request, u *db.User) {
	repo, err := s.Meta.RepoByID(r.PathValue("id"), u.ID, u.IsAdmin)
	if err != nil {
		fail(w, http.StatusNotFound, "library not found")
		return
	}
	if len(s.seadocKey) == 0 {
		fail(w, http.StatusServiceUnavailable, "seadoc bridge is not configured (start with --seadoc-key)")
		return
	}
	p := r.URL.Query().Get("path")
	parts := core.SplitPath(p)
	if len(parts) == 0 || !strings.EqualFold(path.Ext(parts[len(parts)-1]), ".sdoc") {
		fail(w, http.StatusBadRequest, "path must point at a .sdoc file")
		return
	}

	unlock := s.repoLock(repo.ID)
	defer unlock()
	root, err := s.rootID(repo.ID, repo.Head)
	if err != nil {
		fail(w, http.StatusInternalServerError, "library head is broken")
		return
	}
	e, err := (&core.Tree{St: s.Obj, RepoID: repo.ID}).Resolve(root, parts)
	if err != nil || e.IsDir() {
		fail(w, http.StatusNotFound, "file not found")
		return
	}

	parent := "/"
	if len(parts) > 1 {
		parent = "/" + strings.Join(parts[:len(parts)-1], "/")
	}
	f, err := s.Meta.EnsureFileUUID(repo.ID, parent, parts[len(parts)-1], false)
	if err != nil {
		fail(w, http.StatusInternalServerError, "could not allocate a document id")
		return
	}

	perm, _ := s.Meta.RepoPerm(repo.ID, u.ID, u.IsAdmin)
	editorPerm := "r"
	if perm == "rw" {
		editorPerm = "rw"
	}
	token := seadoc.Sign(s.seadocKey, seadoc.Claims{
		FileUUID:   f.UUID,
		Filename:   f.Filename,
		Username:   u.Email,
		Permission: editorPerm,
		TokenType:  "service",
		Exp:        time.Now().Add(10 * time.Minute).Unix(),
	})
	writeJSON(w, http.StatusOK, map[string]any{
		"file_uuid":  f.UUID,
		"token":      token,
		"filename":   f.Filename,
		"permission": editorPerm,
		"editor_url": s.seadocURL,
	})
}
