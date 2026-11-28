package core

// Three-way tree merge, mirroring common/merge-new.c. The official server does
// this when a client's commit is based on an older head than the current one:
// base = parent of the incoming commit, head = current head, remote = incoming.
//
// The merged tree keeps the server's version under its original name and renames
// the incoming version to "<name> (SFConflict <modifier> <YYYY-MM-DD-HH-MM-SS>)",
// which is what the official client shows as a conflict copy.

import (
	"path"
	"strings"
	"time"

	"seafile-go/internal/store"
)

type merger struct {
	st        store.Store
	repoID    string
	modifier  string // incoming commit creator, used to name directory conflicts
	conflicts bool
}

// MergeTrees merges head and remote against their common base and returns the
// merged root id plus whether any conflict copy was created.
func MergeTrees(st store.Store, repoID, baseRoot, headRoot, remoteRoot, modifier string) (string, bool, error) {
	m := &merger{st: st, repoID: repoID, modifier: modifier}
	id, err := m.dir(baseRoot, headRoot, remoteRoot, "")
	return id, m.conflicts, err
}

func (m *merger) load(id string) (*Dir, error) {
	if id == "" || id == EmptyID {
		return &Dir{Version: ObjVersion}, nil
	}
	d, err := LoadDir(m.st, m.repoID, id)
	if err != nil {
		return nil, err
	}
	return d, nil
}

func index(d *Dir) map[string]Dirent {
	out := make(map[string]Dirent, len(d.Entries))
	for _, e := range d.Entries {
		out[e.Name] = e
	}
	return out
}

// dir merges three directories. Empty ids are treated as empty directories, so
// the same routine handles "added on both sides".
func (m *merger) dir(baseID, headID, remoteID, prefix string) (string, error) {
	if headID == remoteID {
		return headID, nil
	}
	if baseID != "" && baseID == headID {
		return remoteID, nil
	}
	if baseID != "" && baseID == remoteID {
		return headID, nil
	}

	base, err := m.load(baseID)
	if err != nil {
		return "", err
	}
	head, err := m.load(headID)
	if err != nil {
		return "", err
	}
	remote, err := m.load(remoteID)
	if err != nil {
		return "", err
	}
	bi, hi, ri := index(base), index(head), index(remote)

	out := &Dir{Version: head.Version}
	names := map[string]bool{}
	for n := range hi {
		names[n] = true
	}
	for n := range ri {
		names[n] = true
	}

	for name := range names {
		h, hOK := hi[name]
		r, rOK := ri[name]
		b, bOK := bi[name]

		switch {
		case hOK && rOK && h.IsDir() && r.IsDir():
			bid := ""
			if bOK && b.IsDir() {
				bid = b.ID
			}
			id, err := m.dir(bid, h.ID, r.ID, prefix+name+"/")
			if err != nil {
				return "", err
			}
			e := h
			e.ID = id
			if r.Mtime > e.Mtime {
				e.Mtime = r.Mtime
			}
			out.Entries = append(out.Entries, e)

		case hOK && rOK && h.ID == r.ID:
			out.Entries = append(out.Entries, h)

		case hOK && rOK && !h.IsDir() && !r.IsDir():
			// both files, different content
			if bOK && !b.IsDir() {
				if b.ID == h.ID { // only remote changed
					out.Entries = append(out.Entries, r)
					continue
				}
				if b.ID == r.ID { // only head changed
					out.Entries = append(out.Entries, h)
					continue
				}
			}
			out.Entries = append(out.Entries, h)
			out.Entries = append(out.Entries, m.rename(r, prefix))

		case hOK && rOK && h.IsDir() && !r.IsDir():
			// head has a directory where remote has a file
			if bOK && !b.IsDir() && b.ID == r.ID {
				// only head changed: the file became a directory
				out.Entries = append(out.Entries, h)
				continue
			}
			out.Entries = append(out.Entries, h)
			out.Entries = append(out.Entries, m.rename(r, prefix))

		case hOK && rOK && !h.IsDir() && r.IsDir():
			// head has a file where remote has a directory
			if bOK && !b.IsDir() && b.ID == h.ID {
				// only remote changed: the file became a directory
				out.Entries = append(out.Entries, r)
				continue
			}
			out.Entries = append(out.Entries, h)
			out.Entries = append(out.Entries, m.rename(r, prefix))

		case hOK && !rOK:
			// deleted on the remote side
			if bOK && b.ID == h.ID {
				continue // removed here too, nothing to keep
			}
			out.Entries = append(out.Entries, h)

		case !hOK && rOK:
			// deleted on the head side (or added remotely)
			if bOK && b.ID == r.ID {
				continue
			}
			out.Entries = append(out.Entries, r)
		}
	}

	id, err := SaveDirObject(m.st, m.repoID, out)
	if err != nil {
		return "", err
	}
	return id, nil
}

// rename produces the conflict copy of an entry: "<name> (SFConflict
// <modifier> <timestamp>)", keeping the extension like gen_conflict_path does.
func (m *merger) rename(e Dirent, prefix string) Dirent {
	m.conflicts = true
	when := time.Unix(e.Mtime, 0).Format("2006-01-02-15-04-05")
	who := strings.TrimSpace(e.Modifier)
	if who == "" {
		who = m.modifier
	}
	suffix := " (SFConflict " + who + " " + when + ")"
	ext := path.Ext(e.Name)
	base := strings.TrimSuffix(e.Name, ext)
	// a hidden file such as ".bashrc" has no extension for this purpose
	if base == "" {
		base, ext = e.Name, ""
	}
	e.Name = base + suffix + ext
	_ = prefix
	return e
}
