package core

import (
	"errors"
	"fmt"
	"strings"

	"seafile-go/internal/store"
)

// Sentinel errors for path operations.
var (
	ErrNotFound = errors.New("path not found")
	ErrNotDir   = errors.New("not a directory")
	ErrExists   = errors.New("already exists")
	ErrIsDir    = errors.New("target is a directory")
)

// SplitPath normalises a user-supplied path into components.
// "" and "/" both mean the root directory.
func SplitPath(p string) []string {
	p = strings.Trim(p, "/")
	if p == "" {
		return nil
	}
	parts := strings.Split(p, "/")
	out := make([]string, 0, len(parts))
	for _, s := range parts {
		if s == "" || s == "." {
			continue
		}
		out = append(out, s)
	}
	return out
}

// Tree is a writable view over one library's object graph.
type Tree struct {
	St     store.Store
	RepoID string
}

func (t *Tree) loadDir(id string) (*Dir, error) {
	return LoadDir(t.St, t.RepoID, id)
}

func (t *Tree) saveDir(d *Dir) (string, error) {
	return SaveDirObject(t.St, t.RepoID, d)
}

// Resolve returns the entry at path.
func (t *Tree) Resolve(rootID string, parts []string) (Dirent, error) {
	cur := rootID
	for i, name := range parts {
		d, err := t.loadDir(cur)
		if err != nil {
			return Dirent{}, err
		}
		e, ok := d.Find(name)
		if !ok {
			return Dirent{}, fmt.Errorf("%w: %s", ErrNotFound, strings.Join(parts[:i+1], "/"))
		}
		if i == len(parts)-1 {
			return e, nil
		}
		if !e.IsDir() {
			return Dirent{}, fmt.Errorf("%w: %s", ErrNotDir, strings.Join(parts[:i+1], "/"))
		}
		cur = e.ID
	}
	return Dirent{}, fmt.Errorf("%w: empty path", ErrNotFound)
}

// ResolveDir returns the directory id at path ("" = root).
func (t *Tree) ResolveDir(rootID string, parts []string) (string, error) {
	cur := rootID
	for i, name := range parts {
		d, err := t.loadDir(cur)
		if err != nil {
			return "", err
		}
		e, ok := d.Find(name)
		if !ok {
			return "", fmt.Errorf("%w: %s", ErrNotFound, strings.Join(parts[:i+1], "/"))
		}
		if !e.IsDir() {
			return "", fmt.Errorf("%w: %s", ErrNotDir, strings.Join(parts[:i+1], "/"))
		}
		cur = e.ID
	}
	return cur, nil
}

// Mutate applies fn to the directory that directly contains the last path
// element, then rewrites only the directories along that path.
//
// Unchanged subtrees keep their ids, so the new root id differs only where
// the edit happened — this is what makes history diffs cheap.
func (t *Tree) Mutate(rootID string, parts []string, fn func(parent *Dir, name string) error) (string, error) {
	if len(parts) == 0 {
		return "", fmt.Errorf("cannot mutate the root directory directly")
	}
	return t.mutate(rootID, parts, fn)
}

func (t *Tree) mutate(dirID string, parts []string, fn func(parent *Dir, name string) error) (string, error) {
	d, err := t.loadDir(dirID)
	if err != nil {
		return "", err
	}
	name := parts[len(parts)-1]
	if len(parts) == 1 {
		if err := fn(d, name); err != nil {
			return "", err
		}
		return t.saveDir(d)
	}
	e, ok := d.Find(parts[0])
	if !ok {
		return "", fmt.Errorf("%w: %s", ErrNotFound, parts[0])
	}
	if !e.IsDir() {
		return "", fmt.Errorf("%w: %s", ErrNotDir, parts[0])
	}
	newID, err := t.mutate(e.ID, parts[1:], fn)
	if err != nil {
		return "", err
	}
	for i := range d.Entries {
		if d.Entries[i].Name == parts[0] {
			d.Entries[i].ID = newID
			break
		}
	}
	return t.saveDir(d)
}

// Upsert inserts or replaces an entry by name.
func (t *Tree) Upsert(rootID string, parts []string, e Dirent) (string, error) {
	return t.Mutate(rootID, parts, func(d *Dir, name string) error {
		e.Name = name
		for i := range d.Entries {
			if d.Entries[i].Name == name {
				d.Entries[i] = e
				return nil
			}
		}
		d.Entries = append(d.Entries, e)
		return nil
	})
}

// Remove deletes an entry.
func (t *Tree) Remove(rootID string, parts []string) (string, error) {
	return t.Mutate(rootID, parts, func(d *Dir, name string) error {
		for i := range d.Entries {
			if d.Entries[i].Name == name {
				d.Entries = append(d.Entries[:i], d.Entries[i+1:]...)
				return nil
			}
		}
		return fmt.Errorf("%w: %s", ErrNotFound, name)
	})
}

// Mkdir creates a directory tree (like mkdir -p), returning the new root and
// whether anything changed.
func (t *Tree) Mkdir(rootID string, parts []string, mtime int64) (string, bool, error) {
	if len(parts) == 0 {
		return rootID, false, fmt.Errorf("invalid directory name")
	}
	return t.mkdirRec(rootID, parts, mtime)
}

func (t *Tree) mkdirRec(dirID string, parts []string, mtime int64) (string, bool, error) {
	d, err := t.loadDir(dirID)
	if err != nil {
		return "", false, err
	}
	name := parts[0]
	if e, ok := d.Find(name); ok {
		if !e.IsDir() {
			return "", false, fmt.Errorf("%w: %s", ErrExists, name)
		}
		if len(parts) == 1 {
			return dirID, false, nil
		}
		childID, changed, err := t.mkdirRec(e.ID, parts[1:], mtime)
		if err != nil {
			return "", false, err
		}
		if !changed {
			return dirID, false, nil
		}
		for i := range d.Entries {
			if d.Entries[i].Name == name {
				d.Entries[i].ID = childID
			}
		}
		id, err := t.saveDir(d)
		return id, true, err
	}

	// Missing entry: build the whole subtree for this name bottom-up.
	var newID string
	if len(parts) == 1 {
		newID = EmptyID
	} else {
		inner, err := t.buildTree(parts)
		if err != nil {
			return "", false, err
		}
		newID = inner
	}
	d.Entries = append(d.Entries, Dirent{ID: newID, Mode: ModeDir, Name: name, Mtime: mtime})
	id, err := t.saveDir(d)
	return id, true, err
}

// buildTree materialises the directory named parts[0] with the rest of parts
// nested inside it, and returns the id of that directory.
//
// buildTree(["a","b"]) -> a directory object containing b -> EmptyID
// buildTree(["a"])     -> EmptyID (the directory itself is empty)
func (t *Tree) buildTree(parts []string) (string, error) {
	if len(parts) == 1 {
		return EmptyID, nil
	}
	inner, err := t.buildTree(parts[1:])
	if err != nil {
		return "", err
	}
	d := &Dir{Entries: []Dirent{{ID: inner, Mode: ModeDir, Name: parts[1], Mtime: 0}}}
	return t.saveDir(d)
}

// Rename renames or moves an entry within the same tree.
// from and to are full paths; moving across directories is supported.
func (t *Tree) Rename(rootID string, from, to []string) (string, error) {
	if len(from) == 0 || len(to) == 0 {
		return "", fmt.Errorf("invalid path")
	}
	e, err := t.Resolve(rootID, from)
	if err != nil {
		return "", err
	}
	// remove from the source, then insert at the destination
	newRoot, err := t.Remove(rootID, from)
	if err != nil {
		return "", err
	}
	e.Name = to[len(to)-1]
	return t.Upsert(newRoot, to, e)
}
