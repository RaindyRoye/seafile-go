package protocol

import (
	"encoding/json"
	"fmt"
	"net/http"
	"seafile-go/internal/repoenc"
	"strconv"
	"strings"
	"time"

	"seafile-go/internal/auth"
	"seafile-go/internal/core"
	"seafile-go/internal/db"
)

const serverVersion = "8.0.5"

func (s *Server) mountAPI2(mux *http.ServeMux) {
	mux.HandleFunc("POST /api2/auth-token/", s.handleAuthToken)
	mux.HandleFunc("GET /api2/ping/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		fmt.Fprint(w, "pong")
	})
	mux.HandleFunc("GET /api2/auth/ping/", s.handleAuthPing)
	mux.HandleFunc("GET /api2/server-info/", s.handleServerInfo2)
	mux.HandleFunc("GET /api2/account/info/", s.wrapAPI2(s.handleAccountInfo))

	mux.HandleFunc("GET /api2/repos/", s.wrapAPI2(s.handleReposList))
	mux.HandleFunc("POST /api2/repos/", s.wrapAPI2(s.handleRepoCreate))
	mux.HandleFunc("GET /api2/repos/{repo}/", s.wrapAPI2(s.handleRepoDetail))
	mux.HandleFunc("POST /api2/repos/{repo}/", s.wrapAPI2(s.handleRepoRename))
	mux.HandleFunc("PUT /api2/repos/{repo}/", s.wrapAPI2(s.handleRepoRename))
	mux.HandleFunc("DELETE /api2/repos/{repo}/", s.wrapAPI2(s.handleRepoDelete))
	mux.HandleFunc("GET /api2/repos/{repo}/download-info/", s.wrapAPI2(s.handleRepoDownloadInfo))
	mux.HandleFunc("GET /api2/repos/{repo}/owner/", s.wrapAPI2(s.handleRepoOwner))
	mux.HandleFunc("GET /api2/repo-tokens/", s.wrapAPI2(s.handleRepoTokens))

	// Modern seahub exposes the same library contract under /api/v2.1. The
	// desktop 9.x and the web file browser may use either prefix depending on
	// the build, so both must answer identically.
	mux.HandleFunc("GET /api/v2.1/repos/", s.wrapAPI2(s.handleReposList))
	mux.HandleFunc("POST /api/v2.1/repos/", s.wrapAPI2(s.handleRepoCreate))
	mux.HandleFunc("GET /api/v2.1/repos/{repo}/", s.wrapAPI2(s.handleRepoDetail))
	mux.HandleFunc("POST /api/v2.1/repos/{repo}/", s.wrapAPI2(s.handleRepoRename))
	mux.HandleFunc("PUT /api/v2.1/repos/{repo}/", s.wrapAPI2(s.handleRepoRename))
	mux.HandleFunc("DELETE /api/v2.1/repos/{repo}/", s.wrapAPI2(s.handleRepoDelete))
	mux.HandleFunc("GET /api/v2.1/repos/{repo}/download-info/", s.wrapAPI2(s.handleRepoDownloadInfo))
	mux.HandleFunc("GET /api/v2.1/repos/{repo}/owner/", s.wrapAPI2(s.handleRepoOwner))
	s.mountStars(mux)
}

type apiHandler func(http.ResponseWriter, *http.Request, *db.User)

func (s *Server) wrapAPI2(h apiHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		u, ok := s.apiUser(r)
		if !ok {
			fail(w, http.StatusUnauthorized, "Authentication credentials were not provided.")
			return
		}
		h(w, r, u)
	}
}

func (s *Server) handleAuthPing(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.apiUser(r); !ok {
		fail(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"ping": "pong"})
}

func (s *Server) handleServerInfo2(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"version":  serverVersion,
		"features": []string{"seafile-basic", "multi-tenancy"},
	})
}

// handleAuthToken logs a client in. The official client posts
// application/x-www-form-urlencoded username/password; JSON is accepted too.
func (s *Server) handleAuthToken(w http.ResponseWriter, r *http.Request) {
	username, password := "", ""
	ct := r.Header.Get("Content-Type")
	if strings.Contains(ct, "application/json") {
		var in struct {
			Username string `json:"username"`
			Password string `json:"password"`
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err == nil {
			username, password = in.Username, in.Password
		}
	} else {
		r.ParseForm()
		username = r.Form.Get("username")
		password = r.Form.Get("password")
	}
	if username == "" || password == "" {
		fail(w, http.StatusBadRequest, "username and password are required")
		return
	}

	u, err := s.Meta.UserByEmail(strings.ToLower(username))
	if err != nil || u == nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"non_field_errors": []string{"Unable to log in with provided credentials."},
		})
		return
	}
	newHash, perr := auth.CheckAndUpgrade(u.Passwd, password)
	if perr != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{
			"non_field_errors": []string{"Unable to log in with provided credentials."},
		})
		return
	}
	if newHash != "" {
		_ = s.Meta.UpdatePassword(u.ID, newHash)
	}

	token, err := auth.NewOID()
	if err != nil {
		fail(w, http.StatusInternalServerError, "token")
		return
	}
	// client tokens live long: desktop clients keep them for weeks
	if err := s.Meta.CreateToken(token, u.ID, r.UserAgent(), time.Now().Add(30*24*time.Hour).Unix()); err != nil {
		fail(w, http.StatusInternalServerError, "token")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"token": token})
}

func (s *Server) handleAccountInfo(w http.ResponseWriter, r *http.Request, u *db.User) {
	writeJSON(w, http.StatusOK, map[string]any{
		"email":      u.Email,
		"name":       u.Name,
		"usage":      0,
		"total":      0,
		"quota":      0,
		"is_staff":   u.IsAdmin,
		"is_active":  true,
		"department": "",
	})
}

// repoPerm is the effective right for the caller that loaded this library (the
// data layer fills Perm on every RepoByID). The official clients only know rw
// and r; anything else is reported as read-only.
func repoPerm(repo *db.Repo) string {
	if repo.Perm == db.PermRO {
		return db.PermRO
	}
	return db.PermRW
}

func repoShareType(repo *db.Repo) string {
	if repo.ShareType == "" {
		return "personal"
	}
	return repo.ShareType
}

func (s *Server) repoOwnerDisplay(repo *db.Repo) (string, string) {
	if strings.HasSuffix(repo.Owner, "@seafile_group") {
		if seq, err := strconv.ParseInt(strings.TrimSuffix(repo.Owner, "@seafile_group"), 10, 64); err == nil {
			if g, err := s.Meta.GroupBySeq(seq); err == nil {
				return repo.Owner, g.Name
			}
		}
		return repo.Owner, ""
	}
	if u, err := s.Meta.UserByID(repo.Owner); err == nil && u != nil {
		return u.Email, u.Name
	}
	return repo.Owner, ""
}

func (s *Server) repoJSON(repo *db.Repo) map[string]any {
	p := s.EncParams(repo)
	salt := ""
	if p.Version >= 3 {
		salt = p.Salt
	}
	ownerEmail, ownerName := s.repoOwnerDisplay(repo)
	return map[string]any{
		"id":                     repo.ID,
		"repo_id":                repo.ID,
		"name":                   repo.Name,
		"repo_name":              repo.Name,
		"desc":                   repo.Desc,
		"size":                   repo.Size,
		"size_formatted":         fmt.Sprintf("%.1f MB", float64(repo.Size)/1048576),
		"mtime":                  repo.MTime,
		"last_modified":          time.Unix(repo.MTime, 0).UTC().Format("2006-01-02T15:04:05Z"),
		"owner":                  ownerEmail,
		"owner_email":            ownerEmail,
		"owner_name":             ownerName,
		"owner_contact_email":    ownerEmail,
		"owner_avatar":           "",
		"permission":             repoPerm(repo),
		"status":                 "normal",
		"encrypted":              p.Encrypted,
		"enc_version":            p.Version,
		"magic":                  p.Magic,
		"random_key":             p.Key,
		"salt":                   salt,
		"version":                1,
		"type":                   "repo",
		"head_commit_id":         repo.Head,
		"file_count":             repo.Files,
		"share_type":             repoShareType(repo),
		"modifier_email":         "",
		"modifier_name":          "",
		"modifier_contact_email": "",
	}
}

func (s *Server) handleReposList(w http.ResponseWriter, r *http.Request, u *db.User) {
	repos, err := s.Meta.ListRepos(u.ID, u.IsAdmin)
	if err != nil {
		fail(w, http.StatusInternalServerError, "database")
		return
	}
	list := make([]map[string]any, 0, len(repos))
	for _, repo := range repos {
		list = append(list, s.repoJSON(repo))
	}
	writeJSON(w, http.StatusOK, list)
}

func (s *Server) handleRepoCreate(w http.ResponseWriter, r *http.Request, u *db.User) {
	r.ParseForm()
	name := r.Form.Get("name")
	if name == "" {
		var in struct {
			Name string `json:"name"`
			Desc string `json:"desc"`
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err == nil {
			name = in.Name
		}
	}
	if name == "" {
		fail(w, http.StatusBadRequest, "name is required")
		return
	}
	passwd := r.Form.Get("passwd")
	if passwd == "" {
		passwd = r.Form.Get("password")
	}

	repoID, err := auth.NewUUID()
	if err != nil {
		fail(w, http.StatusInternalServerError, "id")
		return
	}
	now := time.Now().Unix()
	repo := &db.Repo{
		ID: repoID, Owner: u.ID, Name: name, Desc: r.Form.Get("desc"),
		CTime: now, MTime: now,
	}
	var enc *repoenc.Params
	var cipher *repoenc.Cipher
	if passwd != "" {
		// an encrypted library is created by the server: it owns the repo key
		// and stores it under the password in the initial commit
		p, c, err := repoenc.Generate(repoID, passwd, 0)
		if err != nil {
			fail(w, http.StatusInternalServerError, "could not create the library key")
			return
		}
		enc, cipher = &p, c
		repo.Encrypted = true
	}
	if err := s.Meta.CreateRepo(repo); err != nil {
		fail(w, http.StatusBadRequest, "a library with this name already exists")
		return
	}
	if enc != nil {
		// the creator already typed the password, so keep the key warm like the
		// web unlock does
		s.Keyring.Put(repo.ID, u.ID, cipher)
	}
	if err := s.seedLibrary(repo, u, enc); err != nil {
		s.Log.Error("seed library", "repo", repoID, "err", err)
		fail(w, http.StatusInternalServerError, "could not initialise the library")
		return
	}
	writeJSON(w, http.StatusCreated, s.repoJSON(repo))
}

// seedLibrary writes the initial empty commit every Seafile library starts with.
func (s *Server) seedLibrary(repo *db.Repo, u *db.User, enc *repoenc.Params) error {
	unlock := s.repoLock(repo.ID)
	defer unlock()

	now := time.Now().Unix()
	c := core.NewCommit(core.EmptyID, repo.ID, u.ID, u.Name, "Created library", now, "", repo.Name, repo.Desc)
	if enc != nil {
		c.Encrypted = true
		c.EncVersion = enc.Version
		c.Magic = enc.Magic
		c.EncKey = enc.Key
		c.Salt = enc.Salt
		c.CommitID = c.ComputeID()
	}
	if err := core.SaveCommit(s.Obj, c); err != nil {
		return err
	}
	if err := s.Meta.UpdateHead(repo.ID, c.CommitID, u.ID, 0, 0, now); err != nil {
		return err
	}
	repo.Head = c.CommitID
	return nil
}

func (s *Server) handleRepoDetail(w http.ResponseWriter, r *http.Request, u *db.User) {
	repoID := r.PathValue("repo")
	repo, err := s.Meta.RepoByID(repoID, u.ID, u.IsAdmin)
	if err != nil || repo == nil {
		fail(w, http.StatusNotFound, "Library not found.")
		return
	}
	if r.URL.Query().Get("op") == "checkpassword" {
		s.handleRepoCheckPassword(w, r, repo, u)
		return
	}
	// An encrypted library stays locked until this user supplies its
	// password once; the official seahub answers 440 in the same situation.
	if s.Encrypted(repo) && !s.Keyring.Has(repo.ID, u.ID) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(440)
		fmt.Fprintf(w, `{"detail":"Library password is needed.","repo_id":%q}`, repo.ID)
		return
	}
	writeJSON(w, http.StatusOK, s.repoJSON(repo))
}

func (s *Server) handleRepoRename(w http.ResponseWriter, r *http.Request, u *db.User) {
	repoID := r.PathValue("repo")
	repo, err := s.Meta.RepoByID(repoID, u.ID, u.IsAdmin)
	if err != nil || repo == nil {
		fail(w, http.StatusNotFound, "Library not found.")
		return
	}
	r.ParseForm()
	switch r.Form.Get("op") {
	case "setpassword", "set-password":
		s.handleRepoSetPassword(w, r, repo, u)
		return
	case "rename":
	default:
		fail(w, http.StatusBadRequest, "unsupported operation")
		return
	}
	name := r.Form.Get("name")
	if name == "" {
		name = r.Form.Get("repo_name")
	}
	if name == "" {
		fail(w, http.StatusBadRequest, "name invalid.")
		return
	}
	if err := s.Meta.RenameRepo(repoID, repo.Owner, name, r.Form.Get("desc"), time.Now().Unix()); err != nil {
		fail(w, http.StatusBadRequest, "rename failed")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true})
}

func (s *Server) handleRepoDelete(w http.ResponseWriter, r *http.Request, u *db.User) {
	repoID := r.PathValue("repo")
	repo, err := s.Meta.RepoByID(repoID, u.ID, u.IsAdmin)
	if err != nil || repo == nil {
		fail(w, http.StatusNotFound, "Library not found.")
		return
	}
	if err := s.Meta.DeleteRepo(repoID, repo.Owner); err != nil {
		fail(w, http.StatusInternalServerError, "delete failed")
		return
	}
	s.Meta.DeleteRepoTokens(repoID)
	writeJSON(w, http.StatusOK, map[string]any{"success": true})
}

// handleRepoDownloadInfo is what the client calls before a sync: it hands out
// the per-library token the rest of the protocol authenticates with.
func (s *Server) handleRepoDownloadInfo(w http.ResponseWriter, r *http.Request, u *db.User) {
	repoID := r.PathValue("repo")
	repo, err := s.Meta.RepoByID(repoID, u.ID, u.IsAdmin)
	if err != nil || repo == nil {
		fail(w, http.StatusNotFound, "Library not found.")
		return
	}
	token, err := s.repoToken(repo.ID, u.ID)
	if err != nil {
		fail(w, http.StatusInternalServerError, "token")
		return
	}
	p := s.EncParams(repo)
	var enc any = ""
	if p.Encrypted {
		enc = 1
	}
	salt := ""
	if p.Version >= 3 {
		salt = p.Salt
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"repo_id":             repo.ID,
		"repo_name":           repo.Name,
		"repo_desc":           repo.Desc,
		"repo_size":           repo.Size,
		"repo_size_formatted": fmt.Sprintf("%.1f MB", float64(repo.Size)/1048576),
		"mtime":               repo.MTime,
		"last_modified":       time.Unix(repo.MTime, 0).UTC().Format("2006-01-02T15:04:05Z"),
		"encrypted":           enc,
		"enc_version":         p.Version,
		"salt":                salt,
		"magic":               p.Magic,
		"random_key":          p.Key,
		"repo_version":        1,
		"head_commit_id":      repo.Head,
		"permission":          repoPerm(repo),
		"email":               u.Email,
		"token":               token,
		"pwd_hash":            p.PwdHash,
		"pwd_hash_algo":       p.PwdHashAlgo,
		"pwd_hash_params":     p.PwdHashParams,
		"relay_id":            "",
		"relay_addr":          "",
		"relay_port":          "",
	})
}

func (s *Server) handleRepoOwner(w http.ResponseWriter, r *http.Request, u *db.User) {
	repo, err := s.Meta.RepoByID(r.PathValue("repo"), u.ID, u.IsAdmin)
	if err != nil || repo == nil {
		fail(w, http.StatusNotFound, "Library not found.")
		return
	}
	owner, _ := s.repoOwnerDisplay(repo)
	writeJSON(w, http.StatusOK, map[string]any{"owner": owner})
}

func (s *Server) handleRepoTokens(w http.ResponseWriter, r *http.Request, u *db.User) {
	ids := strings.Split(r.URL.Query().Get("repos"), ",")
	out := map[string]string{}
	for _, repoID := range ids {
		if repoID == "" {
			continue
		}
		repo, err := s.Meta.RepoByID(repoID, u.ID, u.IsAdmin)
		if err != nil || repo == nil {
			continue
		}
		token, err := s.repoToken(repo.ID, u.ID)
		if err != nil {
			continue
		}
		out[repoID] = token
	}
	writeJSON(w, http.StatusOK, out)
}
