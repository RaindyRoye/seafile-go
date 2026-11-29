package server

// Official Seafile group API surface. The desktop client and the React web UI
// speak /api2/groups/… and /api/v2.1/groups/…; the older /api/v1/groups
// endpoints in share.go stay for this project's own web UI. Everything here
// resolves the numeric id (groups.seq) the official protocol expects while the
// text id remains the storage key used by repo_shares.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"seafile-go/internal/auth"
	"seafile-go/internal/core"
	"seafile-go/internal/db"
)

func isoTime(sec int64) string {
	return time.Unix(sec, 0).UTC().Format("2006-01-02T15:04:05+00:00")
}

type officialGroup struct {
	ID            int64    `json:"id"`
	ParentGroupID int64    `json:"parent_group_id"`
	Name          string   `json:"name"`
	Owner         string   `json:"owner"`
	CreatedAt     string   `json:"created_at"`
	Members       int64    `json:"members"`
	Admins        []string `json:"admins"`
	GroupQuota    int64    `json:"group_quota,omitempty"`
	QuotaUsage    int64    `json:"group_quota_usage"`
	Repos         []any    `json:"repos,omitempty"`
}

func (s *Server) groupOwnerEmail(g *db.Group) string {
	if u, err := s.Meta.UserByID(g.Creator); err == nil {
		return u.Email
	}
	return g.Creator
}

func (s *Server) groupAdmins(g *db.Group) []string {
	members, err := s.Meta.GroupMembersDetailed(g.ID)
	if err != nil {
		return []string{}
	}
	out := []string{}
	for _, m := range members {
		if m.IsStaff && m.Email != s.groupOwnerEmail(g) {
			out = append(out, m.Email)
		}
	}
	// The owner is an implicit admin in the official model.
	out = append([]string{s.groupOwnerEmail(g)}, out...)
	return out
}

func (s *Server) groupInfo(g *db.Group, withRepos bool) any {
	info := officialGroup{
		ID: g.Seq, ParentGroupID: g.ParentGroupID, Name: g.Name,
		Owner: s.groupOwnerEmail(g), CreatedAt: isoTime(g.CTime), Members: g.Members,
		Admins: s.groupAdmins(g), QuotaUsage: s.groupQuotaUsage(g),
	}
	if withRepos {
		repos, _ := s.Meta.GroupRepos(g.ID)
		list := make([]any, 0, len(repos))
		for _, r := range repos {
			list = append(list, s.groupRepoInfo(r))
		}
		info.Repos = list
	}
	return info
}

func (s *Server) groupQuotaUsage(g *db.Group) int64 {
	repos, err := s.Meta.GroupOwnedRepos(g.ID)
	if err != nil {
		return 0
	}
	var total int64
	for _, r := range repos {
		total += r.Size
	}
	return total
}

func groupOwnerPseudo(g *db.Group) string {
	return fmt.Sprintf("%d@seafile_group", g.Seq)
}

func groupMemberInfo(m *db.GroupMember) map[string]any {
	return map[string]any{
		"email": m.Email, "name": m.Name, "contact_email": m.Email,
		"avatar_url": "", "is_admin": m.IsStaff, "login_id": m.Email,
	}
}

func (s *Server) groupRepoInfo(r *db.GroupRepo) map[string]any {
	return map[string]any{
		"id": r.ID, "repo_id": r.ID, "name": r.Name, "repo_name": r.Name,
		"size": r.Size, "mtime": r.MTime, "last_modified": isoTime(r.MTime),
		"encrypted": r.Encrypted, "permission": r.Perm, "owner": r.OwnerEmail,
		"group_id": r.GroupID, "group_owned": r.GroupID != "",
		"owner_email": r.OwnerEmail, "owner_name": r.OwnerName,
		"owner_contact_email": r.OwnerEmail, "starred": false, "monitored": false,
		"status": "normal", "share_type": "s-group",
	}
}

// groupForRequest resolves the numeric id and writes a JSON 404 on failure.
func (s *Server) groupForRequest(w http.ResponseWriter, r *http.Request) (*db.Group, bool) {
	seq, err := strconv.ParseInt(r.PathValue("gid"), 10, 64)
	if err != nil || seq <= 0 {
		fail(w, http.StatusNotFound, "Group not found.")
		return nil, false
	}
	g, err := s.Meta.GroupBySeq(seq)
	if err != nil {
		fail(w, http.StatusNotFound, "Group not found.")
		return nil, false
	}
	return g, true
}

func (s *Server) canViewGroup(g *db.Group, u *db.User) (bool, error) {
	if u.IsAdmin || g.Creator == u.ID {
		return true, nil
	}
	return s.Meta.IsGroupMember(g.ID, u.ID)
}

func (s *Server) canManageGroup(g *db.Group, u *db.User) (bool, error) {
	if u.IsAdmin || g.Creator == u.ID {
		return true, nil
	}
	member, staff, err := s.Meta.GroupRole(g.ID, u.ID)
	return member && staff, err
}

func (s *Server) canAdminGroup(g *db.Group, u *db.User) bool {
	return u.IsAdmin || g.Creator == u.ID
}

func validGroupName(name string) bool {
	if name == "" || len([]rune(name)) > 255 {
		return false
	}
	return !strings.ContainsAny(name, "/\\\n\r\t")
}

// ---- collections ---------------------------------------------------------

func (s *Server) handleOfficialGroupList(w http.ResponseWriter, r *http.Request, u *db.User) {
	groups, err := s.Meta.ListGroups(u.ID, u.IsAdmin)
	if err != nil {
		fail(w, http.StatusInternalServerError, "Internal Server Error")
		return
	}
	withRepos := r.URL.Query().Get("with_repos") == "true" || r.URL.Query().Get("with_repos") == "1"
	out := make([]any, 0, len(groups))
	for _, g := range groups {
		out = append(out, s.groupInfo(g, withRepos))
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleOfficialGroupCreate(w http.ResponseWriter, r *http.Request, u *db.User) {
	var req struct {
		Name string `json:"name"`
	}
	if err := readJSON(r, &req); err != nil {
		fail(w, http.StatusBadRequest, "name invalid.")
		return
	}
	name := strings.TrimSpace(req.Name)
	if !validGroupName(name) {
		fail(w, http.StatusBadRequest, "Name can only contain letters, numbers, spaces, hyphen, dot, single quote, brackets or underscore.")
		return
	}
	if taken, _ := s.Meta.GroupNameTaken(name, ""); taken {
		fail(w, http.StatusBadRequest, "There is already a group with that name.")
		return
	}
	g := &db.Group{ID: newGroupID(), Name: name, Creator: u.ID}
	if err := s.Meta.CreateGroup(g); err != nil {
		s.Log.Error("create group", "err", err)
		fail(w, http.StatusInternalServerError, "Internal Server Error")
		return
	}
	if err := s.Meta.AddGroupMember(g.ID, u.ID); err != nil {
		fail(w, http.StatusInternalServerError, "Internal Server Error")
		return
	}
	// re-read so seq and member count are populated
	g, _ = s.Meta.GroupByID(g.ID)
	writeJSON(w, http.StatusCreated, s.groupInfo(g, false))
}

func (s *Server) handleAllGroups(w http.ResponseWriter, r *http.Request, u *db.User) {
	groups, err := s.Meta.AllGroups()
	if err != nil {
		fail(w, http.StatusInternalServerError, "Internal Server Error")
		return
	}
	out := make([]any, 0, len(groups))
	for _, g := range groups {
		out = append(out, s.groupInfo(g, false))
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleShareableGroups(w http.ResponseWriter, r *http.Request, u *db.User) {
	groups, err := s.Meta.ListGroups(u.ID, false)
	if err != nil {
		fail(w, http.StatusInternalServerError, "Internal Server Error")
		return
	}
	out := make([]any, 0, len(groups))
	for _, g := range groups {
		out = append(out, map[string]any{
			"id": g.Seq, "parent_group_id": g.ParentGroupID, "name": g.Name,
			"owner": s.groupOwnerEmail(g), "created_at": isoTime(g.CTime),
		})
	}
	writeJSON(w, http.StatusOK, out)
}

// ---- single group --------------------------------------------------------

func (s *Server) handleOfficialGroupDetail(w http.ResponseWriter, r *http.Request, u *db.User) {
	g, ok := s.groupForRequest(w, r)
	if !ok {
		return
	}
	view, err := s.canViewGroup(g, u)
	if err != nil || !view {
		fail(w, http.StatusForbidden, "Permission denied.")
		return
	}
	writeJSON(w, http.StatusOK, s.groupInfo(g, false))
}

func (s *Server) handleOfficialGroupUpdate(w http.ResponseWriter, r *http.Request, u *db.User) {
	g, ok := s.groupForRequest(w, r)
	if !ok {
		return
	}
	var req struct {
		Name        string          `json:"name"`
		Owner       string          `json:"owner"`
		WikiEnabled json.RawMessage `json:"wiki_enabled"`
	}
	if err := readJSON(r, &req); err != nil {
		fail(w, http.StatusBadRequest, "Invalid request.")
		return
	}

	if name := strings.TrimSpace(req.Name); name != "" && name != g.Name {
		manage, _ := s.canManageGroup(g, u)
		if !manage {
			fail(w, http.StatusForbidden, "Permission denied.")
			return
		}
		if !validGroupName(name) {
			fail(w, http.StatusBadRequest, "Name can only contain letters, numbers, spaces, hyphen, dot, single quote, brackets or underscore.")
			return
		}
		if taken, _ := s.Meta.GroupNameTaken(name, g.ID); taken {
			fail(w, http.StatusBadRequest, "There is already a group with that name.")
			return
		}
		if err := s.Meta.UpdateGroupName(g.ID, name); err != nil {
			fail(w, http.StatusInternalServerError, "Internal Server Error")
			return
		}
		g.Name = name
	}

	if req.Owner != "" {
		if !s.canAdminGroup(g, u) {
			fail(w, http.StatusForbidden, "Permission denied.")
			return
		}
		newOwner, err := s.Meta.UserByEmail(strings.ToLower(strings.TrimSpace(req.Owner)))
		if err != nil {
			fail(w, http.StatusBadRequest, "Email "+req.Owner+" invalid.")
			return
		}
		if newOwner.ID == g.Creator {
			fail(w, http.StatusBadRequest, "User "+req.Owner+" is already group owner.")
			return
		}
		if err := s.Meta.AddGroupMember(g.ID, newOwner.ID); err != nil {
			fail(w, http.StatusInternalServerError, "Internal Server Error")
			return
		}
		if err := s.Meta.SetGroupMemberAdmin(g.ID, newOwner.ID, true); err != nil {
			fail(w, http.StatusInternalServerError, "Internal Server Error")
			return
		}
		oldOwner := g.Creator
		if err := s.Meta.SetGroupCreator(g.ID, newOwner.ID); err != nil {
			fail(w, http.StatusInternalServerError, "Internal Server Error")
			return
		}
		if oldOwner != newOwner.ID {
			_ = s.Meta.SetGroupMemberAdmin(g.ID, oldOwner, false)
		}
		g.Creator = newOwner.ID
	}

	if len(req.WikiEnabled) > 0 {
		manage, _ := s.canManageGroup(g, u)
		if !manage {
			fail(w, http.StatusForbidden, "Permission denied.")
			return
		}
		var enabled bool
		var raw string
		if json.Unmarshal(req.WikiEnabled, &enabled) != nil {
			if json.Unmarshal(req.WikiEnabled, &raw) != nil || (raw != "true" && raw != "false") {
				fail(w, http.StatusBadRequest, "wiki_enabled invalid.")
				return
			}
			enabled = raw == "true"
		}
		if err := s.Meta.UpdateGroupWiki(g.ID, enabled); err != nil {
			fail(w, http.StatusInternalServerError, "Internal Server Error")
			return
		}
		g.WikiEnabled = enabled
	}

	g, _ = s.Meta.GroupByID(g.ID)
	writeJSON(w, http.StatusOK, s.groupInfo(g, false))
}

func (s *Server) handleOfficialGroupDelete(w http.ResponseWriter, r *http.Request, u *db.User) {
	g, ok := s.groupForRequest(w, r)
	if !ok {
		return
	}
	if !s.canAdminGroup(g, u) {
		fail(w, http.StatusForbidden, "Permission denied.")
		return
	}
	if err := s.Meta.DeleteGroup(g.ID); err != nil {
		fail(w, http.StatusInternalServerError, "Internal Server Error")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true})
}

// ---- members -------------------------------------------------------------

func (s *Server) handleOfficialGroupMembers(w http.ResponseWriter, r *http.Request, u *db.User) {
	g, ok := s.groupForRequest(w, r)
	if !ok {
		return
	}
	if view, _ := s.canViewGroup(g, u); !view {
		fail(w, http.StatusForbidden, "Permission denied.")
		return
	}
	members, err := s.Meta.GroupMembersDetailed(g.ID)
	if err != nil {
		fail(w, http.StatusInternalServerError, "Internal Server Error")
		return
	}
	onlyAdmin := r.URL.Query().Get("is_admin") == "true"
	page, perPage := queryPaging(r, 1, 100)
	out := []any{}
	for i, m := range members {
		if onlyAdmin && !m.IsStaff {
			continue
		}
		if i < (page-1)*perPage || i >= page*perPage {
			continue
		}
		out = append(out, groupMemberInfo(m))
	}
	writeJSON(w, http.StatusOK, out)
}

func queryPaging(r *http.Request, defPage, defPerPage int) (int, int) {
	page, perPage := defPage, defPerPage
	if v, err := strconv.Atoi(r.URL.Query().Get("page")); err == nil && v > 0 {
		page = v
	}
	if v, err := strconv.Atoi(r.URL.Query().Get("per_page")); err == nil && v > 0 && v <= 1000 {
		perPage = v
	}
	return page, perPage
}

func (s *Server) handleOfficialGroupAddMember(w http.ResponseWriter, r *http.Request, u *db.User) {
	g, ok := s.groupForRequest(w, r)
	if !ok {
		return
	}
	manage, _ := s.canManageGroup(g, u)
	if !manage {
		fail(w, http.StatusForbidden, "Permission denied.")
		return
	}
	var req struct {
		Email string `json:"email"`
	}
	if err := readJSON(r, &req); err != nil || strings.TrimSpace(req.Email) == "" {
		fail(w, http.StatusBadRequest, "email invalid.")
		return
	}
	target, err := s.Meta.UserByEmail(strings.ToLower(strings.TrimSpace(req.Email)))
	if err != nil {
		fail(w, http.StatusNotFound, "User "+req.Email+" not found.")
		return
	}
	if member, _ := s.Meta.IsGroupMember(g.ID, target.ID); member {
		fail(w, http.StatusBadRequest, "User "+target.Email+" is already a group member.")
		return
	}
	if err := s.Meta.AddGroupMember(g.ID, target.ID); err != nil {
		fail(w, http.StatusInternalServerError, "Internal Server Error")
		return
	}
	m, _ := s.Meta.GroupMemberByUserID(g.ID, target.ID)
	writeJSON(w, http.StatusOK, groupMemberInfo(m))
}

func (s *Server) handleOfficialGroupBulkAdd(w http.ResponseWriter, r *http.Request, u *db.User) {
	g, ok := s.groupForRequest(w, r)
	if !ok {
		return
	}
	manage, _ := s.canManageGroup(g, u)
	if !manage {
		fail(w, http.StatusForbidden, "Permission denied.")
		return
	}
	var req struct {
		Emails []string `json:"emails"`
	}
	if err := readJSON(r, &req); err != nil || len(req.Emails) == 0 {
		fail(w, http.StatusBadRequest, "emails invalid.")
		return
	}
	out := []any{}
	for _, email := range req.Emails {
		target, err := s.Meta.UserByEmail(strings.ToLower(strings.TrimSpace(email)))
		if err != nil {
			continue
		}
		if err := s.Meta.AddGroupMember(g.ID, target.ID); err != nil {
			continue
		}
		if m, err := s.Meta.GroupMemberByUserID(g.ID, target.ID); err == nil {
			out = append(out, groupMemberInfo(m))
		}
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) groupMemberTarget(g *db.Group, r *http.Request) (*db.GroupMember, bool, *db.User) {
	email := strings.ToLower(strings.TrimSpace(r.PathValue("email")))
	target, err := s.Meta.UserByEmail(email)
	if err != nil {
		return nil, false, nil
	}
	m, err := s.Meta.GroupMemberByUserID(g.ID, target.ID)
	if err != nil {
		return nil, false, target
	}
	return m, true, target
}

func (s *Server) handleOfficialGroupMemberDetail(w http.ResponseWriter, r *http.Request, u *db.User) {
	g, ok := s.groupForRequest(w, r)
	if !ok {
		return
	}
	if view, _ := s.canViewGroup(g, u); !view {
		fail(w, http.StatusForbidden, "Permission denied.")
		return
	}
	m, member, _ := s.groupMemberTarget(g, r)
	if !member {
		fail(w, http.StatusBadRequest, "Email "+r.PathValue("email")+" invalid.")
		return
	}
	writeJSON(w, http.StatusOK, groupMemberInfo(m))
}

func (s *Server) handleOfficialGroupSetAdmin(w http.ResponseWriter, r *http.Request, u *db.User) {
	g, ok := s.groupForRequest(w, r)
	if !ok {
		return
	}
	if !s.canAdminGroup(g, u) {
		fail(w, http.StatusForbidden, "Permission denied.")
		return
	}
	m, member, target := s.groupMemberTarget(g, r)
	if !member {
		fail(w, http.StatusBadRequest, "Email "+r.PathValue("email")+" invalid.")
		return
	}
	if target.ID == g.Creator {
		fail(w, http.StatusBadRequest, "The group owner is always an admin.")
		return
	}
	var req struct {
		IsAdmin json.RawMessage `json:"is_admin"`
	}
	if err := readJSON(r, &req); err != nil || len(req.IsAdmin) == 0 {
		fail(w, http.StatusBadRequest, "is_admin invalid.")
		return
	}
	var b bool
	var sval string
	if json.Unmarshal(req.IsAdmin, &b) != nil {
		if json.Unmarshal(req.IsAdmin, &sval) != nil || (sval != "true" && sval != "false") {
			fail(w, http.StatusBadRequest, "is_admin invalid.")
			return
		}
		b = sval == "true"
	}
	if err := s.Meta.SetGroupMemberAdmin(g.ID, target.ID, b); err != nil {
		fail(w, http.StatusInternalServerError, "Internal Server Error")
		return
	}
	m, _ = s.Meta.GroupMemberByUserID(g.ID, target.ID)
	writeJSON(w, http.StatusOK, groupMemberInfo(m))
}

func (s *Server) handleOfficialGroupRemoveMember(w http.ResponseWriter, r *http.Request, u *db.User) {
	g, ok := s.groupForRequest(w, r)
	if !ok {
		return
	}
	_, member, target := s.groupMemberTarget(g, r)
	if !member {
		fail(w, http.StatusBadRequest, "Email "+r.PathValue("email")+" invalid.")
		return
	}
	if target.ID == g.Creator {
		fail(w, http.StatusBadRequest, "The group owner cannot leave the group.")
		return
	}
	manage, _ := s.canManageGroup(g, u)
	if !manage && target.ID != u.ID {
		fail(w, http.StatusForbidden, "Permission denied.")
		return
	}
	if target.ID != u.ID && !s.canAdminGroup(g, u) {
		// group admins cannot remove other group admins
		if tm, err := s.Meta.GroupMemberByUserID(g.ID, target.ID); err == nil && tm.IsStaff {
			fail(w, http.StatusForbidden, "Permission denied.")
			return
		}
	}
	if err := s.Meta.RemoveGroupMember(g.ID, target.ID); err != nil {
		fail(w, http.StatusInternalServerError, "Internal Server Error")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true})
}

// ---- group libraries -----------------------------------------------------

func (s *Server) handleOfficialGroupRepos(w http.ResponseWriter, r *http.Request, u *db.User) {
	g, ok := s.groupForRequest(w, r)
	if !ok {
		return
	}
	if view, _ := s.canViewGroup(g, u); !view {
		fail(w, http.StatusForbidden, "Permission denied.")
		return
	}
	repos, err := s.Meta.GroupRepos(g.ID)
	if err != nil {
		fail(w, http.StatusInternalServerError, "Internal Server Error")
		return
	}
	page, perPage := queryPaging(r, 1, 100)
	out := []any{}
	for i, repo := range repos {
		if i < (page-1)*perPage || i >= page*perPage {
			continue
		}
		repo.Encrypted = s.Sync.Encrypted(&repo.Repo)
		out = append(out, s.groupRepoInfo(repo))
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleOfficialGroupAddRepo(w http.ResponseWriter, r *http.Request, u *db.User) {
	g, ok := s.groupForRequest(w, r)
	if !ok {
		return
	}
	if view, _ := s.canViewGroup(g, u); !view {
		fail(w, http.StatusForbidden, "Permission denied.")
		return
	}
	var req struct {
		RepoName   string `json:"repo_name"`
		Name       string `json:"name"`
		Permission string `json:"permission"`
	}
	if err := readJSON(r, &req); err != nil {
		fail(w, http.StatusBadRequest, "repo_name invalid.")
		return
	}
	name := strings.TrimSpace(req.RepoName)
	if name == "" {
		name = strings.TrimSpace(req.Name)
	}
	if name == "" || len([]rune(name)) > 128 || strings.ContainsAny(name, "/\\") {
		fail(w, http.StatusBadRequest, "repo_name invalid.")
		return
	}
	perm := req.Permission
	if perm == "" {
		perm = db.PermRO
	}
	if perm != db.PermRW && perm != db.PermRO {
		fail(w, http.StatusBadRequest, "permission invalid.")
		return
	}
	id, err := auth.NewUUID()
	if err != nil {
		fail(w, http.StatusInternalServerError, "Internal Server Error")
		return
	}
	now := time.Now().Unix()
	repo := &db.Repo{ID: id, Owner: u.ID, Name: name, CTime: now, MTime: now}
	if err := s.Meta.CreateRepo(repo); err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "unique") {
			fail(w, http.StatusBadRequest, "Library name already exists.")
			return
		}
		fail(w, http.StatusInternalServerError, "Internal Server Error")
		return
	}
	commitID, err := s.commitTree(repo, u, core.EmptyID, "Created library")
	if err != nil {
		_ = s.Meta.DeleteRepo(repo.ID, repo.Owner)
		fail(w, http.StatusInternalServerError, "Internal Server Error")
		return
	}
	repo.Head = commitID
	repo.Perm = perm
	if err := s.Meta.UpsertShare(&db.Share{RepoID: repo.ID, ShareType: "group", TargetID: g.ID, Permission: perm}); err != nil {
		fail(w, http.StatusInternalServerError, "Internal Server Error")
		return
	}
	writeJSON(w, http.StatusOK, s.groupRepoInfo(&db.GroupRepo{Repo: *repo, OwnerEmail: u.Email, OwnerName: u.Name}))
}

func (s *Server) handleOfficialGroupRemoveRepo(w http.ResponseWriter, r *http.Request, u *db.User) {
	g, ok := s.groupForRequest(w, r)
	if !ok {
		return
	}
	repoID := r.PathValue("repo_id")
	repo, err := s.Meta.RepoByID(repoID, u.ID, u.IsAdmin)
	if err != nil {
		fail(w, http.StatusNotFound, "Library not found.")
		return
	}
	admin, _ := s.canManageGroup(g, u)
	if repo.Owner != u.ID && !admin {
		fail(w, http.StatusForbidden, "Permission denied.")
		return
	}
	if err := s.Meta.DeleteShare(repo.ID, "group", g.ID); err != nil {
		fail(w, http.StatusInternalServerError, "Internal Server Error")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true})
}

// ---- group-owned libraries ----------------------------------------------

func (s *Server) handleGroupOwnedLibraries(w http.ResponseWriter, r *http.Request, u *db.User) {
	g, ok := s.groupForRequest(w, r)
	if !ok {
		return
	}
	if r.Method == http.MethodGet {
		if view, _ := s.canViewGroup(g, u); !view {
			fail(w, http.StatusForbidden, "Permission denied.")
			return
		}
		repos, err := s.Meta.GroupOwnedRepos(g.ID)
		if err != nil {
			fail(w, http.StatusInternalServerError, "Internal Server Error")
			return
		}
		out := make([]any, 0, len(repos))
		for _, repo := range repos {
			out = append(out, s.groupRepoInfo(&db.GroupRepo{
				Repo: *repo, OwnerEmail: repo.Owner, OwnerName: g.Name, GroupName: g.Name,
			}))
		}
		writeJSON(w, http.StatusOK, out)
		return
	}

	manage, _ := s.canManageGroup(g, u)
	if !manage {
		fail(w, http.StatusForbidden, "Permission denied.")
		return
	}
	var req struct {
		Name       string `json:"name"`
		RepoName   string `json:"repo_name"`
		Permission string `json:"permission"`
		Passwd     string `json:"passwd"`
	}
	if err := readJSON(r, &req); err != nil {
		fail(w, http.StatusBadRequest, "name invalid.")
		return
	}
	if req.Passwd != "" {
		fail(w, http.StatusForbidden, "Encrypted group-owned libraries are not supported.")
		return
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		name = strings.TrimSpace(req.RepoName)
	}
	if name == "" || len([]rune(name)) > 128 || strings.ContainsAny(name, "/\\") {
		fail(w, http.StatusBadRequest, "name invalid.")
		return
	}
	perm := req.Permission
	if perm == "" {
		perm = db.PermRW
	}
	if perm != db.PermRO && perm != db.PermRW {
		fail(w, http.StatusBadRequest, "permission invalid.")
		return
	}

	id, err := auth.NewUUID()
	if err != nil {
		fail(w, http.StatusInternalServerError, "Internal Server Error")
		return
	}
	now := time.Now().Unix()
	owner := groupOwnerPseudo(g)
	repo := &db.Repo{
		ID: id, Owner: owner, Name: name, CTime: now, MTime: now,
		GroupID: g.ID, GroupPerm: perm,
	}
	if err := s.Meta.CreateRepo(repo); err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "unique") {
			fail(w, http.StatusBadRequest, "Library name already exists.")
			return
		}
		fail(w, http.StatusInternalServerError, "Internal Server Error")
		return
	}
	commitID, err := s.commitTree(repo, u, core.EmptyID, "Created library")
	if err != nil {
		_ = s.Meta.DeleteGroupRepo(repo.ID, g.ID)
		fail(w, http.StatusInternalServerError, "Internal Server Error")
		return
	}
	repo.Head = commitID
	repo.Perm = perm
	writeJSON(w, http.StatusOK, s.groupRepoInfo(&db.GroupRepo{
		Repo: *repo, OwnerEmail: owner, OwnerName: g.Name, GroupName: g.Name,
	}))
}

func (s *Server) groupOwnedRepo(w http.ResponseWriter, r *http.Request, g *db.Group) (*db.Repo, bool) {
	id := r.PathValue("repo_id")
	repo, err := s.Meta.RepoByID(id, g.Creator, false)
	if err != nil || repo.GroupID != g.ID {
		fail(w, http.StatusNotFound, "Library not found.")
		return nil, false
	}
	return repo, true
}

func (s *Server) handleGroupOwnedLibraryUpdate(w http.ResponseWriter, r *http.Request, u *db.User) {
	g, ok := s.groupForRequest(w, r)
	if !ok {
		return
	}
	manage, _ := s.canManageGroup(g, u)
	if !manage {
		fail(w, http.StatusForbidden, "Permission denied.")
		return
	}
	repo, ok := s.groupOwnedRepo(w, r, g)
	if !ok {
		return
	}
	var req struct {
		Name string `json:"name"`
	}
	if err := readJSON(r, &req); err != nil {
		fail(w, http.StatusBadRequest, "name invalid.")
		return
	}
	name := strings.TrimSpace(req.Name)
	if name == "" || len([]rune(name)) > 128 || strings.ContainsAny(name, "/\\") {
		fail(w, http.StatusBadRequest, "name invalid.")
		return
	}
	if err := s.Meta.RenameGroupRepo(repo.ID, g.ID, name, time.Now().Unix()); err != nil {
		fail(w, http.StatusBadRequest, "Library name already exists.")
		return
	}
	repo.Name = name
	repo.Perm = repo.GroupPerm
	writeJSON(w, http.StatusOK, s.groupRepoInfo(&db.GroupRepo{
		Repo: *repo, OwnerEmail: repo.Owner, OwnerName: g.Name, GroupName: g.Name,
	}))
}

func (s *Server) handleGroupOwnedLibraryDelete(w http.ResponseWriter, r *http.Request, u *db.User) {
	g, ok := s.groupForRequest(w, r)
	if !ok {
		return
	}
	manage, _ := s.canManageGroup(g, u)
	if !manage {
		fail(w, http.StatusForbidden, "Permission denied.")
		return
	}
	repo, ok := s.groupOwnedRepo(w, r, g)
	if !ok {
		return
	}
	if err := s.Meta.DeleteGroupRepo(repo.ID, g.ID); err != nil {
		fail(w, http.StatusInternalServerError, "Internal Server Error")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true})
}

func (s *Server) handleGroupOwnedLibraryTransfer(w http.ResponseWriter, r *http.Request, u *db.User) {
	g, ok := s.groupForRequest(w, r)
	if !ok {
		return
	}
	manage, _ := s.canManageGroup(g, u)
	if !manage {
		fail(w, http.StatusForbidden, "Permission denied.")
		return
	}
	repo, ok := s.groupOwnedRepo(w, r, g)
	if !ok {
		return
	}
	var req struct {
		Email   string `json:"email"`
		Reshare bool   `json:"reshare"`
	}
	if err := readJSON(r, &req); err != nil || strings.TrimSpace(req.Email) == "" {
		fail(w, http.StatusBadRequest, "Email invalid")
		return
	}
	if strings.Contains(req.Email, "@seafile_group") {
		fail(w, http.StatusBadRequest, "Transferring to another group is not supported.")
		return
	}
	newOwner, err := s.Meta.UserByEmail(strings.ToLower(strings.TrimSpace(req.Email)))
	if err != nil {
		fail(w, http.StatusNotFound, "User "+req.Email+" not found")
		return
	}
	oldPerm := repo.GroupPerm
	if err := s.Meta.TransferGroupRepo(repo.ID, g.ID, newOwner.ID); err != nil {
		fail(w, http.StatusInternalServerError, "Internal Server Error")
		return
	}
	if req.Reshare {
		_ = s.Meta.UpsertShare(&db.Share{RepoID: repo.ID, ShareType: "group", TargetID: g.ID,
			Permission: oldPerm, CTime: time.Now().Unix()})
	}
	repo.Owner = newOwner.ID
	repo.GroupID = ""
	repo.GroupPerm = ""
	repo.Perm = db.PermRW
	writeJSON(w, http.StatusOK, s.groupRepoInfo(&db.GroupRepo{
		Repo: *repo, OwnerEmail: newOwner.Email, OwnerName: newOwner.Name,
	}))
}

func apiNotFound(w http.ResponseWriter, r *http.Request) {
	fail(w, http.StatusNotFound, "Not found.")
}
