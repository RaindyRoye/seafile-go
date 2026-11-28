package protocol

import (
	"encoding/json"
	"net/http"
	"strings"

	"seafile-go/internal/auth"
	"seafile-go/internal/core"
	"seafile-go/internal/db"
)

func jsonMarshal(v any) ([]byte, error) { return json.Marshal(v) }

// apiUser resolves the account behind `Authorization: Token <api-token>`.
func (s *Server) apiUser(r *http.Request) (*db.User, bool) {
	h := r.Header.Get("Authorization")
	if h == "" {
		return nil, false
	}
	parts := strings.Fields(h)
	if len(parts) != 2 {
		return nil, false
	}
	switch strings.ToLower(parts[0]) {
	case "token", "bearer":
	default:
		return nil, false
	}
	u, err := s.Meta.TokenUser(parts[1])
	if err != nil || u == nil {
		return nil, false
	}
	return u, true
}

// repoUser resolves the caller of a sync request: either `Seafile-Repo-Token`
// (the per-library token the client receives from download-info) or an API
// token. The returned user must own the library.
func (s *Server) repoUser(r *http.Request, repoID string) (*db.User, *db.Repo, bool) {
	// the caller is either the repo-token holder (issued by download-info) or
	// whoever presents a valid api token
	var u *db.User
	if token := r.Header.Get("Seafile-Repo-Token"); token != "" {
		if uid, err := s.Meta.RepoTokenUser(repoID, token); err == nil && uid != "" {
			u, _ = s.Meta.UserByID(uid)
		}
	}
	if u == nil {
		if au, ok := s.apiUser(r); ok {
			u = au
		}
	}
	if u == nil {
		return nil, nil, false
	}
	// RepoByID resolves shares too and fills in the effective permission, so
	// a read-only member can browse and download while every write route is
	// still gated by canWrite.
	repo, err := s.Meta.RepoByID(repoID, u.ID, u.IsAdmin)
	if err != nil || repo == nil {
		return nil, nil, false
	}
	return u, repo, true
}

// repoToken returns a stable repo token for (repo,user), minting one if needed.
func (s *Server) repoToken(repoID, userID string) (string, error) {
	if tok, err := s.Meta.RepoToken(repoID, userID); err != nil || tok != "" {
		return tok, err
	}
	tok, err := auth.NewOID() // 40 hex chars, same shape as seahub's
	if err != nil {
		return "", err
	}
	if err := s.Meta.UpsertRepoToken(tok, repoID, userID); err != nil {
		return "", err
	}
	return tok, nil
}

// rootID resolves a commit id to its root tree id.
func (s *Server) rootID(repoID, commitID string) (string, error) {
	if commitID == "" {
		return core.EmptyID, nil
	}
	c, err := core.LoadCommit(s.Obj, repoID, commitID)
	if err != nil {
		return "", err
	}
	return c.RootID, nil
}
