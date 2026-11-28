package core

import (
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
)

// Dirent is one directory entry.
type Dirent struct {
	ID        string
	Mode      uint32
	Name      string
	Mtime     int64
	Modifier  string // regular files only
	Size      int64  // regular files only, meaningful when IsDir()==false and Mode&ModeFile!=0
	IsRegular bool
}

// IsDir reports whether the entry is a directory.
func (d Dirent) IsDir() bool { return d.Mode&0o170000 == ModeDir }

// Dir is a directory object.
type Dir struct {
	Entries []Dirent
	Version int
}

// Sort orders entries the way Seafile does: descending by name (strcmp order).
// The order is part of the object identity.
func (d *Dir) Sort() {
	sort.Slice(d.Entries, func(i, j int) bool {
		return d.Entries[i].Name > d.Entries[j].Name
	})
}

func (d *Dir) versionOrDefault() int {
	if d.Version == 0 {
		return ObjVersion
	}
	return d.Version
}

// Marshal emits the exact seafile dirent JSON layout:
// {"dirents":[{...}],"type":3,"version":1}
func (d *Dir) Marshal() []byte {
	d.Sort()
	var w jw
	w.open()
	w.key("dirents")
	w.b.WriteByte('[')
	for i, e := range d.Entries {
		if i > 0 {
			w.b.WriteByte(',')
		}
		w.open()
		w.strField("id", e.ID)
		w.intField("mode", int64(e.Mode))
		// Seafile writes modifier/size only for non-directory dirents; the
		// unix mode is the authority, so a stale IsRegular flag cannot emit
		// a half-formed entry
		if !e.IsDir() {
			w.strField("modifier", e.Modifier)
		}
		w.intField("mtime", e.Mtime)
		w.strField("name", e.Name)
		if !e.IsDir() {
			w.intField("size", e.Size)
		}
		w.close()
	}
	w.b.WriteByte(']')
	w.intField("type", TypeDir)
	w.intField("version", int64(d.versionOrDefault()))
	w.close()
	return []byte(w.b.String())
}

// ID is the SHA1 of the marshalled directory, or EmptyID when empty.
func (d *Dir) ID() string {
	if len(d.Entries) == 0 {
		return EmptyID
	}
	sum := sha1.Sum(d.Marshal())
	return hex.EncodeToString(sum[:])
}

// ParseDir reads a directory object.
func ParseDir(id string, data []byte) (*Dir, error) {
	var raw struct {
		Dirents []struct {
			ID       string `json:"id"`
			Mode     uint32 `json:"mode"`
			Modifier string `json:"modifier"`
			Mtime    int64  `json:"mtime"`
			Name     string `json:"name"`
			Size     int64  `json:"size"`
		} `json:"dirents"`
		Type    int `json:"type"`
		Version int `json:"version"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("dir object %s: %w", id, err)
	}
	if raw.Type != TypeDir {
		return nil, fmt.Errorf("dir object %s: unexpected type %d", id, raw.Type)
	}
	d := &Dir{Version: raw.Version}
	for _, e := range raw.Dirents {
		mode := e.Mode
		d.Entries = append(d.Entries, Dirent{
			ID:        e.ID,
			Mode:      mode,
			Name:      e.Name,
			Mtime:     e.Mtime,
			Modifier:  e.Modifier,
			Size:      e.Size,
			IsRegular: mode&0o170000 == 0o100000,
		})
	}
	return d, nil
}

// Find returns the entry with the given name.
func (d *Dir) Find(name string) (Dirent, bool) {
	for _, e := range d.Entries {
		if e.Name == name {
			return e, true
		}
	}
	return Dirent{}, false
}
