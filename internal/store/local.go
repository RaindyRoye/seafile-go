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

	// relaxed skips fsync on individual objects; Sync() flushes them all at
	// once. Used for bulk uploads where the commit is written after Sync().
	relaxed bool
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

// SetRelaxed enables batched durability: objects are written atomically but
// without fsync. Call Sync() before persisting a commit.
func (l *Local) SetRelaxed(v bool) { l.relaxed = v }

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
	return l.put(kind, repoID, id, data, !l.relaxed)
}

// PutDurable writes an object and flushes it to stable storage regardless of
// the store's relaxed mode. Used for commit objects, which must survive a
// crash after the blocks they reference have been synced.
func (l *Local) PutDurable(kind Kind, repoID, id string, data []byte) error {
	return l.put(kind, repoID, id, data, true)
}

func (l *Local) put(kind Kind, repoID, id string, data []byte, fsync bool) error {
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
	if !fsync {
		if err := tmp.Close(); err != nil {
			return err
		}
		return os.Rename(tmpName, p)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, p); err != nil {
		return err
	}
	return syncDir(filepath.Dir(p))
}

// Sync flushes every object written so far to stable storage. It is a no-op
// when the platform has no syncfs; individual objects are still atomic.
func (l *Local) Sync() error {
	return syncDir(l.root)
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

// Rewrite replaces an object's bytes in place (atomic temp+rename). Used by the
// M2 migration that moves legacy raw fs objects to the compressed layout; ids
// never change because they hash the uncompressed JSON.
func (l *Local) Rewrite(kind Kind, repoID, id string, data []byte) error {
	return l.put(kind, repoID, id, data, !l.relaxed)
}

// Remove deletes one object. gc calls it after proving the id unreachable.
func (l *Local) Remove(kind Kind, repoID, id string) error {
	p, err := l.path(kind, repoID, id)
	if err != nil {
		return err
	}
	if err := os.Remove(p); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	return nil
}

// ModTime reports when an object was written, so gc can spare objects that an
// in-flight upload created seconds ago.
func (l *Local) ModTime(kind Kind, repoID, id string) (int64, error) {
	p, err := l.path(kind, repoID, id)
	if err != nil {
		return 0, err
	}
	st, err := os.Stat(p)
	if err != nil {
		return 0, err
	}
	return st.ModTime().Unix(), nil
}
