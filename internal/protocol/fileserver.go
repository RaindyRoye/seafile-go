package protocol

// File server byte transfer: the endpoints under /seafhttp that the mobile and
// web clients use for a single file's bytes, as opposed to the object-graph
// sync protocol.
//
//   GET  /seafhttp/files/{token}/{name}    download (token signed by api2)
//   POST /seafhttp/upload-api/{token}     multipart upload
//   POST /seafhttp/update-api/{token}     multipart overwrite
//
// The official deployment encodes the repo, user and operation into an opaque
// token minted by seahub and decrypted by the C file server over RPC; we sign
// the same facts into the URL with HMAC and verify them here, so no shared
// state is needed between the REST layer and this one.

import (
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"seafile-go/internal/core"
	"seafile-go/internal/store"
)

func (s *Server) mountFileserver(mux *http.ServeMux, prefix string) {
	// one route per verb family; the token decides the operation
	mux.HandleFunc(prefix+"/files/{token}/{name}", s.handleFileDownload)
	mux.HandleFunc(prefix+"/upload-api/{token}", s.handleFileUpload)
	mux.HandleFunc(prefix+"/update-api/{token}", s.handleFileUpload)
}

func (s *Server) handleFileDownload(w http.ResponseWriter, r *http.Request) {
	tok := r.PathValue("token")
	claims, ok := s.verifyAccess(tok, "download")
	if !ok {
		fail(w, http.StatusForbidden, "invalid or expired download token")
		return
	}
	repo, err := s.Meta.RepoByID(claims.Repo, claims.User, false)
	if err != nil {
		fail(w, http.StatusForbidden, "library not accessible")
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
	e, err := tree.Resolve(root, core.SplitPath(claims.Path))
	if err != nil || e.IsDir() {
		fail(w, http.StatusNotFound, "file not found")
		return
	}
	f, err := core.LoadFile(s.Obj, repo.ID, e.ID)
	if err != nil {
		fail(w, http.StatusNotFound, "file object missing")
		return
	}

	name := r.PathValue("name")
	if name == "" {
		name = baseName(claims.Path)
	}
	// the apps save under the name in the URL, so make it explicit for browsers too
	disp := mime.FormatMediaType("attachment", map[string]string{"filename": name})
	w.Header().Set("Content-Disposition", disp)
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", fmt.Sprintf("%d", f.Size))
	w.Header().Set("ETag", `"`+e.ID+`"`)
	w.Header().Set("Accept-Ranges", "bytes")

	// video players and the document viewer seek with Range; a full body in
	// reply to a partial request makes them re-download from zero every seek
	start, end, partial := parseRange(r.Header.Get("Range"), f.Size)
	if !partial {
		// a plain GET must stream everything; end is only meaningful for ranges
		start, end = 0, f.Size-1
	}
	if partial {
		if start >= f.Size {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", f.Size))
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, f.Size))
		w.Header().Set("Content-Length", fmt.Sprintf("%d", end-start+1))
		w.WriteHeader(http.StatusPartialContent)
	} else {
		w.WriteHeader(http.StatusOK)
	}
	if r.Method == http.MethodHead {
		return
	}

	// walk the block list, emitting only the overlap with [start,end]
	pos := int64(0)
	for _, bid := range f.BlockIDs {
		data, err := s.Obj.Get(store.Blocks, repo.ID, bid)
		if err != nil {
			// headers are already out; the client sees a truncated body and retries,
			// which is the best we can do mid-stream
			s.Log.Error("download block", "block", bid, "err", err)
			return
		}
		blockEnd := pos + int64(len(data))
		if blockEnd > start && pos <= end {
			lo := int64(0)
			if start > pos {
				lo = start - pos
			}
			hi := int64(len(data))
			if end+1 < blockEnd {
				hi = end + 1 - pos
			}
			if _, err := w.Write(data[lo:hi]); err != nil {
				return
			}
		}
		pos = blockEnd
		if pos > end {
			return
		}
	}
}

// parseRange understands the single "bytes=a-b" / "bytes=a-" / "bytes=-n" forms
// that HTTP clients actually send. Multiple ranges are answered with the whole
// file, which is legal and avoids multipart/byteranges plumbing.
func parseRange(h string, size int64) (start, end int64, ok bool) {
	if h == "" || size <= 0 {
		return 0, 0, false
	}
	if !strings.HasPrefix(h, "bytes=") {
		return 0, 0, false
	}
	spec := strings.TrimPrefix(h, "bytes=")
	if strings.Contains(spec, ",") {
		return 0, 0, false
	}
	parts := strings.SplitN(spec, "-", 2)
	if len(parts) != 2 {
		return 0, 0, false
	}
	if parts[0] == "" {
		// suffix range: last n bytes
		n, err := strconv.ParseInt(parts[1], 10, 64)
		if err != nil || n <= 0 {
			return 0, 0, false
		}
		if n > size {
			n = size
		}
		return size - n, size - 1, true
	}
	a, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || a < 0 {
		return 0, 0, false
	}
	b := size - 1
	if parts[1] != "" {
		if v, err := strconv.ParseInt(parts[1], 10, 64); err == nil && v < b {
			b = v
		}
	}
	if a > b {
		return 0, 0, false
	}
	return a, b, true
}

// handleFileUpload accepts the apps' single-request multipart upload. The form
// carries parent_dir, last_modify, optional replace and the file itself; the
// response must contain the new object id under "id" (the iOS client keeps it
// as the local oid, and falls back to a random UUID if it is missing).
func (s *Server) handleFileUpload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		fail(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	tok := r.PathValue("token")
	claims, ok := s.verifyAccess(tok, "upload")
	if !ok {
		fail(w, http.StatusForbidden, "invalid or expired upload token")
		return
	}
	repo, err := s.Meta.RepoByID(claims.Repo, claims.User, false)
	if err != nil {
		fail(w, http.StatusForbidden, "library not accessible")
		return
	}
	u, err := s.Meta.UserByID(claims.User)
	if err != nil {
		fail(w, http.StatusForbidden, "unknown user")
		return
	}
	if !s.canWrite(repo, u) {
		fail(w, http.StatusForbidden, "this library is read-only for you")
		return
	}

	mr, err := r.MultipartReader()
	if err != nil {
		fail(w, http.StatusBadRequest, "expected multipart/form-data")
		return
	}

	parentDir := claims.Path
	relative := ""
	replace := false
	lastModify := int64(0)
	var body io.Reader
	var fileName string
	var bodySize int64 = -1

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
		case "parent_dir":
			b, _ := io.ReadAll(io.LimitReader(part, 4096))
			if v := strings.TrimSpace(string(b)); v != "" {
				parentDir = v
			}
			part.Close()
		case "relative_path":
			b, _ := io.ReadAll(io.LimitReader(part, 4096))
			relative = strings.TrimSpace(string(b))
			part.Close()
		case "replace":
			b, _ := io.ReadAll(io.LimitReader(part, 16))
			replace = strings.TrimSpace(string(b)) == "1"
			part.Close()
		case "last_modify":
			b, _ := io.ReadAll(io.LimitReader(part, 64))
			if t, err := time.Parse(time.RFC3339, strings.TrimSpace(string(b))); err == nil {
				lastModify = t.Unix()
			}
			part.Close()
		case "file":
			fileName = path.Base(strings.ReplaceAll(part.FileName(), "\\", "/"))
			if fileName == "" || fileName == "." || fileName == "/" {
				fileName = "unnamed"
			}
			body = part
			bodySize = -1
			if v := part.Header.Get("Content-Length"); v != "" {
				fmt.Sscan(v, &bodySize)
			}
			// the file part is the payload: leave the loop to start writing
			// immediately rather than buffering it
			goto write
		default:
			part.Close()
		}
	}

write:
	if body == nil {
		fail(w, http.StatusBadRequest, "no file in request")
		return
	}
	if lastModify == 0 {
		lastModify = time.Now().Unix()
	}

	dirParts := core.SplitPath(parentDir)
	if relative != "" {
		dirParts = append(dirParts, core.SplitPath(relative)...)
	}

	unlock := s.repoLock(repo.ID)
	defer unlock()
	root, err := s.rootID(repo.ID, repo.Head)
	if err != nil {
		fail(w, http.StatusInternalServerError, "library head is broken")
		return
	}
	tree := &core.Tree{St: s.Obj, RepoID: repo.ID}
	if _, err := tree.ResolveDir(root, dirParts); err != nil {
		fail(w, http.StatusNotFound, "destination directory does not exist")
		return
	}

	// overwrite is the default in upstream only when replace=1; the apps send
	// replace for an explicit "overwrite" and omit it for a new file
	if !replace {
		dest := append(append([]string{}, dirParts...), fileName)
		if _, err := tree.Resolve(root, dest); err == nil {
			fail(w, http.StatusConflict, "file already exists")
			return
		}
	}

	f, err := core.WriteFile(s.Obj, repo.ID, body)
	if err != nil {
		s.Log.Error("upload", "file", fileName, "err", err)
		fail(w, http.StatusInternalServerError, "could not store the file")
		return
	}
	dest := append(append([]string{}, dirParts...), fileName)
	newRoot, err := tree.Upsert(root, dest, core.Dirent{
		ID: f.ID(), Mode: core.ModeFile, Name: fileName,
		Mtime: lastModify, Size: f.Size, IsRegular: true,
	})
	if err != nil {
		fail(w, http.StatusInternalServerError, "could not update the tree")
		return
	}

	desc := fmt.Sprintf("Added or modified \"%s\".\n", fileName)
	commitID, err := s.commitTree(repo, u, newRoot, desc)
	if err != nil {
		fail(w, http.StatusInternalServerError, "could not commit")
		return
	}
	repo.Head = commitID

	writeJSON(w, http.StatusOK, map[string]any{
		"id":     f.ID(),
		"name":   fileName,
		"size":   f.Size,
		"commit": commitID,
	})
}

var _ = url.PathEscape
