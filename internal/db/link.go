package db

// Share links: a public token that lets anyone (optionally after a password)
// read one file or browse one directory of a library. They live in seahub
// (share_fileshare) in an official install; here they live in our own table
// with the same fields, and the importer maps the rows across.

import (
	"database/sql"
	"errors"
	"time"
)

// Link is one public link.
type Link struct {
	ID          string `json:"id"`
	Token       string `json:"token"`
	RepoID      string `json:"repo_id"`
	Path        string `json:"path"`
	Kind        string `json:"kind"` // "f" (file) or "d" (directory)
	Creator     string `json:"creator"`
	Permission  string `json:"permission"` // "view_download" | "view_only"
	Passwd      string `json:"-"`          // Django password hash, "" when open
	ExpireAt    int64  `json:"expire_at"`
	ViewCnt     int64  `json:"view_cnt"`
	CTime       int64  `json:"ctime"`
	Description string `json:"description"`
}

// PermViewDownload and PermViewOnly are the two link permissions that matter
// for a file tree; edit permissions only make sense for upload links.
const (
	PermViewDownload = "view_download"
	PermViewOnly     = "view_only"
)

// ErrNoLink is returned when a token does not exist.
var ErrNoLink = errors.New("db: share link not found")

// CreateLink inserts a link.
func (s *Store) CreateLink(l *Link) error {
	_, err := s.db.Exec(`INSERT INTO share_links
		(id,token,repo_id,path,kind,creator,permission,passwd,expire_at,view_cnt,ctime,description)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`,
		l.ID, l.Token, l.RepoID, l.Path, l.Kind, l.Creator, l.Permission, l.Passwd,
		l.ExpireAt, l.ViewCnt, l.CTime, l.Description)
	return err
}

// LinkByToken looks a link up by its public token.
func (s *Store) LinkByToken(token string) (*Link, error) {
	row := s.db.QueryRow(`SELECT id,token,repo_id,path,kind,creator,permission,passwd,expire_at,view_cnt,ctime,description
		FROM share_links WHERE token = ?`, token)
	return scanLink(row)
}

// LinkByID looks a link up by its internal id.
func (s *Store) LinkByID(id string) (*Link, error) {
	row := s.db.QueryRow(`SELECT id,token,repo_id,path,kind,creator,permission,passwd,expire_at,view_cnt,ctime,description
		FROM share_links WHERE id = ?`, id)
	return scanLink(row)
}

func scanLink(row *sql.Row) (*Link, error) {
	var l Link
	err := row.Scan(&l.ID, &l.Token, &l.RepoID, &l.Path, &l.Kind, &l.Creator,
		&l.Permission, &l.Passwd, &l.ExpireAt, &l.ViewCnt, &l.CTime, &l.Description)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNoLink
	}
	if err != nil {
		return nil, err
	}
	return &l, nil
}

// ListLinks returns the links of one library, newest first.
func (s *Store) ListLinks(repoID string) ([]*Link, error) {
	rows, err := s.db.Query(`SELECT id,token,repo_id,path,kind,creator,permission,passwd,expire_at,view_cnt,ctime,description
		FROM share_links WHERE repo_id = ? ORDER BY ctime DESC`, repoID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*Link{}
	for rows.Next() {
		var l Link
		if err := rows.Scan(&l.ID, &l.Token, &l.RepoID, &l.Path, &l.Kind, &l.Creator,
			&l.Permission, &l.Passwd, &l.ExpireAt, &l.ViewCnt, &l.CTime, &l.Description); err != nil {
			return nil, err
		}
		out = append(out, &l)
	}
	return out, rows.Err()
}

// DeleteLink removes a link; only the creator (or an admin) may do that, which
// the caller is expected to have checked.
func (s *Store) DeleteLink(token string) error {
	_, err := s.db.Exec(`DELETE FROM share_links WHERE token = ?`, token)
	return err
}

// CountLinkView bumps the view counter, as seahub does on every download.
func (s *Store) CountLinkView(token string) error {
	_, err := s.db.Exec(`UPDATE share_links SET view_cnt = view_cnt + 1 WHERE token = ?`, token)
	return err
}

// Expired reports whether the link is past its expiry (0 = never expires).
func (l *Link) Expired() bool {
	return l.ExpireAt > 0 && time.Now().Unix() >= l.ExpireAt
}
