package protocol

// Encrypted libraries: the sync protocol needs no help from the server —
// blocks are encrypted client-side and addressed by the SHA1 of the
// ciphertext, while commits and directory objects stay in the clear — but the
// REST surface does. These handlers implement what seahub's Repo view does for
// an encrypted library: "checkpassword" (verify a client-computed magic
// without sending the password) and "setpassword" (unlock, so the server can
// decrypt downloads for the web).
//
// The unlocked key lives in memory only, per user, for an hour
// (server/passwd-mgr.c). A restart asks for the password again.

import (
	"net/http"
	"strings"

	"seafile-go/internal/core"
	"seafile-go/internal/db"
	"seafile-go/internal/repoenc"
)

// EncParams returns the encryption header of a library, read from its head
// commit. The commit is the single source of truth: Seafile does not store
// these fields in a database column.
func (s *Server) EncParams(repo *db.Repo) repoenc.Params {
	out := repoenc.Params{Encrypted: repo.Encrypted}
	if repo.Head == "" {
		return out
	}
	raw, err := core.GetCommitRaw(s.Obj, repo.ID, repo.Head)
	if err != nil {
		return out
	}
	c, err := core.ParseCommit(raw)
	if err != nil {
		return out
	}
	out = repoenc.Params{
		Encrypted:     c.Encrypted,
		Version:       c.EncVersion,
		Magic:         c.Magic,
		Key:           c.EncKey,
		Salt:          c.Salt,
		PwdHash:       c.PwdHash,
		PwdHashAlgo:   c.PwdHashAlgo,
		PwdHashParams: c.PwdHashParams,
	}
	return out
}

// Encrypted reports whether the library is encrypted. The commit wins over the
// cached flag, because the cache may predate a password set or a restore.
func (s *Server) Encrypted(repo *db.Repo) bool {
	return s.EncParams(repo).Encrypted
}

// Unlocked returns the block cipher for this user, or nil when the password has
// not been supplied (or the one-hour lease expired).
func (s *Server) Unlocked(repo *db.Repo, user string) *repoenc.Cipher {
	if !s.Encrypted(repo) {
		return nil
	}
	return s.Keyring.Get(repo.ID, user)
}

// checkpassword: the client computed the magic from the password itself and
// asks the server whether it matches. Only a fingerprint crosses the wire.
func (s *Server) handleRepoCheckPassword(w http.ResponseWriter, r *http.Request, repo *db.Repo, u *db.User) {
	p := s.EncParams(repo)
	if !p.Encrypted {
		fail(w, http.StatusBadRequest, "Library is not encrypted.")
		return
	}
	magic := r.URL.Query().Get("magic")
	if magic == "" {
		fail(w, http.StatusBadRequest, "Library password magic is needed.")
		return
	}
	if p.Magic != "" && !strings.EqualFold(magic, p.Magic) {
		fail(w, http.StatusBadRequest, "Wrong password")
		return
	}
	writeJSON(w, http.StatusOK, "success")
}

// setpassword: the real password arrives, is verified against the commit's
// fingerprint, and the derived key is cached for this user.
func (s *Server) handleRepoSetPassword(w http.ResponseWriter, r *http.Request, repo *db.Repo, u *db.User) {
	r.ParseForm()
	password := r.Form.Get("password")
	if password == "" {
		fail(w, http.StatusBadRequest, "password invalid.")
		return
	}
	p := s.EncParams(repo)
	if !p.Encrypted {
		fail(w, http.StatusConflict, "Library is not encrypted.")
		return
	}
	c, err := p.Unlock(repo.ID, password)
	if err != nil {
		fail(w, http.StatusBadRequest, "Wrong password")
		return
	}
	s.Keyring.Put(repo.ID, u.ID, c)
	writeJSON(w, http.StatusOK, "success")
}
