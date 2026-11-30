package db

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	_ "github.com/go-sql-driver/mysql"
	_ "modernc.org/sqlite"
)

// Store wraps the metadata database (accounts, libraries, history pointers).
type Store struct {
	db  *sql.DB
	drv string // "sqlite" or "mysql"

	// A very short token cache absorbs the several API calls a web page makes
	// with the same session in a burst. Deletes are explicit, and entries are
	// revalidated against their original token expiry before every hit.
	tokenMu    sync.RWMutex
	tokenCache map[string]tokenCacheEntry
}

type tokenCacheEntry struct {
	user    User
	until   time.Time
	expires int64
}

const tokenCacheTTL = 3 * time.Second
const tokenCacheMax = 4096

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
	// a fresh target directory is normal during a migration; create it rather
	// than failing with "unable to open database file"
	if path != ":memory:" {
		if dir := filepath.Dir(path); dir != "" && dir != "." {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return nil, err
			}
		}
	}
	dsn := path
	if path != ":memory:" {
		// WAL allows concurrent readers with one writer. busy_timeout absorbs
		// writer contention instead of failing requests.
		dsn = path + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=cache_size(-20000)"
	}
	d, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	d.SetMaxOpenConns(1)
	if _, err := d.Exec(schemaSQLite); err != nil {
		d.Close()
		return nil, err
	}
	s := &Store{db: d, drv: "sqlite", tokenCache: map[string]tokenCacheEntry{}}
	if err := s.migrate(); err != nil {
		d.Close()
		return nil, err
	}
	return s, nil
}

// OpenMySQL opens the metadata database on a MySQL server. The importer uses
// this to land a copied-over Seafile library list in place, and multi-instance
// deployments need it because SQLite only tolerates one writer.
func OpenMySQL(dsn string) (*Store, error) {
	d, err := sql.Open("mysql", dsn)
	if err != nil {
		return nil, err
	}
	d.SetMaxOpenConns(16)
	d.SetMaxIdleConns(8)
	if err := d.Ping(); err != nil {
		d.Close()
		return nil, err
	}
	if _, err := d.Exec(schemaMySQL); err != nil {
		d.Close()
		return nil, err
	}
	s := &Store{db: d, drv: "mysql", tokenCache: map[string]tokenCacheEntry{}}
	if err := s.migrate(); err != nil {
		d.Close()
		return nil, err
	}
	return s, nil
}

// OpenDSN opens either flavour: a "mysql://" DSN goes to MySQL, anything else
// is treated as a SQLite file path.
func OpenDSN(dsn string) (*Store, error) {
	if strings.HasPrefix(dsn, "mysql://") {
		return OpenMySQL(strings.TrimPrefix(dsn, "mysql://"))
	}
	return Open(dsn)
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

// UpdatePassword replaces an account's stored hash (used when a legacy
// official hash is upgraded to bcrypt on login).
func (s *Store) UpdatePassword(userID, hash string) error {
	_, err := s.db.Exec(`UPDATE users SET passwd=? WHERE id=?`, hash, userID)
	return err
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
	now := time.Now()
	if s.tokenCache != nil {
		s.tokenMu.RLock()
		e, ok := s.tokenCache[token]
		s.tokenMu.RUnlock()
		if ok && now.Before(e.until) && (e.expires <= 0 || now.Unix() <= e.expires) {
			u := e.user
			return &u, nil
		}
	}
	var u User
	var admin int
	var expires int64
	err := s.db.QueryRow(`SELECT u.id,u.email,u.name,u.passwd,u.is_admin,u.ctime,t.expires
		FROM tokens t JOIN users u ON u.id=t.user_id WHERE t.token=?`, token).
		Scan(&u.ID, &u.Email, &u.Name, &u.Passwd, &admin, &u.CTime, &expires)
	if errors.Is(err, sql.ErrNoRows) {
		s.tokenMu.Lock()
		delete(s.tokenCache, token)
		s.tokenMu.Unlock()
		return nil, ErrNoRows
	}
	if err != nil {
		return nil, err
	}
	if expires > 0 && now.Unix() > expires {
		s.tokenMu.Lock()
		delete(s.tokenCache, token)
		s.tokenMu.Unlock()
		return nil, ErrNoRows
	}
	u.IsAdmin = admin != 0
	s.tokenMu.Lock()
	if len(s.tokenCache) >= tokenCacheMax {
		for k, v := range s.tokenCache {
			if now.After(v.until) {
				delete(s.tokenCache, k)
			}
		}
		if len(s.tokenCache) >= tokenCacheMax {
			for k := range s.tokenCache {
				delete(s.tokenCache, k)
				break
			}
		}
	}
	s.tokenCache[token] = tokenCacheEntry{user: u, until: now.Add(tokenCacheTTL), expires: expires}
	s.tokenMu.Unlock()
	return &u, nil
}

// DeleteToken revokes a session.
func (s *Store) DeleteToken(token string) error {
	_, err := s.db.Exec(`DELETE FROM tokens WHERE token=?`, token)
	s.tokenMu.Lock()
	delete(s.tokenCache, token)
	s.tokenMu.Unlock()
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

	// GroupID marks a group-owned library: the group, not a user, is the
	// owner, and GroupPerm is the permission every member gets.
	GroupID   string `json:"group_id,omitempty"`
	GroupPerm string `json:"group_permission,omitempty"`

	// filled in for listings: the caller's effective rights. The owner always
	// gets "rw"; a share can grant "r" or "rw". An admin gets "r" on foreign
	// libraries unless an explicit share elevates it.
	Perm      string `json:"permission"`
	ShareType string `json:"share_type,omitempty"` // "personal" | "shared" | "s-group" | "admin"
	AdminView bool   `json:"admin_view,omitempty"`

	// OwnerName / OwnerEmail are filled in only by the admin all-library view.
	OwnerName  string `json:"owner_name,omitempty"`
	OwnerEmail string `json:"owner_email,omitempty"`

	// LibNeedDecrypt is a view-level flag for an encrypted library whose
	// password this user has not supplied yet.
	LibNeedDecrypt bool `json:"lib_need_decrypt,omitempty"`
}

// CreateRepo inserts a library.
func (s *Store) CreateRepo(r *Repo) error {
	if r.GroupID != "" && r.GroupPerm != PermRO {
		r.GroupPerm = PermRW
	}
	_, err := s.db.Exec(`INSERT INTO repos(id,owner,name,desc,head,ctime,mtime,size,files,encrypted,group_id,group_perm)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`,
		r.ID, r.Owner, r.Name, r.Desc, r.Head, r.CTime, r.MTime, r.Size, r.Files,
		boolInt(r.Encrypted), r.GroupID, r.GroupPerm)
	return err
}

// RepoByID returns a library the user may read.
// RepoByID returns a library the caller can actually reach: their own, one
// shared with them, or any library for an admin. Admin access to a foreign
// library is read-only unless a direct/group share grants rw, so the admin
// console can inspect data without silently mutating it.
func (s *Store) RepoByID(id, userID string, isAdmin bool) (*Repo, error) {
	defaultPerm := ""
	if isAdmin {
		defaultPerm = PermRO
	}
	var enc int
	var perm sql.NullString
	r := &Repo{}
	// One query resolves the row and the strongest grant. This is on every
	// file/dir/preview request, so avoiding the old RepoByID+RepoPerm chain
	// matters more than the extra CASE expression.
	err := s.db.QueryRow(`SELECT r.id,r.owner,r.name,r.desc,r.head,r.ctime,r.mtime,r.size,r.files,r.encrypted,r.group_id,r.group_perm,
		CASE WHEN r.owner = ? THEN 'rw'
		     WHEN r.group_id <> '' AND EXISTS (SELECT 1 FROM group_members m
		         WHERE m.group_id=r.group_id AND m.user_id=?) THEN
		         CASE WHEN r.group_perm='r' THEN 'r' ELSE 'rw' END
		     ELSE COALESCE((SELECT CASE MAX(CASE sh.permission WHEN 'rw' THEN 3 ELSE 1 END)
		             WHEN 3 THEN 'rw' WHEN 1 THEN 'r' END
		         FROM repo_shares sh
		         WHERE sh.repo_id = r.id AND (
		             (sh.share_type='user' AND sh.target_id = ?) OR
		             (sh.share_type='group' AND sh.target_id IN
		                 (SELECT m.group_id FROM group_members m WHERE m.user_id = ?)))), ?)
		END AS perm
		FROM repos r WHERE r.id=?`, userID, userID, userID, userID, defaultPerm, id).
		Scan(&r.ID, &r.Owner, &r.Name, &r.Desc, &r.Head, &r.CTime, &r.MTime, &r.Size, &r.Files, &enc,
			&r.GroupID, &r.GroupPerm, &perm)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNoRows
	}
	if err != nil {
		return nil, fmt.Errorf("scan repo: %w", err)
	}
	r.Encrypted = enc != 0
	if !perm.Valid || perm.String == "" {
		return nil, ErrNoRepo
	}
	r.Perm = perm.String
	switch {
	case r.GroupID != "":
		r.ShareType = "s-group"
	case r.Owner == userID:
		r.ShareType = "personal"
	case isAdmin && r.Perm == PermRO:
		r.ShareType = "admin"
		r.AdminView = true
	default:
		r.ShareType = "shared"
	}
	return r, nil
}

// ListVisibleRepos returns the libraries a user normally sees: owned ones,
// direct shares and group shares. It is the list used by the web sidebar and
// the official client protocol.
func (s *Store) ListVisibleRepos(userID string) ([]*Repo, error) {
	return s.listRepos(userID, false)
}

// ListAllRepos returns every library on the server for the admin console.
// Effective permissions are still user-scoped: a foreign library defaults to
// read-only, and only an explicit direct/group grant can make it writable.
func (s *Store) ListAllRepos(userID string) ([]*Repo, error) {
	return s.listRepos(userID, true)
}

// ListRepos keeps the old signature for internal import/bootstrap callers.
// Admin listings are the all-library view; normal callers see visible only.
func (s *Store) ListRepos(userID string, isAdmin bool) ([]*Repo, error) {
	if isAdmin {
		return s.ListAllRepos(userID)
	}
	return s.ListVisibleRepos(userID)
}

func (s *Store) listRepos(userID string, adminView bool) ([]*Repo, error) {
	const cols = `r.id,r.owner,r.name,r.desc,r.head,r.ctime,r.mtime,r.size,r.files,r.encrypted,r.group_id,r.group_perm`
	selectCols := cols
	from := ` FROM repos r`
	defaultPerm := `''`
	if adminView {
		// The admin console needs the human owner, not just the opaque user id.
		selectCols += `,COALESCE(u.name,''),COALESCE(u.email,'')`
		from = ` FROM repos r LEFT JOIN users u ON u.id = r.owner`
		defaultPerm = `'r'`
	}
	// One query, so a library reachable both by a group share and by group
	// ownership cannot appear twice. The CASE keeps the strongest grant:
	// own > group-owned permission > direct/group share > admin-view default.
	query := `SELECT ` + selectCols + `,
		CASE WHEN r.owner = ? THEN 'rw'
		     WHEN r.group_id <> '' AND r.group_id IN
		         (SELECT m.group_id FROM group_members m WHERE m.user_id = ?) THEN r.group_perm
		     ELSE COALESCE((SELECT CASE MAX(CASE sh.permission WHEN 'rw' THEN 3 ELSE 1 END)
		             WHEN 3 THEN 'rw' WHEN 1 THEN 'r' END
		         FROM repo_shares sh
		         WHERE sh.repo_id = r.id AND (
		             (sh.share_type='user' AND sh.target_id = ?) OR
		             (sh.share_type='group' AND sh.target_id IN
		                 (SELECT m.group_id FROM group_members m WHERE m.user_id = ?)))), ` + defaultPerm + `)
		END AS perm` + from + ` ORDER BY r.mtime DESC`
	rows, err := s.db.Query(query, userID, userID, userID, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*Repo{}
	for rows.Next() {
		r := &Repo{}
		var enc int
		var perm string
		if adminView {
			if err := rows.Scan(&r.ID, &r.Owner, &r.Name, &r.Desc, &r.Head, &r.CTime, &r.MTime,
				&r.Size, &r.Files, &enc, &r.GroupID, &r.GroupPerm, &r.OwnerName, &r.OwnerEmail, &perm); err != nil {
				return nil, err
			}
		} else {
			if err := rows.Scan(&r.ID, &r.Owner, &r.Name, &r.Desc, &r.Head, &r.CTime, &r.MTime,
				&r.Size, &r.Files, &enc, &r.GroupID, &r.GroupPerm, &perm); err != nil {
				return nil, err
			}
		}
		if perm == "" {
			continue
		}
		r.Perm = perm
		r.Encrypted = enc != 0
		switch {
		case r.GroupID != "":
			r.ShareType = "s-group"
		case r.Owner == userID:
			r.ShareType = "personal"
		case adminView && perm == PermRO:
			// Admin can inspect it, but has no owner/group/share grant.
			r.ShareType = "admin"
			r.AdminView = true
		default:
			r.ShareType = "shared"
		}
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
	if _, err := tx.Exec(s.insertIgnoreSQL(`INSERT INTO repo_log(repo_id,commit_id,user_id,ctime) VALUES(?,?,?,?)`),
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
	if err := row.Scan(&r.ID, &r.Owner, &r.Name, &r.Desc, &r.Head, &r.CTime, &r.MTime, &r.Size, &r.Files, &enc,
		&r.GroupID, &r.GroupPerm); err != nil {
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
	return s.insertIgnore(`INSERT INTO repo_tokens(token, repo_id, user_id, ctime) VALUES(?,?,?,?)`,
		token, repoID, userID, time.Now().Unix())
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
