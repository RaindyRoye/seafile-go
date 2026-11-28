package db

import (
	"errors"
	"time"
)

// Star is a starred (favourited) file, folder, or the library root itself.
// Seafile keeps one row per (user, repo, path); directory entries end with a
// slash, file entries do not, and the root is "/".
type Star struct {
	Email  string
	RepoID string
	Path   string
	IsDir  bool
	OrgID  int
	CTime  int64
}

var ErrNoStar = errors.New("db: starred item not found")

func (s *Store) AddStar(st *Star) error {
	if st.CTime == 0 {
		st.CTime = time.Now().Unix()
	}
	_, err := s.db.Exec(s.upsertStarSQL(), st.Email, st.RepoID, st.Path, boolInt(st.IsDir), st.OrgID, st.CTime)
	return err
}

func (s *Store) DeleteStar(email, repoID, path string) error {
	res, err := s.db.Exec(`DELETE FROM starred WHERE email=? AND repo_id=? AND path=?`, email, repoID, path)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNoStar
	}
	return nil
}

func (s *Store) StarByPath(email, repoID, path string) (*Star, error) {
	row := s.db.QueryRow(`SELECT email, repo_id, path, is_dir, org_id, ctime FROM starred
		WHERE email=? AND repo_id=? AND path=?`, email, repoID, path)
	var st Star
	var dir int
	if err := row.Scan(&st.Email, &st.RepoID, &st.Path, &dir, &st.OrgID, &st.CTime); err != nil {
		if errors.Is(err, ErrNoRows) {
			return nil, ErrNoStar
		}
		return nil, err
	}
	st.IsDir = dir != 0
	return &st, nil
}

func (s *Store) ListStars(email string) ([]Star, error) {
	rows, err := s.db.Query(`SELECT email, repo_id, path, is_dir, org_id, ctime FROM starred
		WHERE email=? ORDER BY ctime DESC`, email)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Star
	for rows.Next() {
		var st Star
		var dir int
		if err := rows.Scan(&st.Email, &st.RepoID, &st.Path, &dir, &st.OrgID, &st.CTime); err != nil {
			return nil, err
		}
		st.IsDir = dir != 0
		out = append(out, st)
	}
	return out, rows.Err()
}
