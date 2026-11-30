package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"seafile-go/internal/auth"
	"seafile-go/internal/authn"
	"seafile-go/internal/core"
	"seafile-go/internal/db"
	"seafile-go/internal/protocol"
	"seafile-go/internal/repoenc"
	"seafile-go/internal/store"
)

// Server is the HTTP front end: REST API + embedded web UI.
type Server struct {
	Meta   *db.Store
	Obj    *store.Local
	Log    *slog.Logger
	Assets http.Handler

	limiter          *auth.Limiter
	auth             *authn.Service
	saml             *samlProvider
	Sync             *protocol.Server
	seadocKey        []byte
	seadocURL        string
	wopiURL          string
	wopiDiscoveryURL string
	publicURL        string
	linkSecret       []byte // signs "password entered" cookies for public links

	lockMu sync.Mutex
	locks  map[string]*sync.Mutex
}

// New builds a server.
func New(meta *db.Store, obj *store.Local, assets http.Handler, log *slog.Logger) *Server {
	s := &Server{
		Meta: meta, Obj: obj, Log: log, Assets: assets,
		limiter: auth.NewLimiter(),
		auth:    authn.New(meta, authn.Config{}),
		locks:   map[string]*sync.Mutex{},
	}
	// the official-client protocol shares the same per-library write lock
	s.Sync = protocol.New(meta, obj, log, s.repoLock)
	return s
}

// SetAuthService installs the deployment's LDAP-aware authenticator on both
// the web session layer and the official-client /api2 surface.
func (s *Server) SetAuthService(a *authn.Service) {
	if a == nil {
		return
	}
	s.auth = a
	s.Sync.SetAuthService(a)
}

// SetSeadocKey forwards the shared SeaDoc JWT secret to the protocol layer.
func (s *Server) SetSeadocKey(key string) {
	if strings.TrimSpace(key) == "" {
		s.seadocKey = nil
	} else {
		s.seadocKey = []byte(key)
	}
	s.Sync.SetSeadocKey(key)
}

// SetSeadocURL records where the browser should load the editor (sdoc-server
// behind its reverse proxy, e.g. https://host/sdoc-server).
func (s *Server) SetSeadocURL(u string) { s.seadocURL = strings.TrimRight(u, "/") }

// SetWopiURL sets the Collabora/ONLYOFFICE base URL used for discovery and the
// editor iframe.
func (s *Server) SetWopiURL(u string) { s.wopiURL = strings.TrimRight(u, "/") }

// SetWopiDiscoveryURL overrides where /hosting/discovery is fetched from. Use it
// when the editor is reachable locally (127.0.0.1) but the URL it hands back to
// the browser must use a public hostname.
func (s *Server) SetWopiDiscoveryURL(u string) { s.wopiDiscoveryURL = strings.TrimRight(u, "/") }

// SetPublicURL pins the scheme+host used in wopi_src, instead of trusting the
// request's Host/X-Forwarded-* headers. Required when the browser talks to the
// server on 127.0.0.1 but the editor runs in a container that cannot.
func (s *Server) SetPublicURL(u string) { s.publicURL = strings.TrimRight(u, "/") }

// repoLock serialises mutations of one library.
func (s *Server) repoLock(repoID string) func() {
	s.lockMu.Lock()
	m, ok := s.locks[repoID]
	if !ok {
		m = &sync.Mutex{}
		s.locks[repoID] = m
	}
	s.lockMu.Unlock()
	m.Lock()
	return m.Unlock
}

// Routes returns the mux with all endpoints mounted.
func (s *Server) Routes() http.Handler {
	mux := http.NewServeMux()

	// protocol layer: /api2/* (seahub REST) and /seafhttp/* (sync)
	s.Sync.Mount(mux)
	s.mountSAML(mux)

	mux.HandleFunc("GET /api/v1/auth/session", s.handleAuthSession)
	mux.HandleFunc("POST /api/v1/auth/login", s.handleLogin)
	mux.HandleFunc("POST /api/v1/auth/register", s.handleRegister)
	mux.HandleFunc("POST /api/v1/auth/logout", s.handleLogout)
	mux.HandleFunc("GET /api/v1/me", s.wrap(s.handleMe))
	mux.HandleFunc("GET /api/v1/server-info", s.handleServerInfo)

	mux.HandleFunc("GET /api/v1/repos", s.wrap(s.handleListRepos))
	mux.HandleFunc("GET /api/v1/admin/repos", s.wrap(s.handleAdminListRepos))
	mux.HandleFunc("POST /api/v1/repos", s.wrap(s.handleCreateRepo))
	mux.HandleFunc("PATCH /api/v1/repos/{id}", s.wrap(s.handleRenameRepo))
	mux.HandleFunc("DELETE /api/v1/repos/{id}", s.wrap(s.handleDeleteRepo))
	mux.HandleFunc("GET /api/v1/repos/{id}/status", s.wrap(s.handleRepoStatus))
	mux.HandleFunc("POST /api/v1/repos/{id}/unlock", s.wrap(s.handleUnlock))

	mux.HandleFunc("GET /api/v1/repos/{id}/dir", s.wrap(s.handleListDir))
	mux.HandleFunc("POST /api/v1/repos/{id}/mkdir", s.wrap(s.handleMkdir))
	mux.HandleFunc("DELETE /api/v1/repos/{id}/entry", s.wrap(s.handleDeleteEntry))
	mux.HandleFunc("POST /api/v1/repos/{id}/rename", s.wrap(s.handleRenameEntry))
	mux.HandleFunc("GET /api/v1/repos/{id}/file", s.wrap(s.handleDownload))
	mux.HandleFunc("GET /api/v1/repos/{id}/preview", s.wrap(s.handlePreview))
	mux.HandleFunc("PUT /api/v1/repos/{id}/file", s.wrap(s.handleUploadRaw))
	mux.HandleFunc("POST /api/v1/repos/{id}/files", s.wrap(s.handleUploadMultipart))
	mux.HandleFunc("GET /api/v1/repos/{id}/seadoc-token", s.wrap(s.handleSeadocToken))
	mux.HandleFunc("GET /api/v1/repos/{id}/wopi-token", s.wrap(s.handleWopiToken))
	mux.HandleFunc("GET /api/v1/repos/{id}/commits", s.wrap(s.handleCommits))
	mux.HandleFunc("GET /api/v1/repos/{id}/history", s.wrap(s.handleFileHistory))
	mux.HandleFunc("POST /api/v1/repos/{id}/restore", s.wrap(s.handleRestore))

	mux.HandleFunc("GET /api/v1/repos/{id}/shares", s.wrap(s.handleListShares))
	mux.HandleFunc("POST /api/v1/repos/{id}/shares", s.wrap(s.handleCreateShare))
	mux.HandleFunc("DELETE /api/v1/repos/{id}/shares", s.wrap(s.handleDeleteShare))
	mux.HandleFunc("GET /api/v1/users", s.wrap(s.handleUserLookup))
	mux.HandleFunc("GET /api/v1/search", s.wrap(s.handleSearch))

	mux.HandleFunc("GET /api/v1/groups", s.wrap(s.handleListGroups))
	mux.HandleFunc("POST /api/v1/groups", s.wrap(s.handleCreateGroup))
	mux.HandleFunc("GET /api/v1/groups/{gid}", s.wrap(s.handleGroupDetail))
	mux.HandleFunc("POST /api/v1/groups/{gid}/members", s.wrap(s.handleGroupAddMember))
	mux.HandleFunc("DELETE /api/v1/groups/{gid}/members/{uid}", s.wrap(s.handleGroupRemoveMember))

	// Official group API. The desktop client and the React UI use both the
	// legacy /api2 surface and /api/v2.1; they share handlers and expose the
	// numeric group id stored in groups.seq.
	for _, prefix := range []string{"/api2", "/api/v2.1"} {
		mux.HandleFunc("GET "+prefix+"/groups", s.wrap(s.handleOfficialGroupList))
		mux.HandleFunc("GET "+prefix+"/groups/{$}", s.wrap(s.handleOfficialGroupList))
		mux.HandleFunc("POST "+prefix+"/groups", s.wrap(s.handleOfficialGroupCreate))
		mux.HandleFunc("POST "+prefix+"/groups/{$}", s.wrap(s.handleOfficialGroupCreate))
		mux.HandleFunc("GET "+prefix+"/groups/{gid}", s.wrap(s.handleOfficialGroupDetail))
		mux.HandleFunc("GET "+prefix+"/groups/{gid}/{$}", s.wrap(s.handleOfficialGroupDetail))
		mux.HandleFunc("PUT "+prefix+"/groups/{gid}", s.wrap(s.handleOfficialGroupUpdate))
		mux.HandleFunc("PUT "+prefix+"/groups/{gid}/{$}", s.wrap(s.handleOfficialGroupUpdate))
		mux.HandleFunc("DELETE "+prefix+"/groups/{gid}", s.wrap(s.handleOfficialGroupDelete))
		mux.HandleFunc("DELETE "+prefix+"/groups/{gid}/{$}", s.wrap(s.handleOfficialGroupDelete))

		mux.HandleFunc("GET "+prefix+"/groups/{gid}/members", s.wrap(s.handleOfficialGroupMembers))
		mux.HandleFunc("GET "+prefix+"/groups/{gid}/members/{$}", s.wrap(s.handleOfficialGroupMembers))
		mux.HandleFunc("POST "+prefix+"/groups/{gid}/members", s.wrap(s.handleOfficialGroupAddMember))
		mux.HandleFunc("POST "+prefix+"/groups/{gid}/members/{$}", s.wrap(s.handleOfficialGroupAddMember))
		mux.HandleFunc("POST "+prefix+"/groups/{gid}/members/bulk", s.wrap(s.handleOfficialGroupBulkAdd))
		mux.HandleFunc("POST "+prefix+"/groups/{gid}/members/bulk/{$}", s.wrap(s.handleOfficialGroupBulkAdd))
		mux.HandleFunc("GET "+prefix+"/groups/{gid}/members/{email}", s.wrap(s.handleOfficialGroupMemberDetail))
		mux.HandleFunc("GET "+prefix+"/groups/{gid}/members/{email}/{$}", s.wrap(s.handleOfficialGroupMemberDetail))
		mux.HandleFunc("PUT "+prefix+"/groups/{gid}/members/{email}", s.wrap(s.handleOfficialGroupSetAdmin))
		mux.HandleFunc("PUT "+prefix+"/groups/{gid}/members/{email}/{$}", s.wrap(s.handleOfficialGroupSetAdmin))
		mux.HandleFunc("DELETE "+prefix+"/groups/{gid}/members/{email}", s.wrap(s.handleOfficialGroupRemoveMember))
		mux.HandleFunc("DELETE "+prefix+"/groups/{gid}/members/{email}/{$}", s.wrap(s.handleOfficialGroupRemoveMember))
	}
	for _, prefix := range []string{"/api2", "/api/v2.1"} {
		lib := "repos"
		if prefix == "/api/v2.1" {
			lib = "libraries"
		}
		mux.HandleFunc("GET "+prefix+"/groups/{gid}/"+lib, s.wrap(s.handleOfficialGroupRepos))
		mux.HandleFunc("GET "+prefix+"/groups/{gid}/"+lib+"/{$}", s.wrap(s.handleOfficialGroupRepos))
		mux.HandleFunc("POST "+prefix+"/groups/{gid}/"+lib, s.wrap(s.handleOfficialGroupAddRepo))
		mux.HandleFunc("POST "+prefix+"/groups/{gid}/"+lib+"/{$}", s.wrap(s.handleOfficialGroupAddRepo))
		mux.HandleFunc("DELETE "+prefix+"/groups/{gid}/"+lib+"/{repo_id}", s.wrap(s.handleOfficialGroupRemoveRepo))
		mux.HandleFunc("DELETE "+prefix+"/groups/{gid}/"+lib+"/{repo_id}/{$}", s.wrap(s.handleOfficialGroupRemoveRepo))
	}
	mux.HandleFunc("GET /api/v2.1/all-groups", s.wrap(s.handleAllGroups))
	mux.HandleFunc("GET /api/v2.1/all-groups/{$}", s.wrap(s.handleAllGroups))
	mux.HandleFunc("GET /api/v2.1/shareable-groups", s.wrap(s.handleShareableGroups))
	mux.HandleFunc("GET /api/v2.1/shareable-groups/{$}", s.wrap(s.handleShareableGroups))
	for _, method := range []string{"GET", "POST"} {
		mux.HandleFunc(method+" /api/v2.1/groups/{gid}/group-owned-libraries", s.wrap(s.handleGroupOwnedLibraries))
		mux.HandleFunc(method+" /api/v2.1/groups/{gid}/group-owned-libraries/{$}", s.wrap(s.handleGroupOwnedLibraries))
	}
	mux.HandleFunc("PUT /api/v2.1/groups/{gid}/group-owned-libraries/{repo_id}", s.wrap(s.handleGroupOwnedLibraryUpdate))
	mux.HandleFunc("PUT /api/v2.1/groups/{gid}/group-owned-libraries/{repo_id}/{$}", s.wrap(s.handleGroupOwnedLibraryUpdate))
	mux.HandleFunc("DELETE /api/v2.1/groups/{gid}/group-owned-libraries/{repo_id}", s.wrap(s.handleGroupOwnedLibraryDelete))
	mux.HandleFunc("DELETE /api/v2.1/groups/{gid}/group-owned-libraries/{repo_id}/{$}", s.wrap(s.handleGroupOwnedLibraryDelete))
	mux.HandleFunc("PUT /api/v2.1/groups/{gid}/group-owned-libraries/{repo_id}/transfer", s.wrap(s.handleGroupOwnedLibraryTransfer))
	mux.HandleFunc("PUT /api/v2.1/groups/{gid}/group-owned-libraries/{repo_id}/transfer/{$}", s.wrap(s.handleGroupOwnedLibraryTransfer))

	// Unknown API paths must be JSON 404s, not the web UI's HTML index.
	mux.HandleFunc("/api2/", apiNotFound)
	mux.HandleFunc("/api/v2.1/", apiNotFound)

	mux.HandleFunc("GET /api/v1/repos/{id}/trash", s.wrap(s.handleTrashList))
	mux.HandleFunc("DELETE /api/v1/repos/{id}/trash/{trashID}", s.wrap(s.handleTrashDelete))
	mux.HandleFunc("DELETE /api/v1/repos/{id}/trash", s.wrap(s.handleTrashDelete))
	mux.HandleFunc("POST /api/v1/repos/{id}/trash/restore", s.wrap(s.handleTrashRestore))

	// public share links
	mux.HandleFunc("GET /f/{token}", s.linkRoute)
	mux.HandleFunc("GET /f/{token}/", s.linkRoute)
	mux.HandleFunc("POST /f/{token}", s.linkRoute)
	mux.HandleFunc("POST /f/{token}/", s.linkRoute)
	mux.HandleFunc("GET /d/{token}", s.linkRoute)
	mux.HandleFunc("GET /d/{token}/", s.linkRoute)
	mux.HandleFunc("POST /d/{token}", s.linkRoute)
	mux.HandleFunc("POST /d/{token}/", s.linkRoute)
	mux.HandleFunc("GET /s/{token}/raw", s.handleLinkRaw)
	mux.HandleFunc("GET /s/{token}/preview", s.handleLinkPreview)

	mux.HandleFunc("GET /api/v1/repos/{id}/links", s.wrap(s.handleListLinks))
	mux.HandleFunc("POST /api/v1/repos/{id}/links", s.wrap(s.handleCreateLink))
	mux.HandleFunc("DELETE /api/v1/repos/{id}/links/{token}", s.wrap(s.handleDeleteLink))

	mux.Handle("/", s.Assets)
	return withCommonHeaders(mux)
}

func withCommonHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "same-origin")
		for _, h := range []string{
			"https://", "http://",
		} {
			_ = h
		}
		next.ServeHTTP(w, r)
	})
}

// ---- plumbing -------------------------------------------------------------

type apiError struct {
	Error string `json:"error"`
	Code  string `json:"code,omitempty"`
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

func fail(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, apiError{Error: msg})
}

func readJSON(r *http.Request, v any) error {
	defer r.Body.Close()
	dec := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
	return dec.Decode(v)
}

// authUser resolves the caller, or writes 401 and returns nil.
func (s *Server) authUser(w http.ResponseWriter, r *http.Request) *db.User {
	tok := bearerToken(r)
	if tok == "" {
		fail(w, http.StatusUnauthorized, "authentication required")
		return nil
	}
	u, err := s.Meta.TokenUser(tok)
	if err != nil {
		fail(w, http.StatusUnauthorized, "session expired")
		return nil
	}
	return u
}

func bearerToken(r *http.Request) string {
	h := r.Header.Get("Authorization")
	low := strings.ToLower(h)
	// accept both schemes: the web UI uses Bearer, but tokens minted by the
	// client API (/api2) are conventionally sent as "Token <t>"
	for _, scheme := range []string{"bearer ", "token "} {
		if strings.HasPrefix(low, scheme) {
			return strings.TrimSpace(h[len(scheme):])
		}
	}
	if c, err := r.Cookie("seafile_token"); err == nil {
		return c.Value
	}
	return ""
}

type authedHandler func(http.ResponseWriter, *http.Request, *db.User)

func (s *Server) wrap(h authedHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		u := s.authUser(w, r)
		if u == nil {
			return
		}
		h(w, r, u)
	}
}

// rootID resolves a commit id to the root directory id it points at.
// Tree operations work on tree ids, never on commit ids.
func (s *Server) rootID(repoID, commitID string) (string, error) {
	c, err := core.LoadCommit(s.Obj, repoID, commitID)
	if err != nil {
		return "", err
	}
	return c.RootID, nil
}

// ---- auth -----------------------------------------------------------------

func (s *Server) handleServerInfo(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"version":      "0.1.0-m1",
		"product":      "seafile-go",
		"features":     []string{"chunked-upload", "version-history", "webdav-off"},
		"encrypted":    false,
		"wopi":         s.wopiURL != "",
		"seadoc":       len(s.seadocKey) != 0,
		"registration": s.auth.SignupEnabled(),
		"ldap":         s.auth.LDAPEnabled(),
		"saml":         s.saml != nil,
	})
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Email    string `json:"email"`
		Password string `json:"password"`
		Device   string `json:"device"`
	}
	if err := readJSON(r, &req); err != nil {
		fail(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	email := strings.ToLower(strings.TrimSpace(req.Email))
	if !s.limiter.Allowed(email) {
		fail(w, http.StatusTooManyRequests, "too many failed attempts, try again later")
		return
	}
	u, err := s.auth.Authenticate(email, req.Password)
	if err != nil || u == nil {
		s.limiter.Fail(email)
		// same message for every failure: do not leak which emails exist
		fail(w, http.StatusUnauthorized, "email or password is incorrect")
		return
	}
	s.limiter.Reset(email)
	s.issueSession(w, r, u, http.StatusOK)
}

// handleRegister is the public local-signup endpoint. It is closed unless the
// deployment explicitly enabled self-registration.
// handleAuthSession is deliberately public and always 200: the login page can
// ask whether a SAML/HttpOnly cookie already identifies a user without causing
// a noisy 401 in the browser console.
func (s *Server) handleAuthSession(w http.ResponseWriter, r *http.Request) {
	tok := bearerToken(r)
	if tok == "" {
		writeJSON(w, http.StatusOK, map[string]any{"user": nil})
		return
	}
	u, err := s.Meta.TokenUser(tok)
	if err != nil || u == nil {
		writeJSON(w, http.StatusOK, map[string]any{"user": nil})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"user": map[string]any{"id": u.ID, "email": u.Email, "name": u.Name, "is_admin": u.IsAdmin},
	})
}

func (s *Server) handleRegister(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Email    string `json:"email"`
		Password string `json:"password"`
		Name     string `json:"name"`
	}
	if err := readJSON(r, &req); err != nil {
		fail(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	u, err := s.auth.Register(req.Email, req.Password, req.Name)
	if err != nil {
		switch {
		case errors.Is(err, authn.ErrSignupDisabled):
			fail(w, http.StatusForbidden, "local registration is disabled")
		case errors.Is(err, authn.ErrUserExists):
			fail(w, http.StatusConflict, "account already exists")
		default:
			fail(w, http.StatusBadRequest, err.Error())
		}
		return
	}
	s.issueSession(w, r, u, http.StatusCreated)
}

// issueSession mints the DB-backed token and the browser cookie shared by
// password login, registration and SAML SSO.
func (s *Server) issueSession(w http.ResponseWriter, r *http.Request, u *db.User, code int) {
	tok, ok := s.beginSession(w, r, u)
	if !ok {
		return
	}
	writeJSON(w, code, map[string]any{
		"token": tok,
		"user":  map[string]any{"id": u.ID, "email": u.Email, "name": u.Name},
	})
}

func (s *Server) beginSession(w http.ResponseWriter, r *http.Request, u *db.User) (string, bool) {
	tok, err := auth.NewToken()
	if err != nil {
		fail(w, http.StatusInternalServerError, "could not create session")
		return "", false
	}
	expires := time.Now().Add(auth.TokenTTL).Unix()
	if err := s.Meta.CreateToken(tok, u.ID, r.UserAgent(), expires); err != nil {
		fail(w, http.StatusInternalServerError, "could not create session")
		return "", false
	}
	http.SetCookie(w, &http.Cookie{
		Name: "seafile_token", Value: tok, Path: "/",
		HttpOnly: true, SameSite: http.SameSiteLaxMode, MaxAge: int(auth.TokenTTL.Seconds()),
	})
	return tok, true
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if tok := bearerToken(r); tok != "" {
		_ = s.Meta.DeleteToken(tok)
	}
	http.SetCookie(w, &http.Cookie{Name: "seafile_token", Value: "", Path: "/", MaxAge: -1})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleMe(w http.ResponseWriter, r *http.Request, u *db.User) {
	writeJSON(w, http.StatusOK, map[string]any{
		"id": u.ID, "email": u.Email, "name": u.Name, "is_admin": u.IsAdmin,
	})
}

// ---- repos ----------------------------------------------------------------

func (s *Server) handleListRepos(w http.ResponseWriter, r *http.Request, u *db.User) {
	// Deliberately not the admin all-library view: the sidebar must show only
	// libraries the user owns or was explicitly given.
	repos, err := s.Meta.ListVisibleRepos(u.ID)
	if err != nil {
		s.Log.Error("list repos", "err", err)
		fail(w, http.StatusInternalServerError, "could not list libraries")
		return
	}
	s.enrichRepos(repos, u)
	writeJSON(w, http.StatusOK, map[string]any{"repos": repos})
}

func (s *Server) handleAdminListRepos(w http.ResponseWriter, r *http.Request, u *db.User) {
	if !u.IsAdmin {
		fail(w, http.StatusForbidden, "administrator only")
		return
	}
	repos, err := s.Meta.ListAllRepos(u.ID)
	if err != nil {
		s.Log.Error("list all repos", "err", err)
		fail(w, http.StatusInternalServerError, "could not list libraries")
		return
	}
	s.enrichRepos(repos, u)
	writeJSON(w, http.StatusOK, map[string]any{"repos": repos})
}

func (s *Server) enrichRepos(repos []*db.Repo, u *db.User) {
	for i := range repos {
		repos[i].Encrypted = s.Sync.Encrypted(repos[i])
		repos[i].LibNeedDecrypt = s.repoLocked(repos[i], u)
	}
}

func (s *Server) handleCreateRepo(w http.ResponseWriter, r *http.Request, u *db.User) {
	var req struct {
		Name string `json:"name"`
		Desc string `json:"desc"`
	}
	if err := readJSON(r, &req); err != nil {
		fail(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	name := strings.TrimSpace(req.Name)
	if name == "" || len(name) > 128 || strings.ContainsAny(name, "/\\") {
		fail(w, http.StatusBadRequest, "library name must be 1-128 characters without slashes")
		return
	}
	id, err := auth.NewUUID()
	if err != nil {
		fail(w, http.StatusInternalServerError, "could not allocate library id")
		return
	}
	now := time.Now().Unix()
	repo := &db.Repo{ID: id, Owner: u.ID, Name: name, Desc: req.Desc, CTime: now, MTime: now}
	if err := s.Meta.CreateRepo(repo); err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			fail(w, http.StatusConflict, "a library with that name already exists")
			return
		}
		s.Log.Error("create repo", "err", err)
		fail(w, http.StatusInternalServerError, "could not create library")
		return
	}
	// empty library still needs a root commit so clients have a head
	commitID, err := s.commitTree(repo, u, core.EmptyID, "Created library")
	if err != nil {
		s.Log.Error("initial commit", "err", err)
		fail(w, http.StatusInternalServerError, "could not initialise library")
		return
	}
	repo.Head = commitID
	writeJSON(w, http.StatusCreated, map[string]any{"repo": repo})
}

func (s *Server) handleRenameRepo(w http.ResponseWriter, r *http.Request, u *db.User) {
	id := r.PathValue("id")
	repo, err := s.Meta.RepoByID(id, u.ID, u.IsAdmin)
	if err != nil {
		fail(w, http.StatusNotFound, "library not found")
		return
	}
	if repo.Owner != u.ID && !u.IsAdmin {
		fail(w, http.StatusForbidden, "only the owner can do that")
		return
	}
	if repo.Owner != u.ID {
		fail(w, http.StatusForbidden, "only the owner can rename this library")
		return
	}
	var req struct {
		Name string  `json:"name"`
		Desc *string `json:"desc"`
	}
	if err := readJSON(r, &req); err != nil {
		fail(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	name := strings.TrimSpace(req.Name)
	if name == "" || len(name) > 128 {
		fail(w, http.StatusBadRequest, "invalid library name")
		return
	}
	desc := repo.Desc
	if req.Desc != nil {
		desc = *req.Desc
	}
	if err := s.Meta.RenameRepo(repo.ID, repo.Owner, name, desc, time.Now().Unix()); err != nil {
		fail(w, http.StatusConflict, "could not rename library")
		return
	}
	repo.Name, repo.Desc = name, desc
	writeJSON(w, http.StatusOK, map[string]any{"repo": repo})
}

func (s *Server) handleDeleteRepo(w http.ResponseWriter, r *http.Request, u *db.User) {
	id := r.PathValue("id")
	repo, err := s.Meta.RepoByID(id, u.ID, u.IsAdmin)
	if err != nil {
		fail(w, http.StatusNotFound, "library not found")
		return
	}
	if repo.Owner != u.ID && !u.IsAdmin {
		fail(w, http.StatusForbidden, "only the owner can do that")
		return
	}
	if repo.Owner != u.ID {
		fail(w, http.StatusForbidden, "only the owner can delete this library")
		return
	}
	if err := s.Meta.DeleteRepo(repo.ID, repo.Owner); err != nil {
		fail(w, http.StatusInternalServerError, "could not delete library")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleRepoStatus(w http.ResponseWriter, r *http.Request, u *db.User) {
	repo, err := s.Meta.RepoByID(r.PathValue("id"), u.ID, u.IsAdmin)
	if err != nil {
		fail(w, http.StatusNotFound, "library not found")
		return
	}
	repo.Encrypted = s.Sync.Encrypted(repo)
	repo.LibNeedDecrypt = s.repoLocked(repo, u)
	writeJSON(w, http.StatusOK, map[string]any{"repo": repo})
}

// ---- directory browsing ---------------------------------------------------

type entryDTO struct {
	Name  string `json:"name"`
	Type  string `json:"type"`
	Size  int64  `json:"size"`
	MTime int64  `json:"mtime"`
	ID    string `json:"id"`
	Mod   string `json:"modifier,omitempty"`
}

func toDTO(e core.Dirent) entryDTO {
	t := "file"
	if e.IsDir() {
		t = "dir"
	}
	return entryDTO{Name: e.Name, Type: t, Size: e.Size, MTime: e.Mtime, ID: e.ID, Mod: e.Modifier}
}

func (s *Server) handleListDir(w http.ResponseWriter, r *http.Request, u *db.User) {
	repo, err := s.Meta.RepoByID(r.PathValue("id"), u.ID, u.IsAdmin)
	if err != nil {
		fail(w, http.StatusNotFound, "library not found")
		return
	}
	root := repo.Head
	if c := r.URL.Query().Get("commit"); c != "" {
		root = c
	}
	rootTree, err := s.rootID(repo.ID, root)
	if err != nil {
		fail(w, http.StatusNotFound, "version not found")
		return
	}
	p := r.URL.Query().Get("path")
	tree := &core.Tree{St: s.Obj, RepoID: repo.ID}
	dirID, err := tree.ResolveDir(rootTree, core.SplitPath(p))
	if err != nil {
		if errors.Is(err, core.ErrNotFound) || errors.Is(err, core.ErrNotDir) {
			fail(w, http.StatusNotFound, "no such directory")
			return
		}
		fail(w, http.StatusInternalServerError, "could not read directory")
		return
	}
	d, err := core.LoadDir(s.Obj, repo.ID, dirID)
	if err != nil {
		fail(w, http.StatusInternalServerError, "could not read directory")
		return
	}
	out := make([]entryDTO, 0, len(d.Entries))
	for _, e := range d.Entries {
		out = append(out, toDTO(e))
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"path": p, "commit": root, "repo": repo, "entries": out,
	})
}

func (s *Server) handleMkdir(w http.ResponseWriter, r *http.Request, u *db.User) {
	repo, err := s.Meta.RepoByID(r.PathValue("id"), u.ID, u.IsAdmin)
	if err != nil {
		fail(w, http.StatusNotFound, "library not found")
		return
	}
	if !writeAllowed(w, repo, u) {
		return
	}
	var req struct {
		Path string `json:"path"`
	}
	if err := readJSON(r, &req); err != nil {
		fail(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	parts := core.SplitPath(req.Path)
	if len(parts) == 0 {
		fail(w, http.StatusBadRequest, "invalid path")
		return
	}

	unlock := s.repoLock(repo.ID)
	defer unlock()

	rootTree, err := s.rootID(repo.ID, repo.Head)
	if err != nil {
		fail(w, http.StatusInternalServerError, "library head is unreadable")
		return
	}
	newRoot, changed, err := (&core.Tree{St: s.Obj, RepoID: repo.ID}).Mkdir(rootTree, parts, time.Now().Unix())
	if err != nil {
		if errors.Is(err, core.ErrExists) {
			fail(w, http.StatusConflict, err.Error())
			return
		}
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	if !changed {
		writeJSON(w, http.StatusOK, map[string]any{"commit": repo.Head, "changed": false})
		return
	}
	commitID, err := s.commitTree(repo, u, newRoot, "Create directory "+req.Path)
	if err != nil {
		fail(w, http.StatusInternalServerError, "could not commit")
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"commit": commitID, "changed": true})
}

func (s *Server) handleDeleteEntry(w http.ResponseWriter, r *http.Request, u *db.User) {
	repo, err := s.Meta.RepoByID(r.PathValue("id"), u.ID, u.IsAdmin)
	if err != nil {
		fail(w, http.StatusNotFound, "library not found")
		return
	}
	if !writeAllowed(w, repo, u) {
		return
	}
	parts := core.SplitPath(r.URL.Query().Get("path"))
	if len(parts) == 0 {
		fail(w, http.StatusBadRequest, "cannot delete the library root")
		return
	}

	unlock := s.repoLock(repo.ID)
	defer unlock()

	tree := &core.Tree{St: s.Obj, RepoID: repo.ID}
	rootTree, err := s.rootID(repo.ID, repo.Head)
	if err != nil {
		fail(w, http.StatusInternalServerError, "library head is unreadable")
		return
	}
	// snapshot the entry first: once committed away, the only way back is the
	// object id we just remembered
	if err := s.recordTrash(repo, u, parts); err != nil {
		if errors.Is(err, core.ErrNotFound) {
			fail(w, http.StatusNotFound, "no such file or directory")
			return
		}
		fail(w, http.StatusInternalServerError, err.Error())
		return
	}
	newRoot, err := tree.Remove(rootTree, parts)
	if err != nil {
		if errors.Is(err, core.ErrNotFound) {
			fail(w, http.StatusNotFound, "no such file or directory")
			return
		}
		fail(w, http.StatusInternalServerError, err.Error())
		return
	}
	commitID, err := s.commitTree(repo, u, newRoot, "Delete "+strings.Join(parts, "/"))
	if err != nil {
		fail(w, http.StatusInternalServerError, "could not commit")
		return
	}
	// a deleted document must not keep a live SeaDoc UUID
	gone := "/" + strings.Join(parts, "/")
	s.Meta.DeleteFileUUID(repo.ID, gone, false)
	s.Meta.DeleteFileUUID(repo.ID, gone, true)
	writeJSON(w, http.StatusOK, map[string]any{"commit": commitID})
}

func (s *Server) handleRenameEntry(w http.ResponseWriter, r *http.Request, u *db.User) {
	repo, err := s.Meta.RepoByID(r.PathValue("id"), u.ID, u.IsAdmin)
	if err != nil {
		fail(w, http.StatusNotFound, "library not found")
		return
	}
	if !writeAllowed(w, repo, u) {
		return
	}
	var req struct {
		From string `json:"from"`
		To   string `json:"to"`
	}
	if err := readJSON(r, &req); err != nil {
		fail(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	from, to := core.SplitPath(req.From), core.SplitPath(req.To)
	if len(from) == 0 || len(to) == 0 {
		fail(w, http.StatusBadRequest, "invalid path")
		return
	}

	unlock := s.repoLock(repo.ID)
	defer unlock()

	tree := &core.Tree{St: s.Obj, RepoID: repo.ID}
	rootTree, err := s.rootID(repo.ID, repo.Head)
	if err != nil {
		fail(w, http.StatusInternalServerError, "library head is unreadable")
		return
	}
	// refuse to silently overwrite an existing target
	if _, err := tree.Resolve(rootTree, to); err == nil {
		if !samePath(from, to) {
			fail(w, http.StatusConflict, "target already exists")
			return
		}
	}
	newRoot, err := tree.Rename(rootTree, from, to)
	if err != nil {
		if errors.Is(err, core.ErrNotFound) {
			fail(w, http.StatusNotFound, "no such file or directory")
			return
		}
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	commitID, err := s.commitTree(repo, u, newRoot, "Rename to "+req.To)
	if err != nil {
		fail(w, http.StatusInternalServerError, "could not commit")
		return
	}
	// keep the SeaDoc UUID attached to the document across the rename
	oldPath, newPath := "/"+strings.Join(from, "/"), "/"+strings.Join(to, "/")
	s.Meta.MoveFileUUID(repo.ID, oldPath, newPath, false)
	s.Meta.MoveFileUUID(repo.ID, oldPath, newPath, true)
	writeJSON(w, http.StatusOK, map[string]any{"commit": commitID})
}

func samePath(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// ---- upload / download ----------------------------------------------------

func (s *Server) handleUploadRaw(w http.ResponseWriter, r *http.Request, u *db.User) {
	repo, err := s.Meta.RepoByID(r.PathValue("id"), u.ID, u.IsAdmin)
	if err != nil {
		fail(w, http.StatusNotFound, "library not found")
		return
	}
	if !writeAllowed(w, repo, u) {
		return
	}
	name := r.URL.Query().Get("name")
	if name == "" || strings.ContainsAny(name, "/\\") {
		fail(w, http.StatusBadRequest, "name must be a plain file name")
		return
	}
	dirParts := core.SplitPath(r.URL.Query().Get("path"))

	unlock := s.repoLock(repo.ID)
	defer unlock()

	if err := s.saveUpload(repo, u, dirParts, name, r.Body, r.ContentLength); err != nil {
		s.Log.Error("raw upload", "err", err)
		fail(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "commit": repo.Head})
}

func (s *Server) handleUploadMultipart(w http.ResponseWriter, r *http.Request, u *db.User) {
	repo, err := s.Meta.RepoByID(r.PathValue("id"), u.ID, u.IsAdmin)
	if err != nil {
		fail(w, http.StatusNotFound, "library not found")
		return
	}
	if !writeAllowed(w, repo, u) {
		return
	}
	dirParts := core.SplitPath(r.URL.Query().Get("path"))

	mr, err := r.MultipartReader()
	if err != nil {
		fail(w, http.StatusBadRequest, "expected multipart/form-data")
		return
	}

	unlock := s.repoLock(repo.ID)
	defer unlock()

	rootTree, err := s.rootID(repo.ID, repo.Head)
	if err != nil {
		fail(w, http.StatusInternalServerError, "library head is broken")
		return
	}

	count := 0
	first := ""
	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			fail(w, http.StatusBadRequest, "malformed multipart body")
			return
		}
		name := part.FileName()
		if name == "" {
			part.Close()
			continue
		}
		// browsers may send a full path; keep the base name only
		name = path.Base(strings.ReplaceAll(name, "\\", "/"))
		newRoot, err := s.stageUpload(repo, rootTree, u, dirParts, name, part)
		part.Close()
		if err != nil {
			s.Log.Error("multipart upload", "file", name, "err", err)
			fail(w, http.StatusInternalServerError, "upload of "+name+" failed: "+err.Error())
			return
		}
		rootTree = newRoot
		if count == 0 {
			first = name
		}
		count++
	}
	if count == 0 {
		fail(w, http.StatusBadRequest, "no files in request")
		return
	}

	// One commit for the whole batch, so the version history stays readable.
	desc := "Upload " + first
	if count > 1 {
		desc = fmt.Sprintf("Upload %d files (%s +%d more)", count, first, count-1)
	}
	commitID, err := s.commitTree(repo, u, rootTree, desc)
	if err != nil {
		fail(w, http.StatusInternalServerError, "could not commit")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "files": count, "commit": commitID})
}

// stageUpload chunks the body, writes the objects and returns an updated root
// tree id, but creates no commit. Callers uploading a batch stage every file
// and then commit once, so one upload yields one commit instead of N.
// The caller must hold the repo lock.
func (s *Server) stageUpload(repo *db.Repo, root string, u *db.User, dirParts []string, name string, body io.Reader) (string, error) {
	tree := &core.Tree{St: s.Obj, RepoID: repo.ID}

	// resolve the destination directory first so a bad path fails before
	// we spend time chunking a large file
	if _, err := tree.ResolveDir(root, dirParts); err != nil {
		return "", fmt.Errorf("destination directory does not exist")
	}

	f, err := core.WriteFile(s.Obj, repo.ID, body)
	if err != nil {
		return "", err
	}

	parts := append(append([]string{}, dirParts...), name)
	return tree.Upsert(root, parts, core.Dirent{
		ID: f.ID(), Mode: core.ModeFile, Name: name,
		Size: f.Size, IsRegular: true,
		Mtime: time.Now().Unix(), Modifier: u.Name,
	})
}

// saveUpload stages a single-file upload and commits it.
// The caller must hold the repo lock.
func (s *Server) saveUpload(repo *db.Repo, u *db.User, dirParts []string, name string, body io.Reader, _ int64) error {
	rootTree, err := s.rootID(repo.ID, repo.Head)
	if err != nil {
		return err
	}
	newRoot, err := s.stageUpload(repo, rootTree, u, dirParts, name, body)
	if err != nil {
		return err
	}
	commitID, err := s.commitTree(repo, u, newRoot, "Upload "+name)
	if err != nil {
		return err
	}
	repo.Head = commitID
	return nil
}

func (s *Server) handleDownload(w http.ResponseWriter, r *http.Request, u *db.User) {
	s.serveRepoFile(w, r, u, false)
}

func (s *Server) handlePreview(w http.ResponseWriter, r *http.Request, u *db.User) {
	s.serveRepoFile(w, r, u, true)
}

func (s *Server) serveRepoFile(w http.ResponseWriter, r *http.Request, u *db.User, inline bool) {
	repo, err := s.Meta.RepoByID(r.PathValue("id"), u.ID, u.IsAdmin)
	if err != nil {
		fail(w, http.StatusNotFound, "library not found")
		return
	}
	root := repo.Head
	if c := r.URL.Query().Get("commit"); c != "" {
		root = c
	}
	rootTree, err := s.rootID(repo.ID, root)
	if err != nil {
		fail(w, http.StatusNotFound, "version not found")
		return
	}
	parts := core.SplitPath(r.URL.Query().Get("path"))
	if len(parts) == 0 {
		fail(w, http.StatusBadRequest, "path is required")
		return
	}
	tree := &core.Tree{St: s.Obj, RepoID: repo.ID}
	e, err := tree.Resolve(rootTree, parts)
	if err != nil {
		fail(w, http.StatusNotFound, "no such file")
		return
	}
	if e.IsDir() {
		fail(w, http.StatusBadRequest, "path is a directory")
		return
	}
	f, err := core.LoadFile(s.Obj, repo.ID, e.ID)
	if err != nil {
		fail(w, http.StatusInternalServerError, "could not read file object")
		return
	}
	var cipher *repoenc.Cipher
	if s.Sync.Encrypted(repo) {
		cipher = s.Sync.Keyring.Get(repo.ID, u.ID)
		if cipher == nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(440)
			fmt.Fprint(w, `{"error":"这个加密库需要先输入密码"}`)
			return
		}
	}

	name := parts[len(parts)-1]
	contentType := "application/octet-stream"
	if inline {
		contentType = inlineMime(name)
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if inline {
		w.Header().Set("Content-Disposition", contentDispositionKind("inline", name))
	} else {
		w.Header().Set("Content-Disposition", contentDisposition(name))
	}
	w.Header().Set("Accept-Ranges", "bytes")
	w.Header().Set("ETag", `"`+e.ID+`"`)
	w.Header().Set("Last-Modified", time.Unix(e.Mtime, 0).UTC().Format(http.TimeFormat))

	start, length := int64(0), int64(-1)
	rng := r.Header.Get("Range")
	if rng != "" {
		var ok bool
		start, length, ok = parseRange(rng, f.Size)
		if !ok {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", f.Size))
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, start+length-1, f.Size))
		w.Header().Set("Content-Length", strconv.FormatInt(length, 10))
		w.WriteHeader(http.StatusPartialContent)
	} else {
		w.Header().Set("Content-Length", strconv.FormatInt(f.Size, 10))
		w.WriteHeader(http.StatusOK)
	}
	if r.Method == http.MethodHead {
		return
	}
	var streamErr error
	if cipher != nil {
		_, streamErr = writeDecryptedRange(s.Obj, repo.ID, f, cipher, start, length, w)
	} else {
		_, streamErr = core.ReadRange(s.Obj, repo.ID, f, start, length, w)
	}
	if streamErr != nil {
		s.Log.Error("download stream", "err", streamErr)
	}
}

func inlineMime(name string) string {
	switch strings.ToLower(path.Ext(name)) {
	case ".pdf":
		return "application/pdf"
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".gif":
		return "image/gif"
	case ".webp":
		return "image/webp"
	case ".bmp":
		return "image/bmp"
	case ".avif":
		return "image/avif"
	case ".txt", ".md", ".log":
		return "text/plain; charset=utf-8"
	case ".csv":
		return "text/csv; charset=utf-8"
	case ".mp4", ".m4v":
		return "video/mp4"
	case ".webm":
		return "video/webm"
	case ".ogv":
		return "video/ogg"
	case ".mov":
		return "video/quicktime"
	case ".mkv":
		return "video/x-matroska"
	case ".mp3":
		return "audio/mpeg"
	case ".m4a":
		return "audio/mp4"
	case ".aac":
		return "audio/aac"
	case ".wav":
		return "audio/wav"
	case ".flac":
		return "audio/flac"
	case ".ogg", ".oga", ".opus":
		return "audio/ogg"
	default:
		return "application/octet-stream"
	}
}

func contentDisposition(name string) string {
	return contentDispositionKind("attachment", name)
}

func contentDispositionKind(kind, name string) string {
	safe := strings.Map(func(r rune) rune {
		if r == '"' || r == '\\' || r < 0x20 {
			return -1
		}
		return r
	}, name)
	ascii := true
	for _, r := range safe {
		if r > 127 {
			ascii = false
			break
		}
	}
	if ascii {
		return kind + `; filename="` + safe + `"`
	}
	return kind + `; filename="download"; filename*=UTF-8''` + pathEscape(safe)
}

func pathEscape(s string) string {
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') ||
			r == '-' || r == '.' || r == '_' || r == '~' {
			b.WriteRune(r)
			continue
		}
		b.WriteString(fmt.Sprintf("%%%02X", []byte(string(r))))
	}
	return b.String()
}

// parseRange understands a single "bytes=a-b" range.
func parseRange(v string, size int64) (start, length int64, ok bool) {
	if !strings.HasPrefix(v, "bytes=") {
		return 0, 0, false
	}
	sp := strings.SplitN(strings.TrimPrefix(v, "bytes="), ",", 2)[0]
	dash := strings.IndexByte(sp, '-')
	if dash < 0 {
		return 0, 0, false
	}
	fromStr, toStr := sp[:dash], sp[dash+1:]
	if fromStr == "" {
		// suffix range: last N bytes
		n, err := strconv.ParseInt(toStr, 10, 64)
		if err != nil || n <= 0 {
			return 0, 0, false
		}
		if n > size {
			n = size
		}
		return size - n, n, true
	}
	from, err := strconv.ParseInt(fromStr, 10, 64)
	if err != nil || from < 0 || from >= size {
		return 0, 0, false
	}
	if toStr == "" {
		return from, size - from, true
	}
	to, err := strconv.ParseInt(toStr, 10, 64)
	if err != nil || to < from {
		return 0, 0, false
	}
	if to >= size {
		to = size - 1
	}
	return from, to - from + 1, true
}

// ---- history --------------------------------------------------------------

func (s *Server) handleCommits(w http.ResponseWriter, r *http.Request, u *db.User) {
	repo, err := s.Meta.RepoByID(r.PathValue("id"), u.ID, u.IsAdmin)
	if err != nil {
		fail(w, http.StatusNotFound, "library not found")
		return
	}
	limit := 50
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= 200 {
			limit = n
		}
	}
	cur := repo.Head
	out := make([]map[string]any, 0, limit)
	for len(out) < limit && cur != "" {
		c, err := core.LoadCommit(s.Obj, repo.ID, cur)
		if err != nil {
			break
		}
		out = append(out, map[string]any{
			"id": c.CommitID, "desc": c.Description, "creator": c.CreatorName,
			"ctime": c.CTime, "root": c.RootID, "parent": c.ParentID,
		})
		cur = c.ParentID
	}
	writeJSON(w, http.StatusOK, map[string]any{"commits": out})
}

func (s *Server) handleFileHistory(w http.ResponseWriter, r *http.Request, u *db.User) {
	repo, err := s.Meta.RepoByID(r.PathValue("id"), u.ID, u.IsAdmin)
	if err != nil {
		fail(w, http.StatusNotFound, "library not found")
		return
	}
	parts := core.SplitPath(r.URL.Query().Get("path"))
	if len(parts) == 0 {
		fail(w, http.StatusBadRequest, "path is required")
		return
	}
	limit := 25
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= 200 {
			limit = n
		}
	}
	tree := &core.Tree{St: s.Obj, RepoID: repo.ID}
	var out []map[string]any
	cur := repo.Head
	for len(out) < limit && cur != "" {
		c, err := core.LoadCommit(s.Obj, repo.ID, cur)
		if err != nil {
			break
		}
		e, err := tree.Resolve(c.RootID, parts)
		if err == nil {
			// only list commits that actually changed this path: compare against
			// the parent tree, so an upload of an unrelated file adds no row
			changed := true
			if c.ParentID != "" {
				if pc, perr := core.LoadCommit(s.Obj, repo.ID, c.ParentID); perr == nil {
					if pe, perr := tree.Resolve(pc.RootID, parts); perr == nil {
						changed = pe.ID != e.ID
					}
				}
			}
			if changed {
				out = append(out, map[string]any{
					"commit": c.CommitID, "desc": c.Description, "creator": c.CreatorName,
					"ctime": c.CTime, "size": e.Size, "id": e.ID,
				})
			}
		}
		cur = c.ParentID
	}
	writeJSON(w, http.StatusOK, map[string]any{"path": r.URL.Query().Get("path"), "versions": out})
}

func (s *Server) handleRestore(w http.ResponseWriter, r *http.Request, u *db.User) {
	repo, err := s.Meta.RepoByID(r.PathValue("id"), u.ID, u.IsAdmin)
	if err != nil {
		fail(w, http.StatusNotFound, "library not found")
		return
	}
	if !writeAllowed(w, repo, u) {
		return
	}
	var req struct {
		Path   string `json:"path"`
		Commit string `json:"commit"`
	}
	if err := readJSON(r, &req); err != nil {
		fail(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	parts := core.SplitPath(req.Path)
	if len(parts) == 0 || req.Commit == "" {
		fail(w, http.StatusBadRequest, "path and commit are required")
		return
	}

	unlock := s.repoLock(repo.ID)
	defer unlock()

	tree := &core.Tree{St: s.Obj, RepoID: repo.ID}
	srcRoot, err := s.rootID(repo.ID, req.Commit)
	if err != nil {
		fail(w, http.StatusNotFound, "version not found")
		return
	}
	e, err := tree.Resolve(srcRoot, parts)
	if err != nil {
		fail(w, http.StatusNotFound, "path not found in that version")
		return
	}
	headRoot, err := s.rootID(repo.ID, repo.Head)
	if err != nil {
		fail(w, http.StatusInternalServerError, "library head is unreadable")
		return
	}
	newRoot, err := tree.Upsert(headRoot, parts, e)
	if err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	commitID, err := s.commitTree(repo, u, newRoot, "Restore "+req.Path+" from "+req.Commit[:8])
	if err != nil {
		fail(w, http.StatusInternalServerError, "could not commit")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"commit": commitID})
}

// ---- commit ---------------------------------------------------------------

// commitTree flushes pending objects, records a commit and moves the head.
func (s *Server) commitTree(repo *db.Repo, u *db.User, rootID, desc string) (string, error) {
	tree := &core.Tree{St: s.Obj, RepoID: repo.ID}
	stats, err := tree.Stats(rootID)
	if err != nil {
		return "", err
	}
	// blocks and trees must be durable before the commit pointing at them
	if err := s.Obj.Sync(); err != nil {
		return "", err
	}
	now := time.Now().Unix()
	c := core.NewCommit(rootID, repo.ID, u.ID, u.Name, desc, now, repo.Head, repo.Name, repo.Desc)
	if err := core.SaveCommit(s.Obj, c); err != nil {
		return "", err
	}
	if err := s.Meta.UpdateHead(repo.ID, c.CommitID, u.ID, stats.Bytes, stats.Files, now); err != nil {
		return "", err
	}
	repo.Head = c.CommitID
	repo.Size, repo.Files = stats.Bytes, stats.Files
	return c.CommitID, nil
}

// EnsureAdmin creates the first account when the database is empty.
func EnsureAdmin(meta *db.Store, email, passwd, name string) error {
	n, err := meta.CountUsers()
	if err != nil {
		return err
	}
	if n > 0 {
		return nil
	}
	if err := auth.ValidateEmail(email); err != nil {
		return err
	}
	if err := auth.ValidatePassword(passwd); err != nil {
		return err
	}
	hash, err := auth.HashPassword(passwd)
	if err != nil {
		return err
	}
	id, err := auth.NewOID()
	if err != nil {
		return err
	}
	return meta.CreateUser(&db.User{
		ID: id, Email: strings.ToLower(email), Name: name, Passwd: hash,
		IsAdmin: true, CTime: time.Now().Unix(),
	})
}

// EnsureDir is a small helper for callers that need a directory to exist.
func EnsureDir(p string) error {
	if p == "" {
		return errors.New("empty path")
	}
	return os.MkdirAll(p, 0o755)
}
