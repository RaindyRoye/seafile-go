package protocol

// Mobile / web file access layer: the endpoints that the Seafile iOS and
// Android apps use to browse, upload, download and edit files. Unlike the
// sync protocol (which moves whole object graphs), these are per-file REST
// calls, and the byte transfer itself happens on the file server under
// /seafhttp/files/... and /seafhttp/upload-api/...
//
// The request shapes below were taken from the open-source iOS client
// (haiwen/seafile-ios, Pod/Classes/SeafDir.m, SeafFileOperationManager.m,
// SeafUploadOperation.m, SeafDownloadOperation.m) and cross-checked against
// seahub/api2/endpoints/{dir,file}.py. The apps are the source of truth.

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"net/http"

	"seafile-go/internal/core"
	"seafile-go/internal/db"
	"seafile-go/internal/store"
)

// ---- per-file access tokens ----------------------------------------------
//
// The official code hands the client an opaque URL from seahub and lets the C
// file server decrypt it via an RPC call. We own both ends, so a stateless
// HMAC token is enough: repo, user, operation, path and an expiry are signed
// into the URL. The apps only carry the string, never parse it.

var (
	secretOnce sync.Once
	secretKey  []byte
	secretErr  error
)

func (s *Server) accessSecret() ([]byte, error) {
	secretOnce.Do(func() {
		path := filepath.Join(s.Obj.Root(), "access.secret")
		if b, err := os.ReadFile(path); err == nil && len(b) >= 16 {
			secretKey = b
			return
		}
		b := make([]byte, 32)
		if _, err := rand.Read(b); err != nil {
			secretErr = err
			return
		}
		if err := os.WriteFile(path, b, 0o600); err != nil {
			secretErr = err
			return
		}
		secretKey = b
	})
	return secretKey, secretErr
}

type accessClaims struct {
	Repo  string `json:"r"`
	User  string `json:"u"`
	Op    string `json:"o"`
	Path  string `json:"p"`
	Exp   int64  `json:"e"`
	Nonce string `json:"n"`
}

// signAccess builds "v1.<payload>.<sig>", URL-safe so it fits one path segment.
func (s *Server) signAccess(c accessClaims) (string, error) {
	key, err := s.accessSecret()
	if err != nil {
		return "", err
	}
	c.Nonce = hex.EncodeToString(randomBytes(6))
	c.Exp = time.Now().Add(2 * time.Hour).Unix()
	raw, err := json.Marshal(c)
	if err != nil {
		return "", err
	}
	payload := base64.RawURLEncoding.EncodeToString(raw)
	mac := hmac.New(sha1.New, key)
	mac.Write([]byte(payload))
	return "v1." + payload + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil)), nil
}

func (s *Server) verifyAccess(tok, wantOp string) (*accessClaims, bool) {
	key, err := s.accessSecret()
	if err != nil {
		return nil, false
	}
	parts := strings.Split(tok, ".")
	if len(parts) != 3 || parts[0] != "v1" {
		return nil, false
	}
	mac := hmac.New(sha1.New, key)
	mac.Write([]byte(parts[1]))
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || !hmac.Equal(sig, mac.Sum(nil)) {
		return nil, false
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, false
	}
	var c accessClaims
	if err := json.Unmarshal(raw, &c); err != nil {
		return nil, false
	}
	if c.Exp < time.Now().Unix() {
		return nil, false
	}
	if wantOp != "" && c.Op != wantOp {
		return nil, false
	}
	return &c, true
}

func randomBytes(n int) []byte {
	b := make([]byte, n)
	rand.Read(b)
	return b
}

// ---- mounting ------------------------------------------------------------

func (s *Server) mountAPIFiles(mux *http.ServeMux) {
	// both verbs must be listed explicitly: a method-agnostic pattern is less
	// specific in method than "GET /api2/repos/" and the mux rejects the pair
	mux.HandleFunc("GET /api2/repos/{repo}/dir/", s.handleDirList)
	mux.HandleFunc("POST /api2/repos/{repo}/dir/", s.handleDirOperate)
	mux.HandleFunc("GET /api2/repos/{repo}/file/", s.handleFileGet)
	mux.HandleFunc("POST /api2/repos/{repo}/file/", s.handleFileOperate)
	mux.HandleFunc("GET /api2/repos/{repo}/file/detail/", s.handleFileDetail)
	mux.HandleFunc("POST /api2/repos/{repo}/fileops/delete/", s.handleFileOpsDelete)
	mux.HandleFunc("GET /api2/repos/{repo}/upload-link/", s.handleLink("upload"))
	mux.HandleFunc("GET /api2/repos/{repo}/update-link/", s.handleLink("update"))
	mux.HandleFunc("GET /api2/repos/{repo}/thumbnail/", s.handleThumbnail)

	// /api/v2.1 carries the same file semantics as /api2 for the endpoints the
	// desktop client and the React file browser still call through that prefix.
	mux.HandleFunc("GET /api/v2.1/repos/{repo}/dir/", s.handleDirList)
	mux.HandleFunc("POST /api/v2.1/repos/{repo}/dir/", s.handleDirOperate)
	mux.HandleFunc("GET /api/v2.1/repos/{repo}/file/", s.handleFileGet)
	mux.HandleFunc("POST /api/v2.1/repos/{repo}/file/", s.handleFileOperate)
	mux.HandleFunc("GET /api/v2.1/repos/{repo}/file/detail/", s.handleFileDetail)
	mux.HandleFunc("POST /api/v2.1/repos/{repo}/fileops/delete/", s.handleFileOpsDelete)
	mux.HandleFunc("GET /api/v2.1/repos/{repo}/upload-link/", s.handleLink("upload"))
	mux.HandleFunc("GET /api/v2.1/repos/{repo}/update-link/", s.handleLink("update"))
	mux.HandleFunc("GET /api/v2.1/repos/{repo}/thumbnail/", s.handleThumbnail)
}

// ---- JSON shaping --------------------------------------------------------

// listDirJSON renders one directory the way api v2.1 does: the apps read
// type/name/id/size/mtime/permission and rebuild their local tree from it.
func (s *Server) listDirJSON(repoID, rootID, p, userPerm string) (map[string]any, error) {
	tree := &core.Tree{St: s.Obj, RepoID: repoID}
	dirID, err := tree.ResolveDir(rootID, core.SplitPath(p))
	if err != nil {
		return nil, err
	}
	d, err := core.LoadDir(s.Obj, repoID, dirID)
	if err != nil {
		return nil, err
	}
	if userPerm == "" {
		userPerm = db.PermRW
	}
	parentDir := "/" + strings.Trim(p, "/")
	if parentDir == "/" {
		parentDir = "/"
	}
	entries := make([]map[string]any, 0, len(d.Entries))
	for _, e := range d.Entries {
		m := map[string]any{
			"name":       e.Name,
			"id":         e.ID,
			"mtime":      e.Mtime,
			"permission": userPerm,
			"parent_dir": parentDir,
			"starred":    false,
		}
		if e.IsDir() {
			m["type"] = "dir"
			m["size"] = 0
		} else {
			m["type"] = "file"
			m["size"] = e.Size
		}
		entries = append(entries, m)
	}
	return map[string]any{
		"dirents":     entries,
		"dirent_list": entries,
		"repo_id":     repoID,
		"dir_id":      dirID,
		"user_perm":   userPerm,
		"perm":        userPerm,
		"encrypted":   false,
		"dir_perm":    userPerm,
		"mtime":       dirMtime(d),
		"type":        "dir",
		"path":        p,
		"parent_dir":  parentDir,
		"name":        baseName(p),
	}, nil
}

func dirMtime(d *core.Dir) int64 {
	var newest int64
	for _, e := range d.Entries {
		if e.Mtime > newest {
			newest = e.Mtime
		}
	}
	return newest
}

func baseName(p string) string {
	p = strings.TrimSuffix(p, "/")
	if p == "" || p == "/" {
		return "/"
	}
	if i := strings.LastIndex(p, "/"); i >= 0 {
		return p[i+1:]
	}
	return p
}

// ---- dir listing / operations -------------------------------------------

func (s *Server) handleDirList(w http.ResponseWriter, r *http.Request) {
	u, repo, ok := s.repoUser(r, r.PathValue("repo"))
	if !ok {
		return
	}
	p := r.URL.Query().Get("p")
	unlock := s.repoLock(repo.ID)
	defer unlock()
	root, err := s.rootID(repo.ID, repo.Head)
	if err != nil {
		fail(w, http.StatusInternalServerError, "library head is broken")
		return
	}
	out, err := s.listDirJSON(repo.ID, root, p, repoPerm(repo))
	if err != nil {
		fail(w, http.StatusNotFound, "directory not found")
		return
	}
	// the app refreshes ownership from account info, but the listing carries it
	// too in upstream; keep the field for parity
	out["owner"] = repo.Owner
	out["owner_name"] = u.Name
	writeJSON(w, http.StatusOK, out)
}

// handleDirOperate covers mkdir / rename / delete, which the apps send to the
// same path with an "operation" form field. When reloaddir=true they expect the
// parent listing back, not a bare "success".
func (s *Server) handleDirOperate(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		fail(w, http.StatusBadRequest, "malformed form body")
		return
	}
	u, repo, ok := s.repoUser(r, r.PathValue("repo"))
	if !ok {
		return
	}
	if !s.canWrite(repo, u) {
		fail(w, http.StatusForbidden, "this library is read-only for you")
		return
	}
	p := r.URL.Query().Get("p")
	op := r.FormValue("operation")
	if op == "" {
		op = r.FormValue("op")
	}

	unlock := s.repoLock(repo.ID)
	defer unlock()
	root, err := s.rootID(repo.ID, repo.Head)
	if err != nil {
		fail(w, http.StatusInternalServerError, "library head is broken")
		return
	}
	tree := &core.Tree{St: s.Obj, RepoID: repo.ID}

	var newRoot string
	var desc string
	switch op {
	case "mkdir":
		parts := core.SplitPath(p)
		if len(parts) == 0 {
			fail(w, http.StatusBadRequest, "cannot create the root directory")
			return
		}
		newRoot, _, err = tree.Mkdir(root, parts, time.Now().Unix())
		if err != nil {
			fail(w, http.StatusInternalServerError, "could not create directory")
			return
		}
		desc = "Created directory " + baseName(p)
	case "rename":
		newname := r.FormValue("newname")
		if newname == "" || strings.Contains(newname, "/") {
			fail(w, http.StatusBadRequest, "newname must be a plain name")
			return
		}
		parts := core.SplitPath(p)
		if len(parts) == 0 {
			fail(w, http.StatusBadRequest, "cannot rename the root directory")
			return
		}
		to := append(append([]string{}, parts[:len(parts)-1]...), newname)
		newRoot, err = tree.Rename(root, parts, to)
		if err != nil {
			fail(w, http.StatusNotFound, "directory not found")
			return
		}
		desc = fmt.Sprintf("Renamed %q to %q.", parts[len(parts)-1], newname)
	case "delete":
		parts := core.SplitPath(p)
		if len(parts) == 0 {
			fail(w, http.StatusBadRequest, "cannot delete the root directory")
			return
		}
		s.recordTrash(repo, u, parts)
		newRoot, err = tree.Remove(root, parts)
		if err != nil {
			fail(w, http.StatusNotFound, "directory not found")
			return
		}
		desc = fmt.Sprintf("Removed directory %q.", parts[len(parts)-1])
	default:
		fail(w, http.StatusBadRequest, "unknown operation")
		return
	}

	commitID, err := s.commitTree(repo, u, newRoot, desc)
	if err != nil {
		fail(w, http.StatusInternalServerError, "could not commit")
		return
	}
	repo.Head = commitID

	// SeaDoc UUIDs follow the file through renames and die with deletes
	switch op {
	case "delete":
		gone := absPath(p)
		s.Meta.DeleteFileUUID(repo.ID, gone, false)
		s.Meta.DeleteFileUUID(repo.ID, gone, true)
	case "rename":
		parts := core.SplitPath(p)
		if len(parts) > 0 {
			to := append(append([]string{}, parts[:len(parts)-1]...), baseName(r.FormValue("newname")))
			oldPath := absPath(p)
			s.Meta.MoveFileUUID(repo.ID, oldPath, "/"+strings.Join(to, "/"), false)
			s.Meta.MoveFileUUID(repo.ID, oldPath, "/"+strings.Join(to, "/"), true)
		}
	}

	if r.URL.Query().Get("reloaddir") == "true" {
		parent := p
		if op == "mkdir" {
			// the caller wants the directory it just created, or its parent
			parent = pathDir(p)
		}
		root, _ = s.rootID(repo.ID, repo.Head)
		if out, err := s.listDirJSON(repo.ID, root, parent, repoPerm(repo)); err == nil {
			writeJSON(w, http.StatusOK, out)
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true})
}

func pathDir(p string) string {
	p = strings.TrimSuffix(p, "/")
	if i := strings.LastIndex(p, "/"); i > 0 {
		return p[:i]
	}
	return "/"
}

// handleFileGet answers with a *bare JSON string* holding the download URL, plus
// an "oid" header. The iOS client reads JSON as an NSString and uses the oid
// header for its cache key — returning a metadata object here breaks downloads.
func (s *Server) handleFileGet(w http.ResponseWriter, r *http.Request) {
	u, repo, ok := s.repoUser(r, r.PathValue("repo"))
	if !ok {
		return
	}
	p := r.URL.Query().Get("p")
	unlock := s.repoLock(repo.ID)
	defer unlock()
	root, err := s.rootID(repo.ID, repo.Head)
	if err != nil {
		fail(w, http.StatusInternalServerError, "library head is broken")
		return
	}
	tree := &core.Tree{St: s.Obj, RepoID: repo.ID}
	e, err := tree.Resolve(root, core.SplitPath(p))
	if err != nil || e.IsDir() {
		fail(w, http.StatusNotFound, "file not found")
		return
	}
	tok, err := s.signAccess(accessClaims{Repo: repo.ID, User: u.ID, Op: "download", Path: absPath(p)})
	if err != nil {
		fail(w, http.StatusInternalServerError, "could not sign access token")
		return
	}
	w.Header().Set("oid", e.ID)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	writeJSON(w, http.StatusOK, s.fileServerRoot(r)+"/files/"+tok+"/"+url.PathEscape(baseName(p)))
}

// handleFileOperate covers create / rename / move / delete on a single entry.
func (s *Server) handleFileOperate(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		fail(w, http.StatusBadRequest, "malformed form body")
		return
	}
	u, repo, ok := s.repoUser(r, r.PathValue("repo"))
	if !ok {
		return
	}
	if !s.canWrite(repo, u) {
		fail(w, http.StatusForbidden, "this library is read-only for you")
		return
	}
	p := r.URL.Query().Get("p")
	op := r.FormValue("operation")
	if op == "" {
		op = r.FormValue("op")
	}

	unlock := s.repoLock(repo.ID)
	defer unlock()
	root, err := s.rootID(repo.ID, repo.Head)
	if err != nil {
		fail(w, http.StatusInternalServerError, "library head is broken")
		return
	}
	tree := &core.Tree{St: s.Obj, RepoID: repo.ID}
	parts := core.SplitPath(p)
	if len(parts) == 0 {
		fail(w, http.StatusBadRequest, "operation needs a file path")
		return
	}

	var newRoot, desc string
	switch op {
	case "create":
		newRoot, err = tree.Upsert(root, parts, core.Dirent{
			Mode: core.ModeFile, Name: parts[len(parts)-1], Mtime: time.Now().Unix(),
		})
		if err == nil {
			// an empty file still needs an object with block_ids and size
			f := &core.File{Version: 1}
			if serr := core.SaveFileObject(s.Obj, repo.ID, f); serr == nil {
				newRoot, err = tree.Upsert(newRoot, parts, core.Dirent{
					ID: f.ID(), Mode: core.ModeFile, Name: parts[len(parts)-1],
					Mtime: time.Now().Unix(), Size: 0,
				})
			}
		}
		if err != nil {
			fail(w, http.StatusInternalServerError, "could not create file")
			return
		}
		desc = fmt.Sprintf("Created %q.", parts[len(parts)-1])
	case "rename":
		newname := r.FormValue("newname")
		if newname == "" || strings.Contains(newname, "/") {
			fail(w, http.StatusBadRequest, "newname must be a plain name")
			return
		}
		to := append(append([]string{}, parts[:len(parts)-1]...), newname)
		newRoot, err = tree.Rename(root, parts, to)
		if err != nil {
			fail(w, http.StatusNotFound, "file not found")
			return
		}
		desc = fmt.Sprintf("Renamed %q to %q.", parts[len(parts)-1], newname)
	case "move":
		dstDir := core.SplitPath(r.FormValue("dst_dir"))
		to := append(append([]string{}, dstDir...), parts[len(parts)-1])
		newRoot, err = tree.Rename(root, parts, to)
		if err != nil {
			fail(w, http.StatusBadRequest, "could not move the file")
			return
		}
		desc = fmt.Sprintf("Moved %q to %q.", parts[len(parts)-1], pathDir(r.FormValue("dst_dir")))
	case "delete":
		s.recordTrash(repo, u, parts)
		newRoot, err = tree.Remove(root, parts)
		if err != nil {
			fail(w, http.StatusNotFound, "file not found")
			return
		}
		desc = fmt.Sprintf("Removed %q.", parts[len(parts)-1])
	default:
		fail(w, http.StatusBadRequest, "unknown operation")
		return
	}

	commitID, err := s.commitTree(repo, u, newRoot, desc)
	if err != nil {
		fail(w, http.StatusInternalServerError, "could not commit")
		return
	}
	repo.Head = commitID

	// SeaDoc UUIDs follow the file through renames and die with deletes
	switch op {
	case "delete":
		gone := absPath(p)
		s.Meta.DeleteFileUUID(repo.ID, gone, false)
		s.Meta.DeleteFileUUID(repo.ID, gone, true)
	case "rename":
		parts := core.SplitPath(p)
		if len(parts) > 0 {
			to := append(append([]string{}, parts[:len(parts)-1]...), baseName(r.FormValue("newname")))
			oldPath := absPath(p)
			s.Meta.MoveFileUUID(repo.ID, oldPath, "/"+strings.Join(to, "/"), false)
			s.Meta.MoveFileUUID(repo.ID, oldPath, "/"+strings.Join(to, "/"), true)
		}
	}

	if r.URL.Query().Get("reloaddir") == "true" {
		if root, err := s.rootID(repo.ID, repo.Head); err == nil {
			if out, err := s.listDirJSON(repo.ID, root, pathDir(p), repoPerm(repo)); err == nil {
				writeJSON(w, http.StatusOK, out)
				return
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true})
}

// handleFileDetail backs the apps' file preview sheet.
func (s *Server) handleFileDetail(w http.ResponseWriter, r *http.Request) {
	_, repo, ok := s.repoUser(r, r.PathValue("repo"))
	if !ok {
		return
	}
	p := r.URL.Query().Get("p")
	unlock := s.repoLock(repo.ID)
	defer unlock()
	root, err := s.rootID(repo.ID, repo.Head)
	if err != nil {
		fail(w, http.StatusInternalServerError, "library head is broken")
		return
	}
	tree := &core.Tree{St: s.Obj, RepoID: repo.ID}
	e, err := tree.Resolve(root, core.SplitPath(p))
	if err != nil {
		fail(w, http.StatusNotFound, "file not found")
		return
	}
	entry := map[string]any{
		"id":         e.ID,
		"name":       baseName(p),
		"size":       e.Size,
		"mtime":      e.Mtime,
		"type":       "file",
		"parent_dir": pathDir(p),
		"permission": "rw",
	}
	if e.IsDir() {
		entry["type"] = "dir"
		entry["size"] = 0
	}
	writeJSON(w, http.StatusOK, map[string]any{"repo_id": repo.ID, "file": entry})
}

// handleFileOpsDelete takes the apps' multi-select delete: one form field with
// names joined by ':' (upstream's own separator), then returns the listing.
func (s *Server) handleFileOpsDelete(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		fail(w, http.StatusBadRequest, "malformed form body")
		return
	}
	u, repo, ok := s.repoUser(r, r.PathValue("repo"))
	if !ok {
		return
	}
	if !s.canWrite(repo, u) {
		fail(w, http.StatusForbidden, "this library is read-only for you")
		return
	}
	dir := r.URL.Query().Get("p")
	raw := r.FormValue("file_names")
	if raw == "" {
		fail(w, http.StatusBadRequest, "file_names is required")
		return
	}
	names := strings.Split(raw, ":")

	unlock := s.repoLock(repo.ID)
	defer unlock()
	root, err := s.rootID(repo.ID, repo.Head)
	if err != nil {
		fail(w, http.StatusInternalServerError, "library head is broken")
		return
	}
	tree := &core.Tree{St: s.Obj, RepoID: repo.ID}
	dirParts := core.SplitPath(dir)
	for _, n := range names {
		if n == "" || strings.Contains(n, "/") {
			fail(w, http.StatusBadRequest, "bad file name")
			return
		}
		s.recordTrash(repo, u, append(append([]string{}, dirParts...), n))
		root, err = tree.Remove(root, append(append([]string{}, dirParts...), n))
		if err != nil {
			fail(w, http.StatusNotFound, "could not delete "+n)
			return
		}
	}
	desc := fmt.Sprintf("Removed %q.", names[0])
	if len(names) > 1 {
		desc = fmt.Sprintf("Removed %d items (%s and others).", len(names), names[0])
	}
	commitID, err := s.commitTree(repo, u, root, desc)
	if err != nil {
		fail(w, http.StatusInternalServerError, "could not commit")
		return
	}
	repo.Head = commitID

	if root, err := s.rootID(repo.ID, repo.Head); err == nil {
		if out, err := s.listDirJSON(repo.ID, root, dir, repoPerm(repo)); err == nil {
			writeJSON(w, http.StatusOK, out)
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true})
}

// handleLink returns the file-server URL that the app should POST bytes to.
// Upstream answers with a bare JSON string, and the client appends "?ret-json=true".
func (s *Server) handleLink(kind string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		u, repo, ok := s.repoUser(r, r.PathValue("repo"))
		if !ok {
			return
		}
		if !s.canWrite(repo, u) {
			fail(w, http.StatusForbidden, "this library is read-only for you")
			return
		}
		p := r.URL.Query().Get("p")
		if p == "" {
			p = "/"
		}
		path := absPath(p)
		if kind == "upload" {
			// the path here is the target directory
			tok, err := s.signAccess(accessClaims{Repo: repo.ID, User: u.ID, Op: "upload", Path: path})
			if err != nil {
				fail(w, http.StatusInternalServerError, "could not sign access token")
				return
			}
			writeJSON(w, http.StatusOK, s.fileServerRoot(r)+"/upload-api/"+tok)
			return
		}
		// update-link: same endpoint, the app uses it to replace an existing file
		tok, err := s.signAccess(accessClaims{Repo: repo.ID, User: u.ID, Op: "upload", Path: path})
		if err != nil {
			fail(w, http.StatusInternalServerError, "could not sign access token")
			return
		}
		writeJSON(w, http.StatusOK, s.fileServerRoot(r)+"/update-api/"+tok)
	}
}

// handleThumbnail serves the raw image. Upstream resizes; the apps only need a
// valid image (or a 404 to fall back to an icon), so pass the original through
// when it is a supported image type and reasonably small.
func (s *Server) handleThumbnail(w http.ResponseWriter, r *http.Request) {
	_, repo, ok := s.repoUser(r, r.PathValue("repo"))
	if !ok {
		return
	}
	p := r.URL.Query().Get("p")
	unlock := s.repoLock(repo.ID)
	defer unlock()
	root, err := s.rootID(repo.ID, repo.Head)
	if err != nil {
		fail(w, http.StatusInternalServerError, "library head is broken")
		return
	}
	tree := &core.Tree{St: s.Obj, RepoID: repo.ID}
	e, err := tree.Resolve(root, core.SplitPath(p))
	if err != nil || e.IsDir() || e.Size > 8<<20 {
		http.Error(w, "no thumbnail", http.StatusNotFound)
		return
	}
	switch strings.ToLower(filepath.Ext(e.Name)) {
	case ".png":
		w.Header().Set("Content-Type", "image/png")
	case ".jpg", ".jpeg":
		w.Header().Set("Content-Type", "image/jpeg")
	case ".gif":
		w.Header().Set("Content-Type", "image/gif")
	case ".webp":
		w.Header().Set("Content-Type", "image/webp")
	default:
		http.Error(w, "no thumbnail", http.StatusNotFound)
		return
	}
	f, err := core.LoadFile(s.Obj, repo.ID, e.ID)
	if err != nil {
		http.Error(w, "no thumbnail", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Length", fmt.Sprintf("%d", f.Size))
	for _, bid := range f.BlockIDs {
		data, err := s.Obj.Get(store.Blocks, repo.ID, bid)
		if err != nil {
			http.Error(w, "no thumbnail", http.StatusNotFound)
			return
		}
		if _, err := w.Write(data); err != nil {
			return
		}
	}
}

func (s *Server) fileServerRoot(r *http.Request) string {
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	if v := r.Header.Get("X-Forwarded-Proto"); v != "" {
		scheme = v
	}
	host := r.Host
	if v := r.Header.Get("X-Forwarded-Host"); v != "" {
		host = v
	}
	return scheme + "://" + host + "/seafhttp"
}

// commitTree persists a new commit on top of the library head and updates the
// cached size/file counters. Callers hold the repo lock.
func (s *Server) commitTree(repo *db.Repo, u *db.User, rootID, desc string) (string, error) {
	tree := &core.Tree{St: s.Obj, RepoID: repo.ID}
	stats, err := tree.Stats(rootID)
	if err != nil {
		return "", err
	}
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

// absPath normalises an api path to the canonical "/a/b" form used in tokens.
func absPath(p string) string {
	parts := core.SplitPath(p)
	if len(parts) == 0 {
		return "/"
	}
	return "/" + strings.Join(parts, "/")
}

var _ = io.EOF
