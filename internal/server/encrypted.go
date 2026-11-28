package server

// Web-side support for encrypted libraries. The metadata is in the clear (see
// internal/repoenc), so listing, history and size all work as usual; what needs
// the key is reading a block. The key is obtained once per user with the
// library password and kept in memory for an hour.

import (
	"fmt"
	"io"
	"net/http"

	"seafile-go/internal/core"
	"seafile-go/internal/db"
	"seafile-go/internal/repoenc"
	"seafile-go/internal/store"
)

// repoLocked reports whether the caller still has to supply the library
// password before reading its content.
func (s *Server) repoLocked(repo *db.Repo, u *db.User) bool {
	return repo.Encrypted && s.Sync.Keyring.Get(repo.ID, u.ID) == nil
}

// handleUnlock verifies the library password and caches the block key for this
// user. It is the web UI's counterpart of seahub's op=setpassword.
func (s *Server) handleUnlock(w http.ResponseWriter, r *http.Request, u *db.User) {
	repo, err := s.Meta.RepoByID(r.PathValue("id"), u.ID, u.IsAdmin)
	if err != nil {
		fail(w, http.StatusNotFound, "library not found")
		return
	}
	if !repo.Encrypted {
		fail(w, http.StatusBadRequest, "this library is not encrypted")
		return
	}
	var req struct {
		Password string `json:"password"`
	}
	if err := readJSON(r, &req); err != nil || req.Password == "" {
		fail(w, http.StatusBadRequest, "password is required")
		return
	}
	c, err := s.Sync.EncParams(repo).Unlock(repo.ID, req.Password)
	if err != nil {
		fail(w, http.StatusBadRequest, "wrong password")
		return
	}
	s.Sync.Keyring.Put(repo.ID, u.ID, c)
	writeJSON(w, http.StatusOK, map[string]any{"unlocked": true})
}

// writeDecryptedRange streams the plaintext of a file in [start, start+length).
// Blocks are sized by their ciphertext on disk, so the plaintext offset can
// only be known block by block: decrypt, measure, then slice.
func writeDecryptedRange(st store.Store, repoID string, f *core.File, c *repoenc.Cipher,
	start, length int64, w io.Writer) (int64, error) {
	if start >= f.Size {
		return 0, nil
	}
	end := f.Size
	if length >= 0 && start+length < end {
		end = start + length
	}
	var written, pos int64
	for _, id := range f.BlockIDs {
		data, err := st.Get(store.Blocks, repoID, id)
		if err != nil {
			return written, fmt.Errorf("block %s: %w", id, err)
		}
		plain, err := c.DecryptBlock(data)
		if err != nil {
			return written, fmt.Errorf("block %s: %w", id, err)
		}
		n := int64(len(plain))
		if pos+n <= start {
			pos += n
			continue
		}
		if pos >= end {
			break
		}
		lo := int64(0)
		if start > pos {
			lo = start - pos
		}
		hi := n
		if end < pos+n {
			hi = end - pos
		}
		if lo < hi {
			k, err := w.Write(plain[lo:hi])
			written += int64(k)
			if err != nil {
				return written, err
			}
		}
		pos += n
	}
	return written, nil
}
