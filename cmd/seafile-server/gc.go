package main

// gc reclaims objects that no commit and no recycle-bin entry can reach.
// Deletes are content-addressed, so nothing is ever overwritten: a superseded
// version, an abandoned upload or a purged trash entry leaves bytes behind
// until this runs.

import (
	"flag"
	"fmt"
	"path/filepath"
	"time"

	"seafile-go/internal/core"
	"seafile-go/internal/db"
	"seafile-go/internal/store"
)

type gcMarks struct {
	fs     map[string]bool
	blocks map[string]bool
}

func cmdGC(args []string) error {
	fs := flag.NewFlagSet("gc", flag.ExitOnError)
	dataDir := fs.String("data", "", "data directory (contains meta.db and objects)")
	dryRun := fs.Bool("dry-run", false, "report what would be removed, delete nothing")
	minAge := fs.Duration("min-age", 24*time.Hour, "skip objects written more recently than this (protects in-flight uploads)")
	fs.Parse(args)
	if *dataDir == "" {
		return fmt.Errorf("--data is required")
	}

	st, err := openStore(filepath.Join(*dataDir, "objects"))
	if err != nil {
		return err
	}
	meta, err := db.Open(filepath.Join(*dataDir, "meta.db"))
	if err != nil {
		return err
	}
	defer meta.Close()

	repos, err := meta.RepoIDs()
	if err != nil {
		return err
	}
	trash, err := meta.AllTrash()
	if err != nil {
		return err
	}

	cutoff := time.Now().Add(-*minAge).Unix()
	var freed int64
	var removed int

	for _, repoID := range repos {
		marks, err := markRepo(st, repoID)
		if err != nil {
			return fmt.Errorf("repo %s: %w", repoID, err)
		}
		// everything still in the recycle bin stays on disk, or a restore would
		// hand back a dangling pointer
		for _, t := range trash {
			if t.RepoID != repoID {
				continue
			}
			if err := markTrash(st, repoID, t, marks); err != nil {
				fmt.Printf("  !! trash %s: %v\n", t.ID, err)
			}
		}

		for _, kind := range []store.Kind{store.Blocks, store.Fs} {
			err := st.Walk(kind, repoID, func(id string, size int64) error {
				live := marks.blocks[id]
				if kind == store.Fs {
					live = marks.fs[id]
				}
				if live {
					return nil
				}
				if mt, err := st.ModTime(kind, repoID, id); err == nil && mt > cutoff {
					return nil // too new: probably an upload in progress
				}
				if *dryRun {
					removed++
					freed += size
					return nil
				}
				if err := st.Remove(kind, repoID, id); err != nil {
					return err
				}
				removed++
				freed += size
				return nil
			})
			if err != nil {
				return fmt.Errorf("repo %s %s: %w", repoID, kind, err)
			}
		}
	}

	verb := "removed"
	if *dryRun {
		verb = "would remove"
	}
	fmt.Printf("%s %d objects, %.1f MB reclaimable (min-age %s)\n",
		verb, removed, float64(freed)/(1<<20), *minAge)
	return nil
}

// markRepo marks every object reachable from every commit of one library.
// Walking all commits (not just the head chain) keeps history and force-pushed
// commits intact.
func markRepo(st *store.Local, repoID string) (*gcMarks, error) {
	m := &gcMarks{fs: map[string]bool{}, blocks: map[string]bool{}}

	var roots []string
	err := st.Walk(store.Commits, repoID, func(id string, _ int64) error {
		data, err := st.Get(store.Commits, repoID, id)
		if err != nil {
			return err
		}
		c, err := core.ParseCommit(data)
		if err != nil {
			return nil // a broken commit must not abort the sweep
		}
		if c.RootID != "" {
			roots = append(roots, c.RootID)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	for _, root := range roots {
		if err := markTree(st, repoID, root, m); err != nil {
			fmt.Printf("  !! root %s: %v\n", root, err)
		}
	}
	return m, nil
}

// markTree walks a directory object depth-first, marking dirs, files and blocks.
func markTree(st *store.Local, repoID, dirID string, m *gcMarks) error {
	if m.fs[dirID] || dirID == core.EmptyID {
		return nil
	}
	m.fs[dirID] = true
	dir, err := core.LoadDir(st, repoID, dirID)
	if err != nil {
		return err
	}
	for _, e := range dir.Entries {
		if e.IsDir() {
			if err := markTree(st, repoID, e.ID, m); err != nil {
				return err
			}
			continue
		}
		if m.fs[e.ID] {
			continue
		}
		m.fs[e.ID] = true
		f, err := core.LoadFile(st, repoID, e.ID)
		if err != nil {
			continue // keep the sweep going; the object is already missing
		}
		for _, b := range f.BlockIDs {
			m.blocks[b] = true
		}
	}
	return nil
}

func markTrash(st *store.Local, repoID string, t *db.TrashItem, m *gcMarks) error {
	if t.Kind == "dir" {
		return markTree(st, repoID, t.ObjID, m)
	}
	if m.fs[t.ObjID] {
		return nil
	}
	m.fs[t.ObjID] = true
	f, err := core.LoadFile(st, repoID, t.ObjID)
	if err != nil {
		return err
	}
	for _, b := range f.BlockIDs {
		m.blocks[b] = true
	}
	return nil
}
