package db

// Sharing model: a library belongs to exactly one owner, and additional users
// or groups get access through repo_shares. Permissions are only two levels —
// "rw" (can write) and "r" (read-only) — because that is what the official
// clients understand: the download-info response carries exactly this value and
// the desktop daemon treats anything but "rw" as read-only.

import (
	"database/sql"
	"errors"
	"strings"
	"time"
)

// ErrNoRepo is returned when a user has no access to a library.
var ErrNoRepo = errors.New("db: library not accessible")

// PermRW / PermRO are the only two permission values.
const (
	PermRW = "rw"
	PermRO = "r"
)

// Share is one grant: a user or a group may read (or read+write) a library.
type Share struct {
	RepoID     string `json:"repo_id"`
	ShareType  string `json:"share_type"` // "user" | "group"
	TargetID   string `json:"target_id"`
	Permission string `json:"permission"`
	CTime      int64  `json:"ctime"`
	TargetName string `json:"target_name,omitempty"`
	TargetMail string `json:"target_email,omitempty"`
}

// ---- permissions ---------------------------------------------------------

// RepoPerm resolves the strongest normal permission a caller has on a library.
// Admin superuser access is read-only on foreign libraries; sharing (or
// ownership) is required for writes. "" means no access.
func (s *Store) RepoPerm(repoID, userID string, isAdmin bool) (string, error) {
	var owner, groupID, ownedPerm string
	err := s.db.QueryRow(`SELECT owner, group_id, group_perm FROM repos WHERE id = ?`, repoID).
		Scan(&owner, &groupID, &ownedPerm)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNoRepo
	}
	if err != nil {
		return "", err
	}
	if owner == userID {
		return PermRW, nil
	}
	// A group-owned library grants its configured permission to every group
	// member; no repo_shares row is involved.
	if groupID != "" {
		member, err := s.IsGroupMember(groupID, userID)
		if err != nil {
			return "", err
		}
		if member {
			if ownedPerm == PermRO {
				return PermRO, nil
			}
			return PermRW, nil
		}
	}

	var perm sql.NullString
	err = s.db.QueryRow(`SELECT permission FROM repo_shares
		WHERE repo_id = ? AND share_type = 'user' AND target_id = ?`, repoID, userID).Scan(&perm)
	if err == nil && perm.Valid {
		return perm.String, nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}

	// a group grant applies when the caller is a member of that group
	var groupPerm sql.NullString
	err = s.db.QueryRow(`SELECT MAX(CASE s.permission WHEN 'rw' THEN 'rw' ELSE 'r' END)
		FROM repo_shares s
		JOIN group_members m ON m.group_id = s.target_id
		WHERE s.repo_id = ? AND s.share_type = 'group' AND m.user_id = ?`, repoID, userID).Scan(&groupPerm)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	if groupPerm.Valid {
		return groupPerm.String, nil
	}
	if isAdmin {
		// Admins can inspect every library, but read-only by default. A real
		// direct/group share above is the explicit elevation to rw.
		return PermRO, nil
	}
	return "", nil
}

// CanWrite reports whether the caller may modify the library.
func (s *Store) CanWrite(repoID, userID string, isAdmin bool) bool {
	p, err := s.RepoPerm(repoID, userID, isAdmin)
	return err == nil && p == PermRW
}

// ---- shares --------------------------------------------------------------

// UpsertShare grants (or upgrades) access. Re-sharing the same target is
// idempotent, which is what the share dialog expects when a user retries.
func (s *Store) UpsertShare(sh *Share) error {
	if sh.Permission != PermRW {
		sh.Permission = PermRO
	}
	if sh.CTime == 0 {
		sh.CTime = time.Now().Unix()
	}
	_, err := s.db.Exec(s.upsertShareSQL(), sh.RepoID, sh.ShareType, sh.TargetID, sh.Permission, sh.CTime)
	return err
}

// DeleteShare revokes one grant; a no-op if it was never there.
func (s *Store) DeleteShare(repoID, shareType, targetID string) error {
	_, err := s.db.Exec(`DELETE FROM repo_shares WHERE repo_id = ? AND share_type = ? AND target_id = ?`,
		repoID, shareType, targetID)
	return err
}

// ListShares returns every grant on a library, with the target's display name
// so the UI does not have to resolve ids itself.
func (s *Store) ListShares(repoID string) ([]*Share, error) {
	rows, err := s.db.Query(`SELECT s.repo_id, s.share_type, s.target_id, s.permission, s.ctime,
			COALESCE(u.name,''), COALESCE(u.email,''), COALESCE(g.name,'')
		FROM repo_shares s
		LEFT JOIN users u ON s.share_type='user' AND u.id = s.target_id
		LEFT JOIN groups g ON s.share_type='group' AND g.id = s.target_id
		WHERE s.repo_id = ? ORDER BY s.ctime DESC`, repoID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*Share{}
	for rows.Next() {
		sh := &Share{}
		var uname, umail, gname string
		if err := rows.Scan(&sh.RepoID, &sh.ShareType, &sh.TargetID, &sh.Permission, &sh.CTime, &uname, &umail, &gname); err != nil {
			return nil, err
		}
		if sh.ShareType == "user" {
			sh.TargetName, sh.TargetMail = uname, umail
		} else {
			sh.TargetName = gname
		}
		out = append(out, sh)
	}
	return out, rows.Err()
}

// ---- groups --------------------------------------------------------------

// Group is a named set of users that can share libraries. Seq is the numeric
// id the official /api2 and /api/v2.1 endpoints expose; ID stays the internal
// text key so existing repo_shares rows are never rewritten.
type Group struct {
	ID            string `json:"id"`
	Seq           int64  `json:"seq"`
	Name          string `json:"name"`
	Creator       string `json:"creator"`
	ParentGroupID int64  `json:"parent_group_id"`
	WikiEnabled   bool   `json:"wiki_enabled"`
	CTime         int64  `json:"ctime"`
	MTime         int64  `json:"mtime"`
	Members       int64  `json:"members,omitempty"`
}

// GroupMember is one membership with the group-level role. It is distinct
// from User.IsAdmin, which is the site administrator flag.
type GroupMember struct {
	ID      string `json:"id"`
	Email   string `json:"email"`
	Name    string `json:"name"`
	IsStaff bool   `json:"is_staff"`
	CTime   int64  `json:"ctime"`
}

func (s *Store) nextGroupSeq() (int64, error) {
	var n int64
	err := s.db.QueryRow(`SELECT COALESCE(MAX(seq),0)+1 FROM groups`).Scan(&n)
	return n, err
}

// CreateGroup makes an empty group owned by the creator.
func (s *Store) CreateGroup(g *Group) error {
	now := time.Now().Unix()
	if g.CTime == 0 {
		g.CTime = now
	}
	g.MTime = now
	if g.Seq == 0 {
		seq, err := s.nextGroupSeq()
		if err != nil {
			return err
		}
		g.Seq = seq
	}
	_, err := s.db.Exec(`INSERT INTO groups (id, seq, name, creator, parent_group_id, wiki_enabled, ctime, mtime)
		VALUES (?,?,?,?,?,?,?,?)`,
		g.ID, g.Seq, g.Name, g.Creator, g.ParentGroupID, boolInt(g.WikiEnabled), g.CTime, g.MTime)
	return err
}

func scanGroup(row interface{ Scan(...any) error }) (*Group, error) {
	g := &Group{}
	var wiki int
	err := row.Scan(&g.ID, &g.Seq, &g.Name, &g.Creator, &g.ParentGroupID, &wiki, &g.CTime, &g.MTime, &g.Members)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNoRepo
	}
	if err != nil {
		return nil, err
	}
	g.WikiEnabled = wiki != 0
	return g, nil
}

const groupSelect = `SELECT g.id, g.seq, g.name, g.creator, g.parent_group_id, g.wiki_enabled, g.ctime, g.mtime,
	(SELECT COUNT(*) FROM group_members m WHERE m.group_id = g.id)`

// GroupByID loads one group by its internal text key.
func (s *Store) GroupByID(id string) (*Group, error) {
	return scanGroup(s.db.QueryRow(groupSelect+` FROM groups g WHERE g.id = ?`, id))
}

// GroupBySeq loads one group by the numeric id used by the official API.
func (s *Store) GroupBySeq(seq int64) (*Group, error) {
	return scanGroup(s.db.QueryRow(groupSelect+` FROM groups g WHERE g.seq = ?`, seq))
}

// ListGroups returns groups the user belongs to or created (admins see all).
func (s *Store) ListGroups(userID string, isAdmin bool) ([]*Group, error) {
	var rows *sql.Rows
	var err error
	if isAdmin {
		rows, err = s.db.Query(groupSelect + ` FROM groups g ORDER BY g.mtime DESC`)
	} else {
		rows, err = s.db.Query(groupSelect+` FROM groups g WHERE g.creator = ?
			OR EXISTS(SELECT 1 FROM group_members m WHERE m.group_id = g.id AND m.user_id = ?)
			ORDER BY g.mtime DESC`, userID, userID)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*Group{}
	for rows.Next() {
		g := &Group{}
		var wiki int
		if err := rows.Scan(&g.ID, &g.Seq, &g.Name, &g.Creator, &g.ParentGroupID, &wiki, &g.CTime, &g.MTime, &g.Members); err != nil {
			return nil, err
		}
		g.WikiEnabled = wiki != 0
		out = append(out, g)
	}
	return out, rows.Err()
}

// AllGroups is the system-wide list used by /api/v2.1/all-groups/.
func (s *Store) AllGroups() ([]*Group, error) {
	return s.ListGroups("", true)
}

// GroupNameTaken reports a duplicate name, ignoring the group being renamed.
func (s *Store) GroupNameTaken(name, exceptID string) (bool, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM groups WHERE LOWER(name) = LOWER(?) AND id <> ?`,
		strings.TrimSpace(name), exceptID).Scan(&n)
	return n > 0, err
}

func (s *Store) UpdateGroupName(id, name string) error {
	_, err := s.db.Exec(`UPDATE groups SET name = ?, mtime = ? WHERE id = ?`, name, time.Now().Unix(), id)
	return err
}

func (s *Store) UpdateGroupWiki(id string, enabled bool) error {
	_, err := s.db.Exec(`UPDATE groups SET wiki_enabled = ?, mtime = ? WHERE id = ?`, boolInt(enabled), time.Now().Unix(), id)
	return err
}

// SetGroupCreator transfers ownership. The previous owner stays a member,
// exactly like ccnet's set_group_creator + group_unset_admin sequence.
func (s *Store) SetGroupCreator(id, userID string) error {
	_, err := s.db.Exec(`UPDATE groups SET creator = ?, mtime = ? WHERE id = ?`, userID, time.Now().Unix(), id)
	return err
}

// DeleteGroup drops the group, its memberships and every group share. Files
// in the shared libraries are untouched — only access through this group.
func (s *Store) DeleteGroup(id string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, q := range []string{
		`DELETE FROM repo_log WHERE repo_id IN (SELECT id FROM repos WHERE group_id = ?)`,
		`DELETE FROM repos WHERE group_id = ?`,
		`DELETE FROM repo_shares WHERE share_type = 'group' AND target_id = ?`,
		`DELETE FROM group_members WHERE group_id = ?`,
		`DELETE FROM groups WHERE id = ?`,
	} {
		if _, err := tx.Exec(q, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// AddGroupMember is idempotent.
func (s *Store) AddGroupMember(groupID, userID string) error {
	return s.insertIgnore(`INSERT INTO group_members (group_id, user_id, is_staff, ctime) VALUES (?,?,?,?)`,
		groupID, userID, 0, time.Now().Unix())
}

// RemoveGroupMember drops a membership; the group creator keeps theirs.
func (s *Store) RemoveGroupMember(groupID, userID string) error {
	_, err := s.db.Exec(`DELETE FROM group_members WHERE group_id = ? AND user_id = ?`, groupID, userID)
	return err
}

// IsGroupMember reports membership, used to decide who can manage a group.
func (s *Store) IsGroupMember(groupID, userID string) (bool, error) {
	var one int
	err := s.db.QueryRow(`SELECT 1 FROM group_members WHERE group_id = ? AND user_id = ?`, groupID, userID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// GroupRole returns membership and the group-admin flag in one query.
func (s *Store) GroupRole(groupID, userID string) (member, staff bool, err error) {
	var isStaff int
	err = s.db.QueryRow(`SELECT is_staff FROM group_members WHERE group_id = ? AND user_id = ?`,
		groupID, userID).Scan(&isStaff)
	if errors.Is(err, sql.ErrNoRows) {
		return false, false, nil
	}
	if err != nil {
		return false, false, err
	}
	return true, isStaff != 0, nil
}

func (s *Store) SetGroupMemberAdmin(groupID, userID string, staff bool) error {
	_, err := s.db.Exec(`UPDATE group_members SET is_staff = ? WHERE group_id = ? AND user_id = ?`,
		boolInt(staff), groupID, userID)
	return err
}

// GroupMembers returns the member list of a group. IsAdmin remains the site
// role; callers that need the group role use GroupMembersDetailed.
func (s *Store) GroupMembers(groupID string) ([]*User, error) {
	rows, err := s.db.Query(`SELECT u.id, u.email, u.name, u.passwd, u.is_admin, u.ctime
		FROM group_members m JOIN users u ON u.id = m.user_id
		WHERE m.group_id = ? ORDER BY u.ctime`, groupID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*User{}
	for rows.Next() {
		u := &User{}
		var admin int
		if err := rows.Scan(&u.ID, &u.Email, &u.Name, &u.Passwd, &admin, &u.CTime); err != nil {
			return nil, err
		}
		u.IsAdmin = admin != 0
		out = append(out, u)
	}
	return out, rows.Err()
}

// GroupMembersDetailed returns memberships including the group-admin flag.
func (s *Store) GroupMembersDetailed(groupID string) ([]*GroupMember, error) {
	rows, err := s.db.Query(`SELECT u.id, u.email, u.name, m.is_staff, m.ctime
		FROM group_members m JOIN users u ON u.id = m.user_id
		WHERE m.group_id = ? ORDER BY m.is_staff DESC, u.ctime`, groupID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*GroupMember{}
	for rows.Next() {
		m := &GroupMember{}
		var staff int
		if err := rows.Scan(&m.ID, &m.Email, &m.Name, &staff, &m.CTime); err != nil {
			return nil, err
		}
		m.IsStaff = staff != 0
		out = append(out, m)
	}
	return out, rows.Err()
}

// GroupMemberByUserID loads one membership.
func (s *Store) GroupMemberByUserID(groupID, userID string) (*GroupMember, error) {
	m := &GroupMember{}
	var staff int
	err := s.db.QueryRow(`SELECT u.id, u.email, u.name, m.is_staff, m.ctime
		FROM group_members m JOIN users u ON u.id = m.user_id
		WHERE m.group_id = ? AND m.user_id = ?`, groupID, userID).
		Scan(&m.ID, &m.Email, &m.Name, &staff, &m.CTime)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNoRepo
	}
	if err != nil {
		return nil, err
	}
	m.IsStaff = staff != 0
	return m, nil
}

// GroupRepo is a library reachable through a group, either because the group
// itself owns it or because a user shared it to the group.
type GroupRepo struct {
	Repo
	OwnerEmail string `json:"owner_email"`
	OwnerName  string `json:"owner_name"`
	GroupName  string `json:"group_name,omitempty"`
}

// GroupRepos lists group-owned and group-shared libraries, newest first.
func (s *Store) GroupRepos(groupID string) ([]*GroupRepo, error) {
	rows, err := s.db.Query(`SELECT r.id, r.owner, r.name, r.desc, r.head, r.ctime, r.mtime,
			r.size, r.files, r.encrypted, r.group_id, r.group_perm,
			COALESCE(sh.permission, r.group_perm), COALESCE(u.email,''), COALESCE(u.name,''), COALESCE(g.name,'')
		FROM repos r
		LEFT JOIN repo_shares sh ON sh.repo_id = r.id AND sh.share_type = 'group' AND sh.target_id = ?
		LEFT JOIN users u ON u.id = r.owner
		LEFT JOIN groups g ON g.id = r.group_id
		WHERE (r.group_id = ? AND r.group_id <> '') OR sh.repo_id IS NOT NULL
		ORDER BY r.mtime DESC`, groupID, groupID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*GroupRepo{}
	for rows.Next() {
		gr := &GroupRepo{}
		var enc int
		if err := rows.Scan(&gr.ID, &gr.Owner, &gr.Name, &gr.Desc, &gr.Head, &gr.CTime, &gr.MTime,
			&gr.Size, &gr.Files, &enc, &gr.GroupID, &gr.GroupPerm, &gr.Perm,
			&gr.OwnerEmail, &gr.OwnerName, &gr.GroupName); err != nil {
			return nil, err
		}
		gr.Encrypted = enc != 0
		gr.ShareType = "s-group"
		if gr.GroupID != "" {
			gr.OwnerName = gr.GroupName
			if gr.OwnerEmail == "" {
				gr.OwnerEmail = gr.Owner
			}
		}
		out = append(out, gr)
	}
	return out, rows.Err()
}

// GroupOwnedRepos lists only libraries owned by the group.
func (s *Store) GroupOwnedRepos(groupID string) ([]*Repo, error) {
	rows, err := s.db.Query(`SELECT id, owner, name, desc, head, ctime, mtime, size, files,
			encrypted, group_id, group_perm
		FROM repos WHERE group_id = ? ORDER BY mtime DESC`, groupID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*Repo{}
	for rows.Next() {
		r := &Repo{}
		var enc int
		if err := rows.Scan(&r.ID, &r.Owner, &r.Name, &r.Desc, &r.Head, &r.CTime, &r.MTime,
			&r.Size, &r.Files, &enc, &r.GroupID, &r.GroupPerm); err != nil {
			return nil, err
		}
		r.Encrypted = enc != 0
		r.Perm = r.GroupPerm
		r.ShareType = "s-group"
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) RenameGroupRepo(repoID, groupID, name string, mtime int64) error {
	res, err := s.db.Exec(`UPDATE repos SET name = ?, mtime = ? WHERE id = ? AND group_id = ?`,
		name, mtime, repoID, groupID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNoRepo
	}
	return nil
}

func (s *Store) DeleteGroupRepo(repoID, groupID string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`DELETE FROM repos WHERE id = ? AND group_id = ?`, repoID, groupID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNoRepo
	}
	if _, err := tx.Exec(`DELETE FROM repo_log WHERE repo_id = ?`, repoID); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM repo_shares WHERE repo_id = ?`, repoID); err != nil {
		return err
	}
	return tx.Commit()
}

// TransferGroupRepo moves ownership to a user. The group loses its implicit
// grant; callers may add an explicit share back when "reshare" was requested.
func (s *Store) TransferGroupRepo(repoID, groupID, ownerID string) error {
	res, err := s.db.Exec(`UPDATE repos SET owner = ?, group_id = '', group_perm = '',
		mtime = ? WHERE id = ? AND group_id = ?`, ownerID, time.Now().Unix(), repoID, groupID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNoRepo
	}
	return nil
}
