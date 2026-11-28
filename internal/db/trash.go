package db

import (
	"database/sql"
	"errors"
	"time"
)

// ErrNoTrashEntry is returned when a trash id does not belong to the library.
var ErrNoTrashEntry = errors.New("db: no such trash entry")

// AddTrash records a deleted entry. The caller has already resolved the
// dirent, so this is a plain insert.
func (s *Store) AddTrash(t *TrashItem) error {
	if t.DeletedAt == 0 {
		t.DeletedAt = time.Now().Unix()
	}
	_, err := s.db.Exec(`INSERT INTO trash
		(id, repo_id, path, name, kind, obj_id, size, mtime, deleted_at, deleted_by)
		VALUES (?,?,?,?,?,?,?,?,?,?)`,
		t.ID, t.RepoID, t.Path, t.Name, t.Kind, t.ObjID, t.Size, t.MTime, t.DeletedAt, t.DeletedBy)
	return err
}

// ListTrash returns a library's recycle bin, newest first.
func (s *Store) ListTrash(repoID string) ([]*TrashItem, error) {
	rows, err := s.db.Query(`SELECT id, repo_id, path, name, kind, obj_id, size, mtime, deleted_at, deleted_by
		FROM trash WHERE repo_id = ? ORDER BY deleted_at DESC, rowid DESC`, repoID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*TrashItem{}
	for rows.Next() {
		t := &TrashItem{}
		if err := rows.Scan(&t.ID, &t.RepoID, &t.Path, &t.Name, &t.Kind, &t.ObjID,
			&t.Size, &t.MTime, &t.DeletedAt, &t.DeletedBy); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// TrashByID looks up one entry, scoped to the library so an id from another
// library cannot be replayed.
func (s *Store) TrashByID(repoID, id string) (*TrashItem, error) {
	t := &TrashItem{}
	err := s.db.QueryRow(`SELECT id, repo_id, path, name, kind, obj_id, size, mtime, deleted_at, deleted_by
		FROM trash WHERE repo_id = ? AND id = ?`, repoID, id).
		Scan(&t.ID, &t.RepoID, &t.Path, &t.Name, &t.Kind, &t.ObjID, &t.Size, &t.MTime, &t.DeletedAt, &t.DeletedBy)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNoTrashEntry
	}
	if err != nil {
		return nil, err
	}
	return t, nil
}

// DeleteTrash removes one entry from the bin. The objects it referenced become
// unreachable and are reclaimed by the next gc run.
func (s *Store) DeleteTrash(repoID, id string) error {
	res, err := s.db.Exec(`DELETE FROM trash WHERE repo_id = ? AND id = ?`, repoID, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNoTrashEntry
	}
	return nil
}

// EmptyTrash drops every entry of a library and reports how many.
func (s *Store) EmptyTrash(repoID string) (int, error) {
	res, err := s.db.Exec(`DELETE FROM trash WHERE repo_id = ?`, repoID)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

// PurgeTrashBefore enforces the retention window: entries deleted before the
// cutoff are dropped and returned so the caller can report them.
func (s *Store) PurgeTrashBefore(repoID string, cutoff int64) ([]*TrashItem, error) {
	items, err := s.listTrashBefore(repoID, cutoff)
	if err != nil {
		return nil, err
	}
	if len(items) == 0 {
		return nil, nil
	}
	if _, err := s.db.Exec(`DELETE FROM trash WHERE repo_id = ? AND deleted_at < ?`, repoID, cutoff); err != nil {
		return nil, err
	}
	return items, nil
}

func (s *Store) listTrashBefore(repoID string, cutoff int64) ([]*TrashItem, error) {
	rows, err := s.db.Query(`SELECT id, repo_id, path, name, kind, obj_id, size, mtime, deleted_at, deleted_by
		FROM trash WHERE repo_id = ? AND deleted_at < ?`, repoID, cutoff)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*TrashItem{}
	for rows.Next() {
		t := &TrashItem{}
		if err := rows.Scan(&t.ID, &t.RepoID, &t.Path, &t.Name, &t.Kind, &t.ObjID,
			&t.Size, &t.MTime, &t.DeletedAt, &t.DeletedBy); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// AllTrash returns every entry across libraries; gc uses it to keep deleted
// content reachable while the bin still holds it.
func (s *Store) AllTrash() ([]*TrashItem, error) {
	rows, err := s.db.Query(`SELECT id, repo_id, path, name, kind, obj_id, size, mtime, deleted_at, deleted_by
		FROM trash`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*TrashItem{}
	for rows.Next() {
		t := &TrashItem{}
		if err := rows.Scan(&t.ID, &t.RepoID, &t.Path, &t.Name, &t.Kind, &t.ObjID,
			&t.Size, &t.MTime, &t.DeletedAt, &t.DeletedBy); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// RepoIDs returns every library id, for maintenance commands.
func (s *Store) RepoIDs() ([]string, error) {
	rows, err := s.db.Query(`SELECT id FROM repos`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// BackdateTrash moves an entry's deletion time into the past. It exists so the
// retention sweep can be exercised without waiting 30 days; nothing in the
// server calls it.
func (s *Store) BackdateTrash(repoID, id string, days int) (int64, error) {
	at := time.Now().Add(-time.Duration(days) * 24 * time.Hour).Unix()
	res, err := s.db.Exec(`UPDATE trash SET deleted_at = ? WHERE repo_id = ? AND id = ?`, at, repoID, id)
	if err != nil {
		return 0, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return 0, ErrNoTrashEntry
	}
	return at, nil
}
