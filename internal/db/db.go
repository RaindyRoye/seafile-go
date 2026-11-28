package db

import (
	"database/sql"
	"errors"
	"fmt"
	"time"

	_ "modernc.org/sqlite"
)

// Store wraps the metadata database (accounts, libraries, history pointers).
type Store struct {
	db *sql.DB
}

const schema = `
CREATE TABLE IF NOT EXISTS users (
  id        TEXT PRIMARY KEY,
  email     TEXT NOT NULL UNIQUE,
  name      TEXT NOT NULL DEFAULT '',
  passwd    TEXT NOT NULL,
  is_admin  INTEGER NOT NULL DEFAULT 0,
  ctime     INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS tokens (
  token     TEXT PRIMARY KEY,
  user_id   TEXT NOT NULL,
  device    TEXT NOT NULL DEFAULT '',
  ctime     INTEGER NOT NULL,
  expires   INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS repos (
  id        TEXT PRIMARY KEY,
  owner     TEXT NOT NULL,
  name      TEXT NOT NULL,
  desc      TEXT NOT NULL DEFAULT '',
  head      TEXT NOT NULL DEFAULT '',
  ctime     INTEGER NOT NULL,
  mtime     INTEGER NOT NULL,
  size      INTEGER NOT NULL DEFAULT 0,
  files     INTEGER NOT NULL DEFAULT 0,
  encrypted INTEGER NOT NULL DEFAULT 0,
  UNIQUE(owner, name)
);
CREATE TABLE IF NOT EXISTS repo_log (
  repo_id   TEXT NOT NULL,
  commit_id TEXT NOT NULL,
  user_id   TEXT NOT NULL,
  ctime     INTEGER NOT NULL,
  PRIMARY KEY (repo_id, commit_id)
);
CREATE INDEX IF NOT EXISTS idx_repo_log_time ON repo_log(repo_id, ctime DESC);
CREATE INDEX IF NOT EXISTS idx_tokens_user ON tokens(user_id);
CREATE TABLE IF NOT EXISTS repo_tokens (
  token   TEXT PRIMARY KEY,
  repo_id TEXT NOT NULL,
  user_id TEXT NOT NULL,
  ctime   INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_repo_tokens_repo ON repo_tokens(repo_id);
CREATE TABLE IF NOT EXISTS trash (
  id         TEXT PRIMARY KEY,
  repo_id    TEXT NOT NULL,
  path       TEXT NOT NULL,
  name       TEXT NOT NULL,
  kind       TEXT NOT NULL,
  obj_id     TEXT NOT NULL,
  size       INTEGER NOT NULL DEFAULT 0,
  mtime      INTEGER NOT NULL DEFAULT 0,
  deleted_at INTEGER NOT NULL,
  deleted_by TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_trash_repo ON trash(repo_id, deleted_at DESC);
`

// TrashItem is one entry in a library's recycle bin. It records the object id
// rather than the bytes, so restoring is a pointer move and the content stays
// deduplicated with whatever is still live.
type TrashItem struct {
	ID        string `json:"id"`
	RepoID    string `json:"repo_id"`
	Path      string `json:"path"`
	Name      string `json:"name"`
	Kind      string `json:"kind"` // "file" or "dir"
	ObjID     string `json:"obj_id"`
	Size      int64  `json:"size"`
	MTime     int64  `json:"mtime"`
	DeletedAt int64  `json:"deleted_at"`
	DeletedBy string `json:"deleted_by"`
}

// Open opens (and initialises) the metadata database.
func Open(path string) (*Store, error) {
	dsn := path
	if path != ":memory:" {
		dsn = path + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)"
	}
	d, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	d.SetMaxOpenConns(1) // serialise writes; SQLite handles the rest
	if _, err := d.Exec(schema); err != nil {
		d.Close()
		return nil, err
	}
	return &Store{db: d}, nil
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

// ---- users ----------------------------------------------------------------

// User is an account.
type User struct {
	ID      string `json:"id"`
	Email   string `json:"email"`
	Name    string `json:"name"`
	Passwd  string `json:"-"`
	IsAdmin bool   `json:"is_admin"`
	CTime   int64  `json:"ctime"`
}

var ErrNoRows = errors.New("no rows")

// CreateUser inserts an account.
func (s *Store) CreateUser(u *User) error {
	_, err := s.db.Exec(`INSERT INTO users(id,email,name,passwd,is_admin,ctime) VALUES(?,?,?,?,?,?)`,
		u.ID, u.Email, u.Name, u.Passwd, boolInt(u.IsAdmin), u.CTime)
	return err
}

// UserByEmail looks up an account.
func (s *Store) UserByEmail(email string) (*User, error) {
	row := s.db.QueryRow(`SELECT id,email,name,passwd,is_admin,ctime FROM users WHERE email=?`, email)
	return scanUser(row)
}

// UserByID looks up an account.
func (s *Store) UserByID(id string) (*User, error) {
	row := s.db.QueryRow(`SELECT id,email,name,passwd,is_admin,ctime FROM users WHERE id=?`, id)
	return scanUser(row)
}

// CountUsers reports how many accounts exist (used for first-run admin setup).
func (s *Store) CountUsers() (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM users`).Scan(&n)
	return n, err
}

func scanUser(row *sql.Row) (*User, error) {
	var u User
	var admin int
	if err := row.Scan(&u.ID, &u.Email, &u.Name, &u.Passwd, &admin, &u.CTime); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNoRows
		}
		return nil, err
	}
	u.IsAdmin = admin != 0
	return &u, nil
}

// ---- tokens ---------------------------------------------------------------

// CreateToken stores a session token.
func (s *Store) CreateToken(token, userID, device string, expires int64) error {
	_, err := s.db.Exec(`INSERT INTO tokens(token,user_id,device,ctime,expires) VALUES(?,?,?,?,?)`,
		token, userID, device, time.Now().Unix(), expires)
	return err
}

// TokenUser resolves a token to its account.
func (s *Store) TokenUser(token string) (*User, error) {
	var uid string
	var expires int64
	err := s.db.QueryRow(`SELECT user_id,expires FROM tokens WHERE token=?`, token).Scan(&uid, &expires)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNoRows
	}
	if err != nil {
		return nil, err
	}
	if expires > 0 && time.Now().Unix() > expires {
		return nil, ErrNoRows
	}
	return s.UserByID(uid)
}

// DeleteToken revokes a session.
func (s *Store) DeleteToken(token string) error {
	_, err := s.db.Exec(`DELETE FROM tokens WHERE token=?`, token)
	return err
}

// ---- repos ----------------------------------------------------------------

// Repo is a library.
type Repo struct {
	ID        string `json:"id"`
	Owner     string `json:"owner"`
	Name      string `json:"name"`
	Desc      string `json:"desc"`
	Head      string `json:"head"`
	CTime     int64  `json:"ctime"`
	MTime     int64  `json:"mtime"`
	Size      int64  `json:"size"`
	Files     int64  `json:"files"`
	Encrypted bool   `json:"encrypted"`
}

// CreateRepo inserts a library.
func (s *Store) CreateRepo(r *Repo) error {
	_, err := s.db.Exec(`INSERT INTO repos(id,owner,name,desc,head,ctime,mtime,size,files,encrypted)
		VALUES(?,?,?,?,?,?,?,?,?,?)`,
		r.ID, r.Owner, r.Name, r.Desc, r.Head, r.CTime, r.MTime, r.Size, r.Files, boolInt(r.Encrypted))
	return err
}

// RepoByID returns a library the user may read.
func (s *Store) RepoByID(id, userID string, isAdmin bool) (*Repo, error) {
	var row *sql.Row
	if isAdmin {
		row = s.db.QueryRow(`SELECT id,owner,name,desc,head,ctime,mtime,size,files,encrypted FROM repos WHERE id=?`, id)
	} else {
		row = s.db.QueryRow(`SELECT id,owner,name,desc,head,ctime,mtime,size,files,encrypted FROM repos WHERE id=? AND owner=?`, id, userID)
	}
	return scanRepo(row)
}

// ListRepos returns all libraries visible to the user.
func (s *Store) ListRepos(userID string, isAdmin bool) ([]*Repo, error) {
	var rows *sql.Rows
	var err error
	const cols = `id,owner,name,desc,head,ctime,mtime,size,files,encrypted`
	if isAdmin {
		rows, err = s.db.Query(`SELECT ` + cols + ` FROM repos ORDER BY mtime DESC`)
	} else {
		rows, err = s.db.Query(`SELECT `+cols+` FROM repos WHERE owner=? ORDER BY mtime DESC`, userID)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Repo
	for rows.Next() {
		r := &Repo{}
		var enc int
		if err := rows.Scan(&r.ID, &r.Owner, &r.Name, &r.Desc, &r.Head, &r.CTime, &r.MTime, &r.Size, &r.Files, &enc); err != nil {
			return nil, err
		}
		r.Encrypted = enc != 0
		out = append(out, r)
	}
	return out, rows.Err()
}

// UpdateHead moves a library's head and records the commit.
func (s *Store) UpdateHead(repoID, commitID, userID string, size, files int64, mtime int64) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE repos SET head=?, mtime=?, size=?, files=? WHERE id=?`,
		commitID, mtime, size, files, repoID); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT OR IGNORE INTO repo_log(repo_id,commit_id,user_id,ctime) VALUES(?,?,?,?)`,
		repoID, commitID, userID, mtime); err != nil {
		return err
	}
	return tx.Commit()
}

// RenameRepo changes a library's display name.
func (s *Store) RenameRepo(repoID, owner, name, desc string, mtime int64) error {
	_, err := s.db.Exec(`UPDATE repos SET name=?, desc=?, mtime=? WHERE id=? AND owner=?`,
		name, desc, mtime, repoID, owner)
	return err
}

// DeleteRepo removes a library record (objects stay for GC).
func (s *Store) DeleteRepo(repoID, owner string) error {
	res, err := s.db.Exec(`DELETE FROM repos WHERE id=? AND owner=?`, repoID, owner)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNoRows
	}
	_, err = s.db.Exec(`DELETE FROM repo_log WHERE repo_id=?`, repoID)
	return err
}

func scanRepo(row *sql.Row) (*Repo, error) {
	r := &Repo{}
	var enc int
	if err := row.Scan(&r.ID, &r.Owner, &r.Name, &r.Desc, &r.Head, &r.CTime, &r.MTime, &r.Size, &r.Files, &enc); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNoRows
		}
		return nil, fmt.Errorf("scan repo: %w", err)
	}
	r.Encrypted = enc != 0
	return r, nil
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// UpsertRepoToken returns a stable per-(repo,user) token, minting one on first use.
// This is the "Seafile-Repo-Token" the sync protocol exchanges for access.
func (s *Store) UpsertRepoToken(token, repoID, userID string) error {
	_, err := s.db.Exec(
		`INSERT INTO repo_tokens(token, repo_id, user_id, ctime) VALUES(?,?,?,?)
		 ON CONFLICT(token) DO NOTHING`,
		token, repoID, userID, time.Now().Unix())
	return err
}

// RepoTokenUser resolves a repo token to the user ID that owns it.
func (s *Store) RepoTokenUser(repoID, token string) (string, error) {
	var userID string
	err := s.db.QueryRow(
		`SELECT user_id FROM repo_tokens WHERE token=? AND repo_id=?`, token, repoID).Scan(&userID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return userID, nil
}

// RepoToken returns the token already minted for (repo,user), if any.
func (s *Store) RepoToken(repoID, userID string) (string, error) {
	var token string
	err := s.db.QueryRow(
		`SELECT token FROM repo_tokens WHERE repo_id=? AND user_id=? LIMIT 1`,
		repoID, userID).Scan(&token)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return token, nil
}

// DeleteRepo removes every token of a repo (called when the library is deleted).
func (s *Store) DeleteRepoTokens(repoID string) error {
	_, err := s.db.Exec(`DELETE FROM repo_tokens WHERE repo_id=?`, repoID)
	return err
}
