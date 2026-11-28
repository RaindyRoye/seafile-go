package db

// SeaDoc identifies a document by a UUID that survives renames: the mapping
// (uuid -> repo, parent path, filename) is what seahub calls FileUUIDMap. The
// sdoc-server only ever sees the UUID, so it is the server's job to keep this
// table in step with the file tree.

import (
	"crypto/md5"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"fmt"
	"strings"
)

// FileUUID is one row of the document-identity map.
type FileUUID struct {
	UUID       string
	RepoID     string
	ParentPath string
	Filename   string
	IsDir      bool
	PathMD5    string
}

func uuidPathMD5(repoID, parentPath string) string {
	sum := md5.Sum([]byte(repoID + parentPath))
	return hex.EncodeToString(sum[:])
}

func newUUID36() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}

// NormalizeParentPath is the form stored in the map: "/" or "/a/b", no trailing
// slash.
func NormalizeParentPath(p string) string {
	p = "/" + strings.Trim(p, "/")
	return p
}

// FileUUIDByUUID looks a document up by its UUID.
func (s *Store) FileUUIDByUUID(uuid string) (*FileUUID, error) {
	row := s.db.QueryRow(`SELECT uuid,repo_id,parent_path,filename,is_dir,path_md5
		FROM file_uuid_map WHERE uuid=?`, uuid)
	var f FileUUID
	var isDir int
	if err := row.Scan(&f.UUID, &f.RepoID, &f.ParentPath, &f.Filename, &isDir, &f.PathMD5); err != nil {
		if err == sql.ErrNoRows {
			return nil, ErrNoRepo
		}
		return nil, err
	}
	f.IsDir = isDir != 0
	return &f, nil
}

// FileUUIDByPath returns the UUID already assigned to a path, or ErrNoRepo.
func (s *Store) FileUUIDByPath(repoID, path string, isDir bool) (*FileUUID, error) {
	parent, name := splitRepoPath(path)
	parent = NormalizeParentPath(parent)
	row := s.db.QueryRow(`SELECT uuid,repo_id,parent_path,filename,is_dir,path_md5
		FROM file_uuid_map WHERE path_md5=? AND filename=? AND is_dir=?`,
		uuidPathMD5(repoID, parent), name, flagInt(isDir))
	var f FileUUID
	var id int
	if err := row.Scan(&f.UUID, &f.RepoID, &f.ParentPath, &f.Filename, &id, &f.PathMD5); err != nil {
		if err == sql.ErrNoRows {
			return nil, ErrNoRepo
		}
		return nil, err
	}
	f.IsDir = id != 0
	return &f, nil
}

// EnsureFileUUID returns the UUID for a path, creating one when this is the
// first time SeaDoc sees the document. The UUID is stable from then on, so a
// rename keeps the same document identity from the editor's point of view.
func (s *Store) EnsureFileUUID(repoID, parentPath, filename string, isDir bool) (*FileUUID, error) {
	parent := NormalizeParentPath(parentPath)
	if f, err := s.FileUUIDByPath(repoID, joinRepoPath(parent, filename), isDir); err == nil {
		return f, nil
	}
	uuid, err := newUUID36()
	if err != nil {
		return nil, err
	}
	f := &FileUUID{UUID: uuid, RepoID: repoID, ParentPath: parent, Filename: filename,
		IsDir: isDir, PathMD5: uuidPathMD5(repoID, parent)}
	_, err = s.db.Exec(`INSERT INTO file_uuid_map (uuid,repo_id,parent_path,filename,is_dir,path_md5)
		VALUES (?,?,?,?,?,?)`, f.UUID, f.RepoID, f.ParentPath, f.Filename, flagInt(f.IsDir), f.PathMD5)
	if err != nil {
		// concurrent create: the unique index picks one winner, use it
		if again, e := s.FileUUIDByPath(repoID, joinRepoPath(parent, filename), isDir); e == nil {
			return again, nil
		}
		return nil, err
	}
	return f, nil
}

// MoveFileUUID follows a rename inside the same library so open editor sessions
// keep resolving to the new path. A cross-library move is a new document.
func (s *Store) MoveFileUUID(repoID, oldPath, newPath string, isDir bool) {
	oldParent, oldName := splitRepoPath(oldPath)
	newParent, newName := splitRepoPath(newPath)
	_, _ = s.db.Exec(`UPDATE file_uuid_map SET parent_path=?, filename=?, path_md5=?
		WHERE repo_id=? AND path_md5=? AND filename=? AND is_dir=?`,
		NormalizeParentPath(newParent), newName, uuidPathMD5(repoID, NormalizeParentPath(newParent)),
		repoID, uuidPathMD5(repoID, NormalizeParentPath(oldParent)), oldName, flagInt(isDir))
}

// DeleteFileUUID drops a mapping when the file is deleted; open sessions then
// fail to save instead of writing to a stale path.
func (s *Store) DeleteFileUUID(repoID, path string, isDir bool) {
	parent, name := splitRepoPath(path)
	parent = NormalizeParentPath(parent)
	_, _ = s.db.Exec(`DELETE FROM file_uuid_map WHERE repo_id=? AND path_md5=? AND filename=? AND is_dir=?`,
		repoID, uuidPathMD5(repoID, parent), name, flagInt(isDir))
}

func flagInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func splitRepoPath(p string) (parent, name string) {
	p = "/" + strings.Trim(p, "/")
	if p == "/" {
		return "/", ""
	}
	i := strings.LastIndex(p, "/")
	if i <= 0 {
		return "/", p[1:]
	}
	return p[:i], p[i+1:]
}

func joinRepoPath(parent, name string) string {
	if parent == "/" {
		return "/" + name
	}
	return strings.TrimSuffix(parent, "/") + "/" + name
}
