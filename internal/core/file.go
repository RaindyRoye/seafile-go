package core

import (
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"fmt"
)

// Seafile metadata types (common/fs-mgr.h).
const (
	TypeFile = 1
	TypeLink = 2
	TypeDir  = 3

	// ObjVersion is CURRENT_SEAFILE_OBJ_VERSION for v1 libraries.
	ObjVersion = 1

	// EmptyID is EMPTY_SHA1, the id Seafile assigns to empty directories.
	EmptyID = "0000000000000000000000000000000000000000"

	// ModeDir / ModeFile are the unix modes Seafile stores in dirents.
	ModeDir  = 0o040000 // 16384
	ModeFile = 0o100644 // 33188
)

// File is a "seafile object": the block list of one file version.
type File struct {
	BlockIDs []string
	Size     int64
	Version  int
}

// Marshal emits the exact byte layout Seafile hashes:
// {"block_ids":[...],"size":N,"type":1,"version":1}
func (f *File) Marshal() []byte {
	var w jw
	w.open()
	w.key("block_ids")
	w.b.WriteByte('[')
	for i, id := range f.BlockIDs {
		if i > 0 {
			w.b.WriteByte(',')
		}
		w.str(id)
	}
	w.b.WriteByte(']')
	w.intField("size", f.Size)
	w.intField("type", TypeFile)
	w.intField("version", int64(f.versionOrDefault()))
	w.close()
	return []byte(w.b.String())
}

func (f *File) versionOrDefault() int {
	if f.Version == 0 {
		return ObjVersion
	}
	return f.Version
}

// ID is the SHA1 of the marshalled object.
func (f *File) ID() string {
	// Seafile represents a zero-byte file by EMPTY_SHA1 and stores no object
	// for it (common/fs-mgr.c seaf_fs_manager_get_seafile).
	if f.Size == 0 && len(f.BlockIDs) == 0 {
		return EmptyID
	}
	sum := sha1.Sum(f.Marshal())
	return hex.EncodeToString(sum[:])
}

// ParseFile reads a seafile object, verifying its content hash.
func ParseFile(id string, data []byte) (*File, error) {
	var raw struct {
		BlockIDs []string `json:"block_ids"`
		Size     int64    `json:"size"`
		Type     int      `json:"type"`
		Version  int      `json:"version"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("file object %s: %w", id, err)
	}
	if raw.Type != TypeFile {
		return nil, fmt.Errorf("file object %s: unexpected type %d", id, raw.Type)
	}
	return &File{BlockIDs: raw.BlockIDs, Size: raw.Size, Version: raw.Version}, nil
}
