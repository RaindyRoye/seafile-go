package store

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// Local keeps objects on a local filesystem with Seafile's on-disk layout.
type Local struct {
	root string
}

// NewLocal opens (and creates) a local object store.
func NewLocal(root string) (*Local, error) {
	if root == "" {
		return nil, errors.New("store: empty root")
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(abs, 0o755); err != nil {
		return nil, err
	}
	return &Local{root: abs}, nil
}

// Root returns the store root directory.
func (l *Local) Root() string { return l.root }

func validRepoID(repoID string) bool {
	if repoID == "" || len(repoID) > 64 {
		return false
	}
	if strings.ContainsAny(repoID, `/\`) || repoID == "." || repoID == ".." {
		return false
	}
	return true
}

func validID(id string) bool {
	if len(id) != 40 {
		return false
	}
	for _, c := range id {
		if (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') {
			continue
		}
		return false
	}
	return true
}

func (l *Local) path(kind Kind, repoID, id string) (string, error) {
	if !validRepoID(repoID) || !validID(id) {
		return "", ErrBadID
	}
	switch kind {
	case Blocks, Fs, Commits:
	default:
		return "", fmt.Errorf("store: unknown kind %q", kind)
	}
	return filepath.Join(l.root, string(kind), repoID, id[:2], id[2:]), nil
}

func (l *Local) Has(kind Kind, repoID, id string) (bool, error) {
	p, err := l.path(kind, repoID, id)
	if err != nil {
		return false, err
	}
	st, err := os.Stat(p)
	if err == nil {
		return st.Mode().IsRegular(), nil
	}
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return false, err
}

func (l *Local) Put(kind Kind, repoID, id string, data []byte) error {
	p, err := l.path(kind, repoID, id)
	if err != nil {
		return err
	}
	if st, err := os.Stat(p); err == nil && st.Size() == int64(len(data)) {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(p), ".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, p)
}

func (l *Local) Get(kind Kind, repoID, id string) ([]byte, error) {
	p, err := l.path(kind, repoID, id)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(p)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNotFound
	}
	return data, err
}

func (l *Local) Size(kind Kind, repoID, id string) (int64, error) {
	p, err := l.path(kind, repoID, id)
	if err != nil {
		return 0, err
	}
	st, err := os.Stat(p)
	if errors.Is(err, fs.ErrNotExist) {
		return 0, ErrNotFound
	}
	if err != nil {
		return 0, err
	}
	return st.Size(), nil
}

func (l *Local) Walk(kind Kind, repoID string, fn func(id string, size int64) error) error {
	if !validRepoID(repoID) {
		return ErrBadID
	}
	base := filepath.Join(l.root, string(kind), repoID)
	dirs, err := os.ReadDir(base)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, d := range dirs {
		if !d.IsDir() || len(d.Name()) != 2 {
			continue
		}
		entries, err := os.ReadDir(filepath.Join(base, d.Name()))
		if err != nil {
			return err
		}
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			name := e.Name()
			if len(name) != 38 {
				continue // temp files and stray artefacts
			}
			id := d.Name() + name
			if !validID(id) {
				continue
			}
			st, err := e.Info()
			if err != nil {
				return err
			}
			if err := fn(id, st.Size()); err != nil {
				return err
			}
		}
	}
	return nil
}
