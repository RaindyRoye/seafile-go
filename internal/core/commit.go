package core

import (
	"crypto/sha1"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"time"
)

// Commit is one node of a library's commit DAG.
type Commit struct {
	CommitID       string
	RootID         string
	RepoID         string
	Creator        string
	CreatorName    string
	Description    string
	CTime          int64
	ParentID       string // "" serialises as null
	SecondParentID string // "" serialises as null
	RepoName       string
	RepoDesc       string
	RepoCategory   string
	DeviceName     string
	ClientVersion  string
	Version        int

	// Encryption header of an encrypted library. Seafile keeps this in the
	// commit itself (common/commit-mgr.c), not in a database column, so a
	// client that fetches the head commit can unlock the library without
	// asking the server for anything else.
	Encrypted     bool
	EncVersion    int
	Magic         string
	EncKey        string // repo key, encrypted with the library password
	Salt          string
	PwdHash       string
	PwdHashAlgo   string
	PwdHashParams string

	// Merge markers written by the server when it had to combine two heads
	// (common/commit-mgr.c emits them only when true).
	NewMerge bool
	Conflict bool
}

// NewCommit builds a commit and derives its id.
//
// Seafile's id rule (common/commit-mgr.c compute_commit_id) is
// sha1(root_id NUL + creator NUL + [creator_name NUL] + desc NUL + hton64(ctime))
// — parent ids are deliberately not part of it.
func NewCommit(rootID, repoID, creator, creatorName, desc string, ctime int64, parentID string, repoName, repoDesc string) *Commit {
	c := &Commit{
		RootID:      rootID,
		RepoID:      repoID,
		Creator:     creator,
		CreatorName: creatorName,
		Description: desc,
		CTime:       ctime,
		ParentID:    parentID,
		RepoName:    repoName,
		RepoDesc:    repoDesc,
		Version:     1,
	}
	c.CommitID = c.ComputeID()
	return c
}

// ComputeID recalculates the commit id.
func (c *Commit) ComputeID() string {
	h := sha1.New()
	writeNul := func(s string) {
		h.Write([]byte(s))
		h.Write([]byte{0})
	}
	writeNul(c.RootID)
	writeNul(c.Creator)
	if c.CreatorName != "" {
		writeNul(c.CreatorName)
	}
	writeNul(c.Description)
	var ts [8]byte
	binary.BigEndian.PutUint64(ts[:], uint64(c.CTime))
	h.Write(ts[:])
	return hex.EncodeToString(h.Sum(nil))
}

// Marshal emits the commit JSON with sorted keys, matching jansson output.
func (c *Commit) Marshal() []byte {
	var w jw
	w.open()
	if c.ClientVersion != "" {
		w.strField("client_version", c.ClientVersion)
	}
	w.strField("commit_id", c.CommitID)
	w.intField("ctime", c.CTime)
	w.strField("creator", c.Creator)
	if c.CreatorName != "" {
		w.strField("creator_name", c.CreatorName)
	}
	w.strField("description", c.Description)
	if c.DeviceName != "" {
		w.strField("device_name", c.DeviceName)
	}
	if c.ParentID != "" {
		w.strField("parent_id", c.ParentID)
	} else {
		w.nullField("parent_id")
	}
	if c.RepoCategory != "" {
		w.strField("repo_category", c.RepoCategory)
	} else {
		w.nullField("repo_category")
	}
	w.strField("repo_desc", c.RepoDesc)
	w.strField("repo_id", c.RepoID)
	w.strField("repo_name", c.RepoName)
	w.strField("root_id", c.RootID)
	if c.SecondParentID != "" {
		w.strField("second_parent_id", c.SecondParentID)
	} else {
		w.nullField("second_parent_id")
	}
	if c.NewMerge {
		w.strField("new_merge", "true")
	}
	if c.Conflict {
		w.strField("conflict", "true")
	}
	if c.Encrypted {
		w.strField("encrypted", "true")
		w.intField("enc_version", int64(c.EncVersion))
		if c.Magic != "" {
			w.strField("magic", c.Magic)
		}
		if c.EncKey != "" {
			w.strField("key", c.EncKey)
		}
		if c.Salt != "" {
			w.strField("salt", c.Salt)
		}
		if c.PwdHash != "" {
			w.strField("pwd_hash", c.PwdHash)
			w.strField("pwd_hash_algo", c.PwdHashAlgo)
			w.strField("pwd_hash_params", c.PwdHashParams)
		}
	}
	if c.Version != 0 {
		w.intField("version", int64(c.Version))
	}
	w.close()
	return []byte(w.b.String())
}

// ParseCommit decodes a commit object.
func ParseCommit(data []byte) (*Commit, error) {
	var raw struct {
		ClientVersion  string `json:"client_version"`
		CommitID       string `json:"commit_id"`
		CTime          int64  `json:"ctime"`
		Creator        string `json:"creator"`
		CreatorName    string `json:"creator_name"`
		Description    string `json:"description"`
		DeviceName     string `json:"device_name"`
		ParentID       string `json:"parent_id"`
		RepoCategory   string `json:"repo_category"`
		RepoDesc       string `json:"repo_desc"`
		RepoID         string `json:"repo_id"`
		RepoName       string `json:"repo_name"`
		RootID         string `json:"root_id"`
		SecondParentID string `json:"second_parent_id"`
		Version        int    `json:"version"`
		Encrypted      string `json:"encrypted"`
		EncVersion     int    `json:"enc_version"`
		Magic          string `json:"magic"`
		EncKey         string `json:"key"`
		Salt           string `json:"salt"`
		PwdHash        string `json:"pwd_hash"`
		PwdHashAlgo    string `json:"pwd_hash_algo"`
		PwdHashParams  string `json:"pwd_hash_params"`
		NewMerge       string `json:"new_merge"`
		Conflict       string `json:"conflict"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("commit object: %w", err)
	}
	if raw.CommitID == "" || raw.RootID == "" {
		return nil, fmt.Errorf("commit object: missing commit_id/root_id")
	}
	return &Commit{
		CommitID:       raw.CommitID,
		RootID:         raw.RootID,
		RepoID:         raw.RepoID,
		Creator:        raw.Creator,
		CreatorName:    raw.CreatorName,
		Description:    raw.Description,
		CTime:          raw.CTime,
		ParentID:       raw.ParentID,
		SecondParentID: raw.SecondParentID,
		RepoName:       raw.RepoName,
		RepoDesc:       raw.RepoDesc,
		RepoCategory:   raw.RepoCategory,
		DeviceName:     raw.DeviceName,
		ClientVersion:  raw.ClientVersion,
		Version:        raw.Version,
		Encrypted:      raw.Encrypted == "true",
		EncVersion:     raw.EncVersion,
		Magic:          raw.Magic,
		EncKey:         raw.EncKey,
		Salt:           raw.Salt,
		PwdHash:        raw.PwdHash,
		PwdHashAlgo:    raw.PwdHashAlgo,
		PwdHashParams:  raw.PwdHashParams,
		NewMerge:       raw.NewMerge == "true",
		Conflict:       raw.Conflict == "true",
	}, nil
}

// NowUnix is the clock used for commit timestamps.
func NowUnix() int64 { return time.Now().Unix() }
