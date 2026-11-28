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
	repo, err := s.Meta.RepoByID(repoID, "", true)
	if err != nil || repo == nil {
		return nil, nil, false
	}

	token := r.Header.Get("Seafile-Repo-Token")
	if token != "" {
		if uid, err := s.Meta.RepoTokenUser(repoID, token); err == nil && uid != "" {
			if u, err := s.Meta.UserByID(uid); err == nil && u != nil {
				return u, repo, true
			}
		}
	}
	if u, ok := s.apiUser(r); ok {
		if u.IsAdmin || u.ID == repo.Owner {
			return u, repo, true
		}
	}
	return nil, nil, false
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
