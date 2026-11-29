package server

// Sharing: a library has one owner; other users get access through a direct
// grant or through a group. Only two levels exist — read-only and read-write —
// because that is exactly what the official clients pass around in
// download-info and permission-check.

import (
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"strings"
	"time"

	"seafile-go/internal/db"
)

// writeAllowed is the single gate every mutating handler goes through. The
// owner passes, and a share passes only when it is read-write. Being an admin
// no longer bypasses this: foreign libraries are read-only until explicitly
// shared with the admin.
func writeAllowed(w http.ResponseWriter, repo *db.Repo, u *db.User) bool {
	if repo.Encrypted {
		// Writing would mean encrypting blocks server-side. Until that exists,
		// an encrypted library is read-only here; the desktop client holds the
		// key itself and stays fully writable.
		fail(w, http.StatusForbidden, "加密库在网页端为只读，请用桌面客户端修改")
		return false
	}
	if repo.Owner == u.ID || repo.Perm == db.PermRW {
		return true
	}
	fail(w, http.StatusForbidden, "this library is read-only for you")
	return false
}

func newGroupID() string {
	b := make([]byte, 16)
	rand.Read(b)
	return hex.EncodeToString(b)
}

// ---- groups --------------------------------------------------------------

func (s *Server) handleListGroups(w http.ResponseWriter, r *http.Request, u *db.User) {
	groups, err := s.Meta.ListGroups(u.ID, u.IsAdmin)
	if err != nil {
		fail(w, http.StatusInternalServerError, "could not read groups")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"groups": groups})
}

func (s *Server) handleCreateGroup(w http.ResponseWriter, r *http.Request, u *db.User) {
	var req struct {
		Name string `json:"name"`
	}
	if err := readJSON(r, &req); err != nil || strings.TrimSpace(req.Name) == "" {
		fail(w, http.StatusBadRequest, "name is required")
		return
	}
	g := &db.Group{ID: newGroupID(), Name: strings.TrimSpace(req.Name), Creator: u.ID}
	if err := s.Meta.CreateGroup(g); err != nil {
		fail(w, http.StatusInternalServerError, "could not create the group")
		return
	}
	s.Meta.AddGroupMember(g.ID, u.ID)
	writeJSON(w, http.StatusCreated, map[string]any{"group": g})
}

func (s *Server) handleGroupDetail(w http.ResponseWriter, r *http.Request, u *db.User) {
	gid := r.PathValue("gid")
	g, err := s.Meta.GroupByID(gid)
	if err != nil {
		fail(w, http.StatusNotFound, "group not found")
		return
	}
	member, _ := s.Meta.IsGroupMember(gid, u.ID)
	if !u.IsAdmin && g.Creator != u.ID && !member {
		fail(w, http.StatusForbidden, "not a member of this group")
		return
	}
	members, _ := s.Meta.GroupMembers(gid)
	out := make([]map[string]any, 0, len(members))
	for _, m := range members {
		out = append(out, map[string]any{"id": m.ID, "name": m.Name, "email": m.Email,
			"is_admin": m.IsAdmin})
	}
	writeJSON(w, http.StatusOK, map[string]any{"group": g, "members": out})
}

func (s *Server) handleGroupAddMember(w http.ResponseWriter, r *http.Request, u *db.User) {
	gid := r.PathValue("gid")
	g, err := s.Meta.GroupByID(gid)
	if err != nil {
		fail(w, http.StatusNotFound, "group not found")
		return
	}
	if !u.IsAdmin && g.Creator != u.ID {
		fail(w, http.StatusForbidden, "only the group owner can add members")
		return
	}
	var req struct {
		Email string `json:"email"`
	}
	if err := readJSON(r, &req); err != nil || req.Email == "" {
		fail(w, http.StatusBadRequest, "email is required")
		return
	}
	target, err := s.Meta.UserByEmail(strings.ToLower(strings.TrimSpace(req.Email)))
	if err != nil {
		fail(w, http.StatusNotFound, "no account with that email")
		return
	}
	if err := s.Meta.AddGroupMember(gid, target.ID); err != nil {
		fail(w, http.StatusInternalServerError, "could not add the member")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "user": map[string]any{
		"id": target.ID, "name": target.Name, "email": target.Email}})
}

func (s *Server) handleGroupRemoveMember(w http.ResponseWriter, r *http.Request, u *db.User) {
	gid := r.PathValue("gid")
	g, err := s.Meta.GroupByID(gid)
	if err != nil {
		fail(w, http.StatusNotFound, "group not found")
		return
	}
	uid := r.PathValue("uid")
	if !u.IsAdmin && g.Creator != u.ID && uid != u.ID {
		fail(w, http.StatusForbidden, "only the group owner can remove others")
		return
	}
	if uid == g.Creator {
		fail(w, http.StatusBadRequest, "the owner cannot leave the group")
		return
	}
	if err := s.Meta.RemoveGroupMember(gid, uid); err != nil {
		fail(w, http.StatusInternalServerError, "could not remove the member")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// ---- shares -------------------------------------------------------------

func (s *Server) handleListShares(w http.ResponseWriter, r *http.Request, u *db.User) {
	repo, err := s.Meta.RepoByID(r.PathValue("id"), u.ID, u.IsAdmin)
	if err != nil {
		fail(w, http.StatusNotFound, "library not found")
		return
	}
	if repo.Owner != u.ID && !u.IsAdmin {
		fail(w, http.StatusForbidden, "only the owner can see the share list")
		return
	}
	shares, err := s.Meta.ListShares(repo.ID)
	if err != nil {
		fail(w, http.StatusInternalServerError, "could not read shares")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"shares": shares})
}

func (s *Server) handleCreateShare(w http.ResponseWriter, r *http.Request, u *db.User) {
	repo, err := s.Meta.RepoByID(r.PathValue("id"), u.ID, u.IsAdmin)
	if err != nil {
		fail(w, http.StatusNotFound, "library not found")
		return
	}
	if repo.Owner != u.ID && !u.IsAdmin {
		fail(w, http.StatusForbidden, "only the owner can share this library")
		return
	}
	var req struct {
		ShareType  string `json:"share_type"`
		Target     string `json:"target"` // email for users, group id for groups
		Permission string `json:"permission"`
	}
	if err := readJSON(r, &req); err != nil {
		fail(w, http.StatusBadRequest, "malformed request")
		return
	}
	sh := &db.Share{RepoID: repo.ID, ShareType: req.ShareType,
		Permission: req.Permission, CTime: time.Now().Unix()}
	if sh.Permission != db.PermRW {
		sh.Permission = db.PermRO
	}
	switch req.ShareType {
	case "user":
		target, err := s.Meta.UserByEmail(strings.ToLower(strings.TrimSpace(req.Target)))
		if err != nil {
			fail(w, http.StatusNotFound, "no account with that email")
			return
		}
		if target.ID == repo.Owner {
			fail(w, http.StatusBadRequest, "the owner already has full access")
			return
		}
		sh.TargetID = target.ID
	case "group":
		if _, err := s.Meta.GroupByID(req.Target); err != nil {
			fail(w, http.StatusNotFound, "group not found")
			return
		}
		sh.TargetID = req.Target
	default:
		fail(w, http.StatusBadRequest, "share_type must be user or group")
		return
	}
	if err := s.Meta.UpsertShare(sh); err != nil {
		fail(w, http.StatusInternalServerError, "could not share the library")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleDeleteShare(w http.ResponseWriter, r *http.Request, u *db.User) {
	repo, err := s.Meta.RepoByID(r.PathValue("id"), u.ID, u.IsAdmin)
	if err != nil {
		fail(w, http.StatusNotFound, "library not found")
		return
	}
	if repo.Owner != u.ID && !u.IsAdmin {
		fail(w, http.StatusForbidden, "only the owner can change shares")
		return
	}
	typ := r.URL.Query().Get("type")
	target := r.URL.Query().Get("target")
	if typ == "" || target == "" {
		fail(w, http.StatusBadRequest, "type and target are required")
		return
	}
	if err := s.Meta.DeleteShare(repo.ID, typ, target); err != nil {
		fail(w, http.StatusInternalServerError, "could not revoke the share")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// handleUserLookup resolves one exact email so the share dialog can turn an
// address into an account. Exact match only: prefix search would let any user
// enumerate the account list.
func (s *Server) handleUserLookup(w http.ResponseWriter, r *http.Request, u *db.User) {
	email := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("email")))
	if email == "" {
		fail(w, http.StatusBadRequest, "email is required")
		return
	}
	target, err := s.Meta.UserByEmail(email)
	if err != nil {
		fail(w, http.StatusNotFound, "no account with that email")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"user": map[string]any{
		"id": target.ID, "name": target.Name, "email": target.Email}})
}
