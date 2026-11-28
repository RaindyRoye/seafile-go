package protocol

// SeaDoc bridge: the endpoints sdoc-server calls to load and save a document.
//
// sdoc-server authenticates with an HS256 JWT (Authorization: Token <jwt>)
// whose "file_uuid" claim names the document, not with a user API token. It
// resolves that UUID through the file_uuid_map table, then reads the bytes
// through a signed /seafhttp link and writes them back with multipart upload.
// Comments and revision history are the seahub-side features layered on top;
// only the document round trip is implemented here.

import (
	"io"
	"net/http"
	"path"
	"strconv"
	"strings"
	"time"

	"seafile-go/internal/core"
	"seafile-go/internal/db"
	"seafile-go/internal/seadoc"
	"seafile-go/internal/store"
)

func (s *Server) mountSeadoc(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v2.1/seadoc/download-link/{uuid}/", s.handleSeadocDownloadLink)
	mux.HandleFunc("GET /api/v2.1/seadoc/content/{uuid}/", s.handleSeadocContent)
	mux.HandleFunc("GET /api/v2.1/seadoc/upload-link/{uuid}/", s.handleSeadocUploadLink)
	mux.HandleFunc("POST /api/v2.1/seadoc/upload-file/{uuid}/", s.handleSeadocUploadFile)
	mux.HandleFunc("POST /api/v2.1/seadoc/editor-status-callback/{uuid}/", s.handleSeadocStatus)
	mux.HandleFunc("GET /api/v2.1/seadoc/comments/{uuid}/", s.handleSeadocCommentsEmpty)
}

// SetSeadocKey installs the shared JWT secret (SEADOC_PRIVATE_KEY on the
// sdoc-server side, JWT_PRIVATE_KEY on the Seafile side).
func (s *Server) SetSeadocKey(key string) {
	if strings.TrimSpace(key) == "" {
		s.SeadocKey = nil
		return
	}
	s.SeadocKey = []byte(key)
}

func (s *Server) seadocClaims(r *http.Request, wantUUID string) (*seadoc.Claims, bool) {
	if len(s.SeadocKey) == 0 {
		return nil, false
	}
	fields := strings.Fields(r.Header.Get("Authorization"))
	if len(fields) != 2 || !strings.EqualFold(fields[0], "Token") {
		return nil, false
	}
	c, err := seadoc.Parse(s.SeadocKey, fields[1])
	if err != nil {
		return nil, false
	}
	if seadoc.UUID36(c.FileUUID) != seadoc.UUID36(wantUUID) {
		return nil, false
	}
	return c, true
}

// seadocTarget resolves uuid -> (repo, document path) and checks the extension.
func (s *Server) seadocTarget(uuid string) (*db.FileUUID, *db.Repo, string, bool) {
	f, err := s.Meta.FileUUIDByUUID(uuid)
	if err != nil {
		// tokens sometimes carry the 32-character form
		if alt := seadoc.UUID36(uuid); alt != uuid {
			f, err = s.Meta.FileUUIDByUUID(alt)
		}
	}
	if err != nil || f == nil || f.IsDir {
		return nil, nil, "", false
	}
	if !strings.EqualFold(path.Ext(f.Filename), ".sdoc") {
		return nil, nil, "", false
	}
	repo, err := s.Meta.RepoByID(f.RepoID, "", true)
	if err != nil {
		return nil, nil, "", false
	}
	p := f.Filename
	if f.ParentPath != "/" {
		p = strings.TrimSuffix(f.ParentPath, "/") + "/" + f.Filename
	} else {
		p = "/" + f.Filename
	}
	return f, repo, p, true
}

func (s *Server) seadocDownloadLink(r *http.Request, repo *db.Repo, docPath string) (string, error) {
	owner, err := s.Meta.UserByID(repo.Owner)
	if err != nil {
		return "", err
	}
	tok, err := s.signAccess(accessClaims{Repo: repo.ID, User: owner.ID, Op: "download", Path: docPath})
	if err != nil {
		return "", err
	}
	return s.fileServerRoot(r) + "/files/" + tok + "/" + pathEscapeName(path.Base(docPath)), nil
}

func pathEscapeName(name string) string {
	return strings.ReplaceAll(strings.ReplaceAll(name, " ", "%20"), "#", "%23")
}

func (s *Server) handleSeadocDownloadLink(w http.ResponseWriter, r *http.Request) {
	uuid := r.PathValue("uuid")
	if _, ok := s.seadocClaims(r, uuid); !ok {
		fail(w, http.StatusForbidden, "Permission denied.")
		return
	}
	f, repo, docPath, ok := s.seadocTarget(uuid)
	if !ok {
		fail(w, http.StatusNotFound, "seadoc uuid "+uuid+" not found.")
		return
	}
	_ = f
	link, err := s.seadocDownloadLink(r, repo, docPath)
	if err != nil {
		fail(w, http.StatusNotFound, "seadoc file "+path.Base(docPath)+" not found.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"download_link": link})
}

// handleSeadocContent streams the document body for a valid service token.
// sdoc-server prefers download-link, but this endpoint mirrors seahub's
// /seadoc/content/ and is used by some editor versions.
func (s *Server) handleSeadocContent(w http.ResponseWriter, r *http.Request) {
	uuid := r.PathValue("uuid")
	if _, ok := s.seadocClaims(r, uuid); !ok {
		fail(w, http.StatusForbidden, "Permission denied.")
		return
	}
	_, repo, docPath, ok := s.seadocTarget(uuid)
	if !ok {
		fail(w, http.StatusNotFound, "seadoc uuid "+uuid+" not found.")
		return
	}
	unlock := s.repoLock(repo.ID)
	defer unlock()
	root, err := s.rootID(repo.ID, repo.Head)
	if err != nil {
		fail(w, http.StatusInternalServerError, "library head is broken")
		return
	}
	e, err := (&core.Tree{St: s.Obj, RepoID: repo.ID}).Resolve(root, core.SplitPath(docPath))
	if err != nil || e.IsDir() {
		fail(w, http.StatusNotFound, "seadoc file not found.")
		return
	}
	f, err := core.LoadFile(s.Obj, repo.ID, e.ID)
	if err != nil {
		fail(w, http.StatusNotFound, "file object missing")
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", itoa64(f.Size))
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	for _, bid := range f.BlockIDs {
		data, err := s.Obj.Get(store.Blocks, repo.ID, bid)
		if err != nil {
			s.Log.Error("seadoc content block", "block", bid, "err", err)
			return
		}
		if _, err := w.Write(data); err != nil {
			return
		}
	}
}

func itoa64(n int64) string { return strconv.FormatInt(n, 10) }

func (s *Server) handleSeadocUploadLink(w http.ResponseWriter, r *http.Request) {
	uuid := r.PathValue("uuid")
	if _, ok := s.seadocClaims(r, uuid); !ok {
		fail(w, http.StatusForbidden, "Permission denied.")
		return
	}
	_, repo, docPath, ok := s.seadocTarget(uuid)
	if !ok {
		fail(w, http.StatusNotFound, "seadoc uuid "+uuid+" not found.")
		return
	}
	owner, err := s.Meta.UserByID(repo.Owner)
	if err != nil {
		fail(w, http.StatusNotFound, "library owner missing")
		return
	}
	parent := "/" + strings.Trim(path.Dir(docPath), "/")
	if parent == "/." || parent == "" {
		parent = "/"
	}
	tok, err := s.signAccess(accessClaims{Repo: repo.ID, User: owner.ID, Op: "upload", Path: parent})
	if err != nil {
		fail(w, http.StatusInternalServerError, "could not sign access token")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"upload_link": s.fileServerRoot(r) + "/update-api/" + tok,
	})
}

func (s *Server) handleSeadocUploadFile(w http.ResponseWriter, r *http.Request) {
	uuid := r.PathValue("uuid")
	claims, ok := s.seadocClaims(r, uuid)
	if !ok {
		fail(w, http.StatusForbidden, "Permission denied.")
		return
	}
	if claims.Permission != "rw" {
		fail(w, http.StatusForbidden, "Permission denied.")
		return
	}
	_, repo, docPath, ok := s.seadocTarget(uuid)
	if !ok {
		fail(w, http.StatusNotFound, "seadoc uuid "+uuid+" not found.")
		return
	}

	mr, err := r.MultipartReader()
	if err != nil {
		fail(w, http.StatusBadRequest, "expected multipart/form-data")
		return
	}
	var body io.Reader
	var lastModifyUser string
	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			fail(w, http.StatusBadRequest, "malformed multipart body")
			return
		}
		switch part.FormName() {
		case "last_modify_user":
			b, _ := io.ReadAll(io.LimitReader(part, 4096))
			lastModifyUser = strings.TrimSpace(string(b))
			part.Close()
		case "file":
			body = part
		default:
			part.Close()
		}
		if body != nil {
			break
		}
	}
	if body == nil {
		fail(w, http.StatusBadRequest, "file not found.")
		return
	}

	actor, err := s.seadocActor(repo, lastModifyUser, claims.Username)
	if err != nil {
		fail(w, http.StatusInternalServerError, "unknown user")
		return
	}
	if perm, _ := s.Meta.RepoPerm(repo.ID, actor.ID, actor.IsAdmin); perm == "" {
		fail(w, http.StatusForbidden, "this library is read-only for you")
		return
	}

	unlock := s.repoLock(repo.ID)
	defer unlock()
	root, err := s.rootID(repo.ID, repo.Head)
	if err != nil {
		fail(w, http.StatusInternalServerError, "library head is broken")
		return
	}
	tree := &core.Tree{St: s.Obj, RepoID: repo.ID}
	parts := core.SplitPath(docPath)
	if len(parts) == 0 {
		fail(w, http.StatusBadRequest, "invalid document path")
		return
	}
	if _, err := tree.ResolveDir(root, parts[:len(parts)-1]); err != nil {
		fail(w, http.StatusNotFound, "destination directory does not exist")
		return
	}
	f, err := core.WriteFile(s.Obj, repo.ID, body)
	if err != nil {
		s.Log.Error("seadoc upload", "path", docPath, "err", err)
		fail(w, http.StatusInternalServerError, "could not store the document")
		return
	}
	newRoot, err := tree.Upsert(root, parts, core.Dirent{
		ID: f.ID(), Mode: core.ModeFile, Name: parts[len(parts)-1],
		Mtime: time.Now().Unix(), Size: f.Size, IsRegular: true,
	})
	if err != nil {
		fail(w, http.StatusInternalServerError, "could not update the tree")
		return
	}
	commitID, err := s.commitTree(repo, actor, newRoot, "Updated \""+path.Base(docPath)+"\" via SeaDoc.\n")
	if err != nil {
		fail(w, http.StatusInternalServerError, "could not commit")
		return
	}
	repo.Head = commitID
	s.Log.Info("seadoc save", "repo", repo.ID, "path", docPath, "user", actor.Email, "commit", commitID)
	writeJSON(w, http.StatusOK, map[string]any{"success": true})
}

func (s *Server) seadocActor(repo *db.Repo, lastModifyUser, tokenUser string) (*db.User, error) {
	for _, email := range []string{lastModifyUser, tokenUser} {
		if email == "" {
			continue
		}
		if u, err := s.Meta.UserByEmail(strings.ToLower(strings.TrimSpace(email))); err == nil && u != nil {
			return u, nil
		}
	}
	return s.Meta.UserByID(repo.Owner)
}

func (s *Server) handleSeadocStatus(w http.ResponseWriter, r *http.Request) {
	uuid := r.PathValue("uuid")
	if _, ok := s.seadocClaims(r, uuid); !ok {
		fail(w, http.StatusForbidden, "Permission denied.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"success": true})
}

func (s *Server) handleSeadocCommentsEmpty(w http.ResponseWriter, r *http.Request) {
	uuid := r.PathValue("uuid")
	if _, ok := s.seadocClaims(r, uuid); !ok {
		fail(w, http.StatusForbidden, "Permission denied.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"comments": []any{}, "comment_list": []any{}})
}
