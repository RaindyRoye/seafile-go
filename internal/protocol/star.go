package protocol

// Starred files: both the legacy /api2/starredfiles/ (used by older clients and
// the file browser toggle) and /api/v2.1/starred-items/ (used by the 9.x desktop
// client) are served from the same `starred` table.
//
// A star is a (email, repo, path) triple; folders keep a trailing slash and the
// library root is "/". The list is split into repos/folders/files, newest first,
// and stale rows (library or item gone) come back with "deleted": true.

import (
	"encoding/json"
	"errors"
	"net/http"
	"path"
	"sort"
	"strings"
	"time"

	"seafile-go/internal/core"
	"seafile-go/internal/db"
)

var (
	errBadRequest = errors.New("Library ID or path is missing.")
	errNotFound   = errors.New("Item not found.")
	errServer     = errors.New("Internal Server Error")
)

func httpStatusFor(err error) int {
	switch {
	case errors.Is(err, errBadRequest):
		return http.StatusBadRequest
	case errors.Is(err, errNotFound):
		return http.StatusNotFound
	case errors.Is(err, errServer):
		return http.StatusInternalServerError
	default:
		return http.StatusBadRequest
	}
}

func (s *Server) mountStars(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v2.1/starred-items/", s.wrapAPI2(s.handleStarsV21List))
	mux.HandleFunc("POST /api/v2.1/starred-items/", s.wrapAPI2(s.handleStarsV21Add))
	mux.HandleFunc("DELETE /api/v2.1/starred-items/", s.wrapAPI2(s.handleStarsV21Delete))

	mux.HandleFunc("GET /api2/starredfiles/", s.wrapAPI2(s.handleStarsLegacyList))
	mux.HandleFunc("POST /api2/starredfiles/", s.wrapAPI2(s.handleStarsLegacyAdd))
	mux.HandleFunc("DELETE /api2/starredfiles/", s.wrapAPI2(s.handleStarsLegacyDelete))
}

func splitStarPath(p string) []string {
	p = strings.Trim(p, "/")
	if p == "" {
		return nil
	}
	return strings.Split(p, "/")
}

// normalizeStarPath turns whatever the client sent into Seafile's canonical
// form: "/" for the root, "/dir/" for directories, "/f.txt" for files.
func normalizeStarPath(p string, isDir bool) string {
	p = "/" + strings.Trim(p, "/")
	if isDir && p != "/" {
		p += "/"
	}
	return p
}

func isoTime(t int64) string { return time.Unix(t, 0).UTC().Format(time.RFC3339) }

type starItem struct {
	Repo   *db.Repo
	Star   *db.Star
	Dir    bool
	MTime  int64
	Size   int64
	OID    string
	Exists bool
}

func (s *Server) starItems(u *db.User, stars []db.Star) []starItem {
	out := make([]starItem, 0, len(stars))
	for i := range stars {
		st := stars[i]
		it := starItem{Star: &st, Dir: st.IsDir}
		repo, err := s.Meta.RepoByID(st.RepoID, u.ID, u.IsAdmin)
		if err != nil || repo == nil {
			out = append(out, it)
			continue
		}
		it.Repo = repo
		it.MTime = repo.MTime
		if st.Path == "/" {
			it.Dir = true
			it.Exists = true
			out = append(out, it)
			continue
		}
		commit, err := core.LoadCommit(s.Obj, repo.ID, repo.Head)
		if err != nil {
			out = append(out, it)
			continue
		}
		tree := &core.Tree{St: s.Obj, RepoID: repo.ID}
		e, err := tree.Resolve(commit.RootID, splitStarPath(st.Path))
		if err != nil {
			out = append(out, it)
			continue
		}
		it.Dir = e.IsDir()
		it.MTime = e.Mtime
		it.Size = e.Size
		it.OID = e.ID
		it.Exists = true
		out = append(out, it)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].MTime > out[j].MTime })
	return out
}

func (s *Server) starJSONV21(it starItem) map[string]any {
	st := it.Star
	name := st.Path
	deleted := true
	if it.Exists {
		deleted = false
	}
	switch {
	case st.Path == "/":
		if it.Repo != nil {
			name = it.Repo.Name
		} else {
			name = ""
		}
	case it.Exists:
		name = path.Base(strings.TrimSuffix(st.Path, "/"))
	}
	enc := false
	if it.Repo != nil {
		enc = s.EncParams(it.Repo).Encrypted
	}
	repoName := ""
	if it.Repo != nil {
		repoName = it.Repo.Name
	}
	return map[string]any{
		"repo_id":        st.RepoID,
		"repo_name":      repoName,
		"repo_encrypted": enc,
		"is_dir":         it.Dir,
		"path":           st.Path,
		"obj_name":       name,
		"mtime":          isoTime(it.MTime),
		"deleted":        deleted,
		"user_email":     st.Email,
		"user_name":      st.Email,
	}
}

func (s *Server) handleStarsV21List(w http.ResponseWriter, r *http.Request, u *db.User) {
	stars, err := s.Meta.ListStars(u.Email)
	if err != nil {
		fail(w, http.StatusInternalServerError, "could not read starred items")
		return
	}
	items := s.starItems(u, stars)
	repos := []any{}
	folders := []any{}
	files := []any{}
	for _, it := range items {
		j := s.starJSONV21(it)
		switch {
		case it.Star.Path == "/":
			repos = append(repos, j)
		case it.Dir:
			folders = append(folders, j)
		default:
			files = append(files, j)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"starred_item_list": append(append(repos, folders...), files...),
	})
}

func (s *Server) starTarget(r *http.Request, u *db.User) (*db.Repo, *db.Star, bool, error) {
	var in struct {
		RepoID string `json:"repo_id"`
		Path   string `json:"path"`
	}
	r.ParseForm()
	repoID := r.Form.Get("repo_id")
	p := r.Form.Get("path")
	if p == "" {
		p = r.Form.Get("p")
	}
	if repoID == "" && r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&in)
		if repoID == "" {
			repoID = in.RepoID
		}
		if p == "" {
			p = in.Path
		}
	}
	if repoID == "" || p == "" {
		return nil, nil, false, errBadRequest
	}
	repo, err := s.Meta.RepoByID(repoID, u.ID, u.IsAdmin)
	if err != nil || repo == nil {
		return nil, nil, false, errNotFound
	}
	commit, err := core.LoadCommit(s.Obj, repo.ID, repo.Head)
	if err != nil {
		return nil, nil, false, errServer
	}
	parts := splitStarPath(p)
	if len(parts) == 0 {
		return repo, &db.Star{RepoID: repo.ID, Path: "/", IsDir: true}, true, nil
	}
	e, err := (&core.Tree{St: s.Obj, RepoID: repo.ID}).Resolve(commit.RootID, parts)
	if err != nil {
		return repo, nil, false, errNotFound
	}
	isDir := e.IsDir()
	st := &db.Star{RepoID: repo.ID, Path: normalizeStarPath(p, isDir), IsDir: isDir}
	return repo, st, isDir, nil
}

func (s *Server) handleStarsV21Add(w http.ResponseWriter, r *http.Request, u *db.User) {
	repo, st, isDir, err := s.starTarget(r, u)
	if err != nil {
		fail(w, httpStatusFor(err), err.Error())
		return
	}
	// seahub keeps a single row per path; starring twice is a no-op
	st.Email = u.Email
	st.OrgID = -1
	if err := s.Meta.AddStar(st); err != nil {
		fail(w, http.StatusInternalServerError, "could not star the item")
		return
	}
	s.Log.Info("starred", "user", u.Email, "repo", repo.ID, "path", st.Path, "dir", isDir)
	writeJSON(w, http.StatusOK, s.starJSONV21(s.starItemsOne(u, *st)))
}

// starItemsOne resolves a single star for the response body.
func (s *Server) starItemsOne(u *db.User, st db.Star) starItem {
	return s.starItems(u, []db.Star{st})[0]
}

func (s *Server) handleStarsV21Delete(w http.ResponseWriter, r *http.Request, u *db.User) {
	r.ParseForm()
	repoID := r.URL.Query().Get("repo_id")
	p := r.URL.Query().Get("path")
	if repoID == "" {
		repoID = r.Form.Get("repo_id")
	}
	if p == "" {
		p = r.Form.Get("path")
	}
	if p == "" {
		p = r.Form.Get("p")
	}
	if repoID == "" || p == "" {
		fail(w, http.StatusBadRequest, "repo_id invalid.")
		return
	}
	candidates := []string{normalizeStarPath(p, false), normalizeStarPath(p, true)}
	if strings.Trim(p, "/") == "" {
		candidates = []string{"/"}
	}
	for _, cand := range candidates {
		if err := s.Meta.DeleteStar(u.Email, repoID, cand); err == nil {
			writeJSON(w, http.StatusOK, map[string]any{"success": true})
			return
		}
	}
	fail(w, http.StatusNotFound, "Item "+p+" not found.")
}

// ---- legacy api2 (older clients, file browser toggle) ----

func starJSONLegacy(it starItem) map[string]any {
	st := it.Star
	return map[string]any{
		"org":            st.OrgID,
		"repo":           st.RepoID,
		"repo_id":        st.RepoID,
		"repo_name":      repoNameOf(it.Repo),
		"path":           st.Path,
		"icon_path":      "",
		"file_name":      path.Base(strings.TrimSuffix(st.Path, "/")),
		"mtime":          it.MTime,
		"mtime_relative": "",
		"dir":            it.Dir,
		"repo_encrypted": it.Repo != nil && it.Repo.Encrypted,
		"oid":            it.OID,
		"size":           it.Size,
		"deleted":        !it.Exists,
	}
}

func repoNameOf(r *db.Repo) string {
	if r == nil {
		return ""
	}
	return r.Name
}

func (s *Server) handleStarsLegacyList(w http.ResponseWriter, r *http.Request, u *db.User) {
	// the legacy endpoint only lists files (seahub filters is_dir=False)
	stars, err := s.Meta.ListStars(u.Email)
	if err != nil {
		fail(w, http.StatusInternalServerError, "could not read starred files")
		return
	}
	items := s.starItems(u, stars)
	out := []any{}
	for _, it := range items {
		if it.Dir || !it.Exists {
			continue
		}
		out = append(out, starJSONLegacy(it))
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleStarsLegacyAdd(w http.ResponseWriter, r *http.Request, u *db.User) {
	_, st, isDir, err := s.starTarget(r, u)
	if err != nil {
		fail(w, httpStatusFor(err), err.Error())
		return
	}
	if isDir {
		fail(w, http.StatusBadRequest, "Invalid file path.")
		return
	}
	st.Email = u.Email
	st.OrgID = -1
	if err := s.Meta.AddStar(st); err != nil {
		fail(w, http.StatusInternalServerError, "could not star the file")
		return
	}
	w.Header().Set("Location", "/api2/starredfiles/")
	writeJSON(w, http.StatusCreated, "success")
}

func (s *Server) handleStarsLegacyDelete(w http.ResponseWriter, r *http.Request, u *db.User) {
	r.ParseForm()
	repoID := r.URL.Query().Get("repo_id")
	p := r.URL.Query().Get("p")
	if p == "" {
		p = r.URL.Query().Get("path")
	}
	if repoID == "" || p == "" {
		fail(w, http.StatusBadRequest, "Library ID or path is missing.")
		return
	}
	if err := s.Meta.DeleteStar(u.Email, repoID, normalizeStarPath(p, false)); err != nil {
		fail(w, http.StatusNotFound, "File not found")
		return
	}
	writeJSON(w, http.StatusOK, "success")
}
