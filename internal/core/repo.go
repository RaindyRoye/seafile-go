package core

import (
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"seafile-go/internal/chunker"
	"seafile-go/internal/store"
)

// SaveBlock stores one block, skipping the write when it already exists.
func SaveBlock(st store.Store, repoID, id string, data []byte) error {
	has, err := st.Has(store.Blocks, repoID, id)
	if err != nil {
		return err
	}
	if has {
		return nil
	}
	return st.Put(store.Blocks, repoID, id, data)
}

// WriteFile chunks the stream, stores every block plus the file object, and
// returns the resulting object id.
func WriteFile(st store.Store, repoID string, r io.Reader) (*File, error) {
	var ids []string
	res, err := chunker.Split(r, func(b chunker.Block) error {
		id := b.ID()
		if err := SaveBlock(st, repoID, id, b.Data); err != nil {
			return err
		}
		ids = append(ids, id)
		return nil
	})
	if err != nil {
		return nil, err
	}
	f := &File{BlockIDs: ids, Size: res.Size, Version: 1}
	if err := SaveFileObject(st, repoID, f); err != nil {
		return nil, err
	}
	return f, nil
}

// SaveFileObject writes an already-built file object.
func SaveFileObject(st store.Store, repoID string, f *File) error {
	id := f.ID()
	if id == EmptyID {
		return nil // empty files have no object
	}
	if has, err := st.Has(store.Fs, repoID, id); err != nil {
		return err
	} else if has {
		return nil
	}
	zip, err := compressFS(f.Marshal())
	if err != nil {
		return err
	}
	return st.Put(store.Fs, repoID, id, zip)
}

// SaveDirObject writes a directory object (empty dirs are not persisted, their
// id is EmptyID in Seafile).
func SaveDirObject(st store.Store, repoID string, d *Dir) (string, error) {
	id := d.ID()
	if id == EmptyID {
		return id, nil
	}
	if has, err := st.Has(store.Fs, repoID, id); err != nil {
		return "", err
	} else if has {
		return id, nil
	}
	zip, err := compressFS(d.Marshal())
	if err != nil {
		return "", err
	}
	if err := st.Put(store.Fs, repoID, id, zip); err != nil {
		return "", err
	}
	return id, nil
}

// WriteTreeFromDisk builds a directory object (recursively) from a local tree.
func WriteTreeFromDisk(st store.Store, repoID, root, modifier string) (string, error) {
	items, err := os.ReadDir(root)
	if err != nil {
		return "", err
	}
	var d Dir
	for _, it := range items {
		info, err := it.Info()
		if err != nil {
			return "", err
		}
		name := it.Name()
		switch {
		case info.IsDir():
			id, err := WriteTreeFromDisk(st, repoID, filepath.Join(root, name), modifier)
			if err != nil {
				return "", err
			}
			d.Entries = append(d.Entries, Dirent{ID: id, Mode: ModeDir, Name: name, Mtime: info.ModTime().Unix()})
		case info.Mode().IsRegular():
			fh, err := os.Open(filepath.Join(root, name))
			if err != nil {
				return "", err
			}
			f, err := WriteFile(st, repoID, fh)
			fh.Close()
			if err != nil {
				return "", err
			}
			d.Entries = append(d.Entries, Dirent{
				ID: f.ID(), Mode: ModeFile, Name: name, Mtime: info.ModTime().Unix(),
				Modifier: modifier, Size: f.Size, IsRegular: true,
			})
		default:
			// symlinks/devices are out of scope for M0
		}
	}
	return SaveDirObject(st, repoID, &d)
}

// SaveCommit stores a commit object. Commit objects are written durably:
// their blocks must already be on stable storage.
func SaveCommit(st store.Store, c *Commit) error {
	if has, err := st.Has(store.Commits, c.RepoID, c.CommitID); err != nil {
		return err
	} else if has {
		return nil
	}
	data := c.Marshal()
	if d, ok := st.(interface {
		PutDurable(store.Kind, string, string, []byte) error
	}); ok {
		return d.PutDurable(store.Commits, c.RepoID, c.CommitID, data)
	}
	return st.Put(store.Commits, c.RepoID, c.CommitID, data)
}

// LoadCommit reads and parses a commit.
func LoadCommit(st store.Store, repoID, id string) (*Commit, error) {
	data, err := st.Get(store.Commits, repoID, id)
	if err != nil {
		return nil, err
	}
	return ParseCommit(data)
}

// LoadDir reads and parses a directory object (EmptyID yields an empty dir).
func LoadDir(st store.Store, repoID, id string) (*Dir, error) {
	if id == EmptyID {
		return &Dir{Version: 1}, nil
	}
	data, err := st.Get(store.Fs, repoID, id)
	if err != nil {
		return nil, err
	}
	plain, err := decompressFS(data)
	if err != nil {
		return nil, err
	}
	return ParseDir(id, plain)
}

// LoadFile reads and parses a file object.
func LoadFile(st store.Store, repoID, id string) (*File, error) {
	if id == EmptyID {
		return &File{Size: 0, Version: ObjVersion}, nil
	}
	data, err := st.Get(store.Fs, repoID, id)
	if err != nil {
		return nil, err
	}
	plain, err := decompressFS(data)
	if err != nil {
		return nil, err
	}
	return ParseFile(id, plain)
}

// Export materialises a commit into dest, verifying every block hash.
func Export(st store.Store, repoID, commitID, dest string) error {
	c, err := LoadCommit(st, repoID, commitID)
	if err != nil {
		return err
	}
	return exportDir(st, repoID, c.RootID, dest)
}

func exportDir(st store.Store, repoID, dirID, dest string) error {
	if err := os.MkdirAll(dest, 0o755); err != nil {
		return err
	}
	d, err := LoadDir(st, repoID, dirID)
	if err != nil {
		return err
	}
	for _, e := range d.Entries {
		p := filepath.Join(dest, e.Name)
		if e.IsDir() {
			if err := exportDir(st, repoID, e.ID, p); err != nil {
				return err
			}
			continue
		}
		f, err := LoadFile(st, repoID, e.ID)
		if err != nil {
			return err
		}
		if err := writeFileFromBlocks(st, repoID, f, p); err != nil {
			return err
		}
		if e.Mtime > 0 {
			_ = os.Chtimes(p, timeUnix(e.Mtime), timeUnix(e.Mtime))
		}
	}
	return nil
}

func writeFileFromBlocks(st store.Store, repoID string, f *File, path string) error {
	out, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer out.Close()
	var written int64
	for _, id := range f.BlockIDs {
		data, err := st.Get(store.Blocks, repoID, id)
		if err != nil {
			return err
		}
		sum := sha1.Sum(data)
		if got := hex.EncodeToString(sum[:]); got != id {
			return fmt.Errorf("block %s: content hash %s mismatch", id, got)
		}
		n, err := out.Write(data)
		if err != nil {
			return err
		}
		written += int64(n)
	}
	if written != f.Size {
		return fmt.Errorf("file %s: wrote %d bytes, object says %d", path, written, f.Size)
	}
	return nil
}

// FsckReport summarises a repository integrity scan.
type FsckReport struct {
	Commits int
	Dirs    int
	Files   int
	Blocks  int
	Bytes   int64
	Missing []string
	Orphans []string
}

// Fsck walks the commit graph of a library and verifies object/block reachability.
func Fsck(st store.Store, repoID, head string) (*FsckReport, error) {
	r := &FsckReport{}
	seenC := map[string]bool{}
	seenD := map[string]bool{}
	seenF := map[string]bool{}
	seenB := map[string]bool{}

	var walkDir func(id string) error
	walkDir = func(id string) error {
		if seenD[id] {
			return nil
		}
		seenD[id] = true
		if id == EmptyID {
			r.Dirs++
			return nil
		}
		d, err := LoadDir(st, repoID, id)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				r.Missing = append(r.Missing, "fs:"+id)
				return nil
			}
			return err
		}
		r.Dirs++
		for _, e := range d.Entries {
			if e.IsDir() {
				if err := walkDir(e.ID); err != nil {
					return err
				}
				continue
			}
			if seenF[e.ID] {
				continue
			}
			seenF[e.ID] = true
			f, err := LoadFile(st, repoID, e.ID)
			if err != nil {
				if errors.Is(err, store.ErrNotFound) {
					r.Missing = append(r.Missing, "fs:"+e.ID)
					continue
				}
				return err
			}
			r.Files++
			r.Bytes += f.Size
			for _, bid := range f.BlockIDs {
				if seenB[bid] {
					continue
				}
				seenB[bid] = true
				size, err := st.Size(store.Blocks, repoID, bid)
				if err != nil {
					if errors.Is(err, store.ErrNotFound) {
						r.Missing = append(r.Missing, "block:"+bid)
						continue
					}
					return err
				}
				r.Blocks++
				_ = size
			}
		}
		return nil
	}

	queue := []string{head}
	for len(queue) > 0 {
		id := queue[0]
		queue = queue[1:]
		if id == "" || seenC[id] {
			continue
		}
		seenC[id] = true
		c, err := LoadCommit(st, repoID, id)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				r.Missing = append(r.Missing, "commit:"+id)
				continue
			}
			return nil, err
		}
		r.Commits++
		if err := walkDir(c.RootID); err != nil {
			return nil, err
		}
		queue = append(queue, c.ParentID, c.SecondParentID)
	}

	// Orphans: stored ids unreachable from this head.
	report := func(kind store.Kind, seen map[string]bool) error {
		return st.Walk(kind, repoID, func(id string, size int64) error {
			if !seen[id] {
				r.Orphans = append(r.Orphans, string(kind)+":"+id)
			}
			return nil
		})
	}
	if err := report(store.Commits, seenC); err != nil {
		return nil, err
	}
	// fs kind holds both dirs and files
	_ = seenF
	if err := st.Walk(store.Fs, repoID, func(id string, size int64) error {
		if !seenD[id] && !seenF[id] {
			r.Orphans = append(r.Orphans, string(store.Fs)+":"+id)
		}
		return nil
	}); err != nil {
		return nil, err
	}
	if err := report(store.Blocks, seenB); err != nil {
		return nil, err
	}
	return r, nil
}

func timeUnix(sec int64) time.Time { return time.Unix(sec, 0) }

// PutFSRaw stores an fs object exactly as the sync protocol received it, i.e.
// already zlib-compressed. It is idempotent, like every other object write.
func PutFSRaw(st store.Store, repoID, id string, data []byte) error {
	if has, err := st.Has(store.Fs, repoID, id); err != nil {
		return err
	} else if has {
		return nil
	}
	return st.Put(store.Fs, repoID, id, data)
}

// GetFSRaw returns the on-disk bytes of an fs object, compressed form intact —
// used by the sync protocol when packing objects for a client.
func GetFSRaw(st store.Store, repoID, id string) ([]byte, error) {
	return st.Get(store.Fs, repoID, id)
}

// HasFS reports whether an fs object exists.
func HasFS(st store.Store, repoID, id string) (bool, error) {
	return st.Has(store.Fs, repoID, id)
}

// HasBlock reports whether a block exists.
func HasBlock(st store.Store, repoID, id string) (bool, error) {
	return st.Has(store.Blocks, repoID, id)
}

// PutCommitRaw stores a commit exactly as received from a client (raw JSON).
func PutCommitRaw(st store.Store, repoID, id string, data []byte) error {
	if has, err := st.Has(store.Commits, repoID, id); err != nil {
		return err
	} else if has {
		return nil
	}
	return st.Put(store.Commits, repoID, id, data)
}

// GetCommitRaw returns the stored commit JSON bytes.
func GetCommitRaw(st store.Store, repoID, id string) ([]byte, error) {
	return st.Get(store.Commits, repoID, id)
}

// HasCommit reports whether a commit exists.
func HasCommit(st store.Store, repoID, id string) (bool, error) {
	return st.Has(store.Commits, repoID, id)
}
