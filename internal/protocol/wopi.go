package protocol

// WOPI host: the storage-side half of the Web Application Open Platform
// Interface. Collabora Online / ONLYOFFICE Docs (6.4+) open a document by
// calling these endpoints with an access_token, then save with PutFile.
//
// The file id is the same UUID SeaDoc uses (file_uuid_map), so a document keeps
// one identity across editors and across renames. Locks are in memory: a
// restart drops them, which is acceptable for a single-node deployment and
// matches the fact that an open editor session dies with the restart anyway.
//
// Implemented: CheckFileInfo, GetFile, PutFile, LOCK/UNLOCK/REFRESH_LOCK/
// GET_LOCK/UNLOCK_AND_RELOCK. PutRelativeFile / RenameFile / DeleteFile are
// deliberately absent: the editor falls back to plain save.

import (
	"crypto/hmac"
	"crypto/sha1"

	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"path"
	"strconv"
	"strings"
	"time"

	"seafile-go/internal/core"
	"seafile-go/internal/db"
	"seafile-go/internal/store"
)

const wopiLockTTL = 30 * time.Minute

type wopiLock struct {
	ID  string
	Exp int64
}

type wopiClaims struct {
	ID   string `json:"i"`
	Repo string `json:"r"`
	User string `json:"u"`
	Perm string `json:"m"` // "rw" or "r"
	Exp  int64  `json:"e"`
}

func (s *Server) mountWopi(mux *http.ServeMux) {
	mux.HandleFunc("GET /wopi/files/{id}", s.handleWopiCheckFileInfo)
	mux.HandleFunc("POST /wopi/files/{id}", s.handleWopiLock)
	mux.HandleFunc("GET /wopi/files/{id}/contents", s.handleWopiGetFile)
	mux.HandleFunc("PUT /wopi/files/{id}/contents", s.handleWopiPutFile)
	mux.HandleFunc("POST /wopi/files/{id}/contents", s.handleWopiPutFile)
}

// SignWopiToken mints the query token an editor uses for one document. Callers
// are the web layer's "open in editor" endpoint; perm is the user's effective
// right at mint time, re-checked on every request.
func (s *Server) SignWopiToken(fileID, repoID, userID, perm string, ttl time.Duration) (string, error) {
	key, err := s.accessSecret()
	if err != nil {
		return "", err
	}
	if ttl <= 0 {
		ttl = 8 * time.Hour
	}
	c := wopiClaims{ID: fileID, Repo: repoID, User: userID, Perm: perm,
		Exp: time.Now().Add(ttl).Unix()}
	raw, _ := json.Marshal(c)
	body := base64.RawURLEncoding.EncodeToString(raw)
	sig := wopiMAC(key, body)
	return "w1." + body + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

func wopiMAC(key []byte, body string) []byte {
	// HMAC-SHA1 keeps one secret/format with the file links; the token is short
	// lived and never leaves the editor<->host channel.
	mac := hmac.New(sha1.New, key)
	mac.Write([]byte(body))
	return mac.Sum(nil)
}

func (s *Server) verifyWopi(r *http.Request, wantID string) (*wopiClaims, bool) {
	tok := r.URL.Query().Get("access_token")
	if tok == "" {
		if h := r.Header.Get("Authorization"); strings.HasPrefix(h, "Bearer ") {
			tok = strings.TrimSpace(strings.TrimPrefix(h, "Bearer "))
		}
	}
	if tok == "" {
		return nil, false
	}
	key, err := s.accessSecret()
	if err != nil {
		return nil, false
	}
	parts := strings.Split(tok, ".")
	if len(parts) != 3 || parts[0] != "w1" {
		return nil, false
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || !hmac.Equal(sig, wopiMAC(key, parts[1])) {
		return nil, false
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, false
	}
	var c wopiClaims
	if err := json.Unmarshal(raw, &c); err != nil {
		return nil, false
	}
	if c.Exp < time.Now().Unix() || c.ID != wantID {
		return nil, false
	}
	return &c, true
}

// wopiResolve turns the UUID into the file's *current* path, so an editor that
// was opened before a rename still saves to the right place.
func (s *Server) wopiResolve(c *wopiClaims) (*db.FileUUID, *db.Repo, *db.User, string, error) {
	f, err := s.Meta.FileUUIDByUUID(c.ID)
	if err != nil || f == nil || f.IsDir || f.RepoID != c.Repo {
		return nil, nil, nil, "", errNoWopiFile
	}
	repo, err := s.Meta.RepoByID(f.RepoID, c.User, false)
	if err != nil {
		return nil, nil, nil, "", errNoWopiFile
	}
	u, err := s.Meta.UserByID(c.User)
	if err != nil {
		return nil, nil, nil, "", errNoWopiFile
	}
	p := "/" + f.Filename
	if f.ParentPath != "/" {
		p = strings.TrimSuffix(f.ParentPath, "/") + "/" + f.Filename
	}
	return f, repo, u, p, nil
}

var errNoWopiFile = fmt.Errorf("file not found")

func (s *Server) wopiEntry(repo *db.Repo, p string) (core.Dirent, error) {
	root, err := s.rootID(repo.ID, repo.Head)
	if err != nil {
		return core.Dirent{}, err
	}
	return (&core.Tree{St: s.Obj, RepoID: repo.ID}).Resolve(root, core.SplitPath(p))
}

func wopiFail(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

func (s *Server) handleWopiCheckFileInfo(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	c, ok := s.verifyWopi(r, id)
	if !ok {
		w.Header().Set("X-WOPI-HostError", "invalid access token")
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	_, repo, u, p, err := s.wopiResolve(c)
	if err != nil {
		w.Header().Set("X-WOPI-HostError", "file not found")
		w.WriteHeader(http.StatusNotFound)
		return
	}
	e, err := s.wopiEntry(repo, p)
	if err != nil {
		w.Header().Set("X-WOPI-HostError", "file not found")
		w.WriteHeader(http.StatusNotFound)
		return
	}
	curPerm, _ := s.Meta.RepoPerm(repo.ID, u.ID, u.IsAdmin)
	canWrite := c.Perm == "rw" && curPerm == "rw" && !repo.Encrypted
	writeJSON(w, http.StatusOK, map[string]any{
		"BaseFileName":            e.Name,
		"OwnerId":                 repo.Owner,
		"Size":                    e.Size,
		"Version":                 e.ID,
		"UserId":                  u.ID,
		"UserFriendlyName":        u.Name,
		"UserCanWrite":            canWrite,
		"ReadOnly":                !canWrite,
		"SupportsUpdate":          canWrite,
		"SupportsLocks":           true,
		"SupportsGetLock":         true,
		"SupportsPutRelativeFile": false,
		"LastModifiedTime":        time.Unix(e.Mtime, 0).UTC().Format(time.RFC3339),
	})
}

func (s *Server) handleWopiGetFile(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	c, ok := s.verifyWopi(r, id)
	if !ok {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	_, repo, _, p, err := s.wopiResolve(c)
	if err != nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	unlock := s.repoLock(repo.ID)
	defer unlock()
	e, err := s.wopiEntry(repo, p)
	if err != nil || e.IsDir() {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	f, err := core.LoadFile(s.Obj, repo.ID, e.ID)
	if err != nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.FormatInt(f.Size, 10))
	w.Header().Set("X-WOPI-ItemVersion", e.ID)
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	for _, bid := range f.BlockIDs {
		data, err := s.Obj.Get(store.Blocks, repo.ID, bid)
		if err != nil {
			s.Log.Error("wopi get block", "block", bid, "err", err)
			return
		}
		if _, err := w.Write(data); err != nil {
			return
		}
	}
}

func (s *Server) handleWopiPutFile(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	c, ok := s.verifyWopi(r, id)
	if !ok {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	if c.Perm != "rw" {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	_, repo, u, p, err := s.wopiResolve(c)
	if err != nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if perm, _ := s.Meta.RepoPerm(repo.ID, u.ID, u.IsAdmin); perm != "rw" || repo.Encrypted {
		w.WriteHeader(http.StatusForbidden)
		return
	}

	// an existing lock must be presented before the bytes are accepted
	if cur := s.wopiCurrentLock(id); cur != "" {
		if r.Header.Get("X-WOPI-Lock") != cur {
			w.Header().Set("X-WOPI-Lock", cur)
			w.WriteHeader(http.StatusConflict)
			return
		}
	}

	unlock := s.repoLock(repo.ID)
	defer unlock()
	root, err := s.rootID(repo.ID, repo.Head)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	tree := &core.Tree{St: s.Obj, RepoID: repo.ID}
	parts := core.SplitPath(p)
	if len(parts) == 0 {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if _, err := tree.ResolveDir(root, parts[:len(parts)-1]); err != nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	f, err := core.WriteFile(s.Obj, repo.ID, r.Body)
	if err != nil {
		s.Log.Error("wopi put", "path", p, "err", err)
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	newRoot, err := tree.Upsert(root, parts, core.Dirent{
		ID: f.ID(), Mode: core.ModeFile, Name: parts[len(parts)-1],
		Mtime: time.Now().Unix(), Size: f.Size, IsRegular: true,
	})
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	commitID, err := s.commitTree(repo, u, newRoot, "Updated \""+path.Base(p)+"\" via WOPI.\n")
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	repo.Head = commitID
	w.Header().Set("X-WOPI-ItemVersion", f.ID())
	writeJSON(w, http.StatusOK, map[string]any{
		"LastModifiedTime": time.Now().UTC().Format(time.RFC3339),
	})
}

func (s *Server) wopiCurrentLock(id string) string {
	s.wopiLockMu.Lock()
	defer s.wopiLockMu.Unlock()
	l, ok := s.wopiLocks[id]
	if !ok {
		return ""
	}
	if l.Exp < time.Now().Unix() {
		delete(s.wopiLocks, id)
		return ""
	}
	return l.ID
}

func (s *Server) handleWopiLock(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, ok := s.verifyWopi(r, id); !ok {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	over := strings.ToUpper(strings.TrimSpace(r.Header.Get("X-WOPI-Override")))
	reqLock := r.Header.Get("X-WOPI-Lock")
	oldLock := r.Header.Get("X-WOPI-OldLock")

	s.wopiLockMu.Lock()
	defer s.wopiLockMu.Unlock()
	cur, exists := s.wopiLocks[id]
	expired := exists && cur.Exp < time.Now().Unix()
	if expired {
		delete(s.wopiLocks, id)
		exists = false
	}
	failConflict := func() {
		if exists {
			w.Header().Set("X-WOPI-Lock", cur.ID)
		}
		w.WriteHeader(http.StatusConflict)
	}

	switch over {
	case "LOCK":
		if exists && cur.ID != reqLock {
			failConflict()
			return
		}
		s.wopiLocks[id] = wopiLock{ID: reqLock, Exp: time.Now().Add(wopiLockTTL).Unix()}
		w.Header().Set("X-WOPI-Lock", reqLock)
		w.WriteHeader(http.StatusOK)
	case "GET_LOCK":
		if exists {
			w.Header().Set("X-WOPI-Lock", cur.ID)
		}
		w.WriteHeader(http.StatusOK)
	case "REFRESH_LOCK":
		if !exists || cur.ID != reqLock {
			failConflict()
			return
		}
		s.wopiLocks[id] = wopiLock{ID: cur.ID, Exp: time.Now().Add(wopiLockTTL).Unix()}
		w.Header().Set("X-WOPI-Lock", cur.ID)
		w.WriteHeader(http.StatusOK)
	case "UNLOCK":
		if !exists || cur.ID != reqLock {
			failConflict()
			return
		}
		delete(s.wopiLocks, id)
		w.Header().Set("X-WOPI-Lock", "")
		w.WriteHeader(http.StatusOK)
	case "UNLOCK_AND_RELOCK":
		if !exists || cur.ID != oldLock {
			failConflict()
			return
		}
		s.wopiLocks[id] = wopiLock{ID: reqLock, Exp: time.Now().Add(wopiLockTTL).Unix()}
		w.Header().Set("X-WOPI-Lock", reqLock)
		w.WriteHeader(http.StatusOK)
	default:
		w.WriteHeader(http.StatusNotImplemented)
	}
}

var _ = io.EOF
