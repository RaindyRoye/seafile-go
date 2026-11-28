package core

import (
	"fmt"
	"io"

	"seafile-go/internal/store"
)

// ReadFile streams a whole file object to w.
func ReadFile(st store.Store, repoID string, f *File, w io.Writer) (int64, error) {
	return ReadRange(st, repoID, f, 0, -1, w)
}

// ReadRange writes bytes [start, start+length) of the file to w.
// A negative length means "to the end of the file".
func ReadRange(st store.Store, repoID string, f *File, start, length int64, w io.Writer) (int64, error) {
	if start < 0 {
		return 0, fmt.Errorf("negative range start")
	}
	if start >= f.Size {
		return 0, nil
	}
	end := f.Size
	if length >= 0 && start+length < end {
		end = start + length
	}

	var written, pos int64
	for _, id := range f.BlockIDs {
		size, err := st.Size(store.Blocks, repoID, id)
		if err != nil {
			return written, fmt.Errorf("block %s: %w", id, err)
		}
		blockEnd := pos + size
		if blockEnd <= start {
			pos = blockEnd
			continue
		}
		if pos >= end {
			break
		}
		data, err := st.Get(store.Blocks, repoID, id)
		if err != nil {
			return written, err
		}
		lo := int64(0)
		if start > pos {
			lo = start - pos
		}
		hi := int64(size)
		if end < blockEnd {
			hi = end - pos
		}
		if lo < hi {
			n, err := w.Write(data[lo:hi])
			written += int64(n)
			if err != nil {
				return written, err
			}
		}
		pos = blockEnd
	}
	return written, nil
}

// TreeStats totals files/bytes of a tree.
type TreeStats struct {
	Files int64
	Bytes int64
	Dirs  int64
}

// Stats walks a tree and totals files and bytes. Only directory objects are
// read: dirents already carry the size of regular files.
func (t *Tree) Stats(rootID string) (TreeStats, error) {
	var s TreeStats
	seen := map[string]bool{}
	var walk func(id string) error
	walk = func(id string) error {
		if seen[id] {
			return nil
		}
		seen[id] = true
		s.Dirs++
		if id == EmptyID {
			return nil
		}
		d, err := t.loadDir(id)
		if err != nil {
			return err
		}
		for _, e := range d.Entries {
			if e.IsDir() {
				if err := walk(e.ID); err != nil {
					return err
				}
				continue
			}
			s.Files++
			s.Bytes += e.Size
		}
		return nil
	}
	if err := walk(rootID); err != nil {
		return s, err
	}
	return s, nil
}
