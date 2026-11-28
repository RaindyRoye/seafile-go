package db

// Sharing model: a library belongs to exactly one owner, and additional users
// or groups get access through repo_shares. Permissions are only two levels —
// "rw" (can write) and "r" (read-only) — because that is what the official
// clients understand: the download-info response carries exactly this value and
// the desktop daemon treats anything but "rw" as read-only.

import (
	"database/sql"
	"errors"
	"time"
)

// ErrNoRepo is returned when a user has no access to a library.
var ErrNoRepo = errors.New("db: library not accessible")

// PermRW / PermRO are the only two permission values.
const (
	PermRW = "rw"
	PermRO = "r"
)

// Group is a named set of users that can share libraries.
type Group struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Creator string `json:"creator"`
	CTime   int64  `json:"ctime"`
	MTime   int64  `json:"mtime"`
	Members int64  `json:"members,omitempty"`
}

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

// RepoPerm resolves the strongest permission a caller has on a library.
// "" means no access; ErrNoRepo is left to the caller to translate into 404.
func (s *Store) RepoPerm(repoID, userID string, isAdmin bool) (string, error) {
	var owner string
	err := s.db.QueryRow(`SELECT owner FROM repos WHERE id = ?`, repoID).Scan(&owner)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNoRepo
	}
	if err != nil {
		return "", err
	}
	if owner == userID || isAdmin {
		return PermRW, nil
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
	_, err := s.db.Exec(`INSERT INTO repo_shares (repo_id, share_type, target_id, permission, ctime)
		VALUES (?,?,?,?,?) ON CONFLICT(repo_id, share_type, target_id)
		DO UPDATE SET permission = excluded.permission`, sh.RepoID, sh.ShareType, sh.TargetID, sh.Permission, sh.CTime)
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

// CreateGroup makes an empty group owned by the creator.
func (s *Store) CreateGroup(g *Group) error {
	now := time.Now().Unix()
	if g.CTime == 0 {
		g.CTime = now
	}
	g.MTime = now
	_, err := s.db.Exec(`INSERT INTO groups (id, name, creator, ctime, mtime) VALUES (?,?,?,?,?)`,
		g.ID, g.Name, g.Creator, g.CTime, g.MTime)
	return err
}

// GroupByID loads one group.
func (s *Store) GroupByID(id string) (*Group, error) {
	g := &Group{}
	err := s.db.QueryRow(`SELECT id, name, creator, ctime, mtime,
			(SELECT COUNT(*) FROM group_members m WHERE m.group_id = groups.id)
		FROM groups WHERE id = ?`, id).
		Scan(&g.ID, &g.Name, &g.Creator, &g.CTime, &g.MTime, &g.Members)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNoRepo
	}
	if err != nil {
		return nil, err
	}
	return g, nil
}

// ListGroups returns groups the user belongs to or created (admins see all).
func (s *Store) ListGroups(userID string, isAdmin bool) ([]*Group, error) {
	q := `SELECT g.id, g.name, g.creator, g.ctime, g.mtime,
			(SELECT COUNT(*) FROM group_members m2 WHERE m2.group_id = g.id)
		FROM groups g`
	var rows *sql.Rows
	var err error
	if isAdmin {
		rows, err = s.db.Query(q + ` ORDER BY g.mtime DESC`)
	} else {
		rows, err = s.db.Query(q+` WHERE g.creator = ?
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
		if err := rows.Scan(&g.ID, &g.Name, &g.Creator, &g.CTime, &g.MTime, &g.Members); err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// AddGroupMember is idempotent.
func (s *Store) AddGroupMember(groupID, userID string) error {
	_, err := s.db.Exec(`INSERT INTO group_members (group_id, user_id, ctime) VALUES (?,?,?)
		ON CONFLICT(group_id, user_id) DO NOTHING`, groupID, userID, time.Now().Unix())
	return err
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

// GroupMembers returns the member list of a group.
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
