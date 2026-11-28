package protocol

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"seafile-go/internal/core"
	"seafile-go/internal/db"
	"seafile-go/internal/store"
)

// maxObjectPackSize mirrors the client's MAX_OBJECT_PACK_SIZE: both sides stop
// accumulating once a pack reaches ~32 MiB.
const maxObjectPackSize = 32 << 20

// dispatch splits "/repo/{id}/{rest}" into repo id and the remaining path.
func splitSyncPath(r *http.Request) (repoID, rest string) {
	return r.PathValue("repo"), strings.TrimPrefix(r.PathValue("rest"), "/")
}

// handleSync routes the whole /repo/{id}/... surface. Methods follow what the
// official client actually sends (see daemon/http-tx-mgr.c).
func (s *Server) handleSync(w http.ResponseWriter, r *http.Request) {
	repoID, rest := splitSyncPath(r)

	// repo-wide batch lookup: /repo/head-commits-multi
	if repoID == "head-commits-multi" || repoID == "head-commits-multi/" {
		s.headCommitsMulti(w, r)
		return
	}

	switch {
	case rest == "commit/HEAD" || rest == "commit/HEAD/":
		switch r.Method {
		case http.MethodGet:
			s.getHeadCommit(w, r, repoID)
		case http.MethodPut:
			s.updateBranch(w, r, repoID)
		default:
			http.NotFound(w, r)
		}

	case strings.HasPrefix(rest, "commit/"):
		id := strings.TrimPrefix(rest, "commit/")
		switch r.Method {
		case http.MethodGet:
			s.getCommit(w, r, repoID, id)
		case http.MethodPut:
			s.putCommit(w, r, repoID, id)
		default:
			http.NotFound(w, r)
		}

	case strings.HasPrefix(rest, "block/"):
		id := strings.TrimPrefix(rest, "block/")
		switch r.Method {
		case http.MethodGet:
			s.getBlock(w, r, repoID, id)
		case http.MethodPut:
			s.putBlock(w, r, repoID, id)
		default:
			http.NotFound(w, r)
		}

	case rest == "check-fs" || rest == "check-fs/":
		s.checkObjects(w, r, repoID, store.Fs)
	case rest == "check-blocks" || rest == "check-blocks/":
		s.checkObjects(w, r, repoID, store.Blocks)
	case rest == "recv-fs" || rest == "recv-fs/":
		s.recvFS(w, r, repoID)
	case rest == "pack-fs" || rest == "pack-fs/":
		s.packFS(w, r, repoID)
	case rest == "quota-check" || rest == "quota-check/":
		s.quotaCheck(w, r, repoID)
	case rest == "fs-id-list" || rest == "fs-id-list/":
		s.getFSIDList(w, r, repoID)
	case rest == "permission-check" || rest == "permission-check/":
		s.permissionCheck(w, r, repoID)
	case rest == "jwt-token" || rest == "jwt-token/":
		s.getJWTToken(w, r, repoID)
	default:
		http.NotFound(w, r)
	}
}

// ---- commits -----------------------------------------------------------

func (s *Server) getHeadCommit(w http.ResponseWriter, r *http.Request, repoID string) {
	_, repo, ok := s.repoUser(r, repoID)
	if !ok {
		fail(w, http.StatusForbidden, "invalid token")
		return
	}
	out := map[string]any{"head_commit_id": repo.Head}
	if repo.Head == "" {
		out["head_commit_id"] = core.EmptyID
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) getCommit(w http.ResponseWriter, r *http.Request, repoID, commitID string) {
	if _, _, ok := s.repoUser(r, repoID); !ok {
		fail(w, http.StatusForbidden, "invalid token")
		return
	}
	data, err := core.GetCommitRaw(s.Obj, repoID, commitID)
	if err != nil {
		fail(w, http.StatusNotFound, "commit not found")
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Content-Length", fmt.Sprintf("%d", len(data)))
	w.WriteHeader(http.StatusOK)
	w.Write(data)
}

func (s *Server) putCommit(w http.ResponseWriter, r *http.Request, repoID, commitID string) {
	u, repo, ok := s.repoUser(r, repoID)
	if !ok {
		fail(w, http.StatusForbidden, "invalid token")
		return
	}
	if !s.canWrite(repo, u) {
		denyReadOnly(w)
		return
	}
	if !isObjectID(commitID) {
		fail(w, http.StatusBadRequest, "invalid commit id")
		return
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		fail(w, http.StatusBadRequest, "read body")
		return
	}
	c, err := core.ParseCommit(body)
	if err != nil {
		fail(w, http.StatusBadRequest, "malformed commit")
		return
	}
	if c.CommitID != commitID {
		fail(w, http.StatusBadRequest, "commit id mismatch")
		return
	}

	unlock := s.repoLock(repoID)
	defer unlock()
	if err := core.PutCommitRaw(s.Obj, repoID, commitID, body); err != nil {
		fail(w, http.StatusInternalServerError, "store commit")
		return
	}
	w.WriteHeader(http.StatusOK)
}

// updateBranch moves the library head to a client-provided commit (PUT
// commit/HEAD?head=<commit>). Seafile fast-forwards, so we only accept commits
// already stored and reachable through the object graph.
func (s *Server) updateBranch(w http.ResponseWriter, r *http.Request, repoID string) {
	u, repo, ok := s.repoUser(r, repoID)
	if !ok {
		fail(w, http.StatusForbidden, "invalid token")
		return
	}
	if !s.canWrite(repo, u) {
		denyReadOnly(w)
		return
	}
	newHead := r.URL.Query().Get("head")
	if !isObjectID(newHead) {
		fail(w, http.StatusBadRequest, "invalid head")
		return
	}

	unlock := s.repoLock(repoID)
	defer unlock()

	c, err := core.LoadCommit(s.Obj, repoID, newHead)
	if err != nil {
		fail(w, http.StatusNotFound, "commit not found")
		return
	}
	// the root tree and its objects must exist, or the library would be broken
	if _, err := core.LoadDir(s.Obj, repoID, c.RootID); err != nil {
		fail(w, http.StatusNotFound, "root fs object missing")
		return
	}

	// The client pushes a commit based on the head *it knew*. If the head moved
	// meanwhile, the official server merges base/head/remote and stores a merge
	// commit instead of letting the push overwrite somebody else's work
	// (server/http-server.c put_update_branch_cb).
	if cur := s.currentHead(repoID); cur != "" && cur != newHead && c.ParentID != cur {
		base, err := core.LoadCommit(s.Obj, repoID, c.ParentID)
		if err != nil {
			fail(w, http.StatusBadRequest, "base commit not found")
			return
		}
		headCommit, err := core.LoadCommit(s.Obj, repoID, cur)
		if err != nil {
			fail(w, http.StatusInternalServerError, "load head")
			return
		}
		mergedRoot, conflicts, err := core.MergeTrees(s.Obj, repoID,
			base.RootID, headCommit.RootID, c.RootID, c.CreatorName)
		if err != nil {
			fail(w, http.StatusInternalServerError, "merge failed")
			return
		}
		desc := "Auto merge by system"
		merged := core.NewCommit(mergedRoot, repoID, c.Creator, c.CreatorName,
			desc, time.Now().Unix(), cur, headCommit.RepoName, headCommit.RepoDesc)
		merged.SecondParentID = c.CommitID
		merged.NewMerge = true
		merged.Conflict = conflicts
		// an encrypted library keeps its header through the merge
		merged.Encrypted = headCommit.Encrypted
		merged.EncVersion = headCommit.EncVersion
		merged.Magic = headCommit.Magic
		merged.EncKey = headCommit.EncKey
		merged.Salt = headCommit.Salt
		merged.PwdHash = headCommit.PwdHash
		merged.PwdHashAlgo = headCommit.PwdHashAlgo
		merged.PwdHashParams = headCommit.PwdHashParams
		merged.CommitID = merged.ComputeID()
		if err := core.SaveCommit(s.Obj, merged); err != nil {
			fail(w, http.StatusInternalServerError, "store merge commit")
			return
		}
		s.Log.Info("merged diverged heads", "repo", repoID,
			"head", cur, "pushed", newHead, "merge", merged.CommitID, "conflict", conflicts)
		newHead = merged.CommitID
	}

	tree := &core.Tree{St: s.Obj, RepoID: repoID}
	stats, err := tree.Stats(c.RootID)
	if err != nil {
		fail(w, http.StatusInternalServerError, "stats")
		return
	}
	if err := s.Obj.Sync(); err != nil {
		fail(w, http.StatusInternalServerError, "sync")
		return
	}
	if err := s.Meta.UpdateHead(repoID, newHead, u.ID, stats.Bytes, stats.Files, time.Now().Unix()); err != nil {
		fail(w, http.StatusInternalServerError, "update head")
		return
	}
	repo.Head = newHead
	w.WriteHeader(http.StatusOK)
}

// currentHead reads the branch head straight from the database: the repo
// object handed to the request may predate a concurrent push.
func (s *Server) currentHead(repoID string) string {
	repo, err := s.Meta.RepoByID(repoID, "", true)
	if err != nil || repo == nil {
		return ""
	}
	return repo.Head
}

func (s *Server) headCommitsMulti(w http.ResponseWriter, r *http.Request) {
	// The official client sends *no* credentials here (http_tx_manager passes a
	// NULL token) and the official file server does not authenticate it either.
	// It only exposes head commit ids, so we keep parity rather than break sync.
	var ids []string
	if err := json.NewDecoder(r.Body).Decode(&ids); err != nil {
		fail(w, http.StatusBadRequest, "expected a list of repo ids")
		return
	}
	out := map[string]string{}
	for _, id := range ids {
		repo, err := s.Meta.RepoByID(id, "", true)
		if err != nil || repo == nil {
			continue
		}
		out[id] = repo.Head
	}
	writeJSON(w, http.StatusOK, out)
}

// ---- fs objects -------------------------------------------------------

func (s *Server) checkObjects(w http.ResponseWriter, r *http.Request, repoID string, kind store.Kind) {
	if _, _, ok := s.repoUser(r, repoID); !ok {
		fail(w, http.StatusForbidden, "invalid token")
		return
	}
	var ids []string
	if err := json.NewDecoder(r.Body).Decode(&ids); err != nil {
		fail(w, http.StatusBadRequest, "expected a list of object ids")
		return
	}
	missing := make([]string, 0)
	for _, id := range ids {
		if !isObjectID(id) {
			continue
		}
		has, err := s.Obj.Has(kind, repoID, id)
		if err != nil || !has {
			missing = append(missing, id)
		}
	}
	writeJSON(w, http.StatusOK, missing)
}

// recvFS receives a stream of records: 40-byte object id, uint32 big-endian
// length, then the zlib-compressed object. This is the client's upload path.
func (s *Server) recvFS(w http.ResponseWriter, r *http.Request, repoID string) {
	u, repo, ok := s.repoUser(r, repoID)
	if !ok {
		fail(w, http.StatusForbidden, "invalid token")
		return
	}
	if !s.canWrite(repo, u) {
		denyReadOnly(w)
		return
	}
	body, err := io.ReadAll(r.Body)
	if err != nil {
		fail(w, http.StatusBadRequest, "read body")
		return
	}

	unlock := s.repoLock(repoID)
	defer unlock()

	for len(body) > 0 {
		if len(body) < 44 {
			fail(w, http.StatusBadRequest, "truncated object header")
			return
		}
		id := string(body[:40])
		size := int(binary.BigEndian.Uint32(body[40:44]))
		if !isObjectID(id) {
			fail(w, http.StatusBadRequest, "invalid object id")
			return
		}
		if len(body) < 44+size {
			fail(w, http.StatusBadRequest, "truncated object body")
			return
		}
		payload := body[44 : 44+size]
		body = body[44+size:]

		if has, _ := s.Obj.Has(store.Fs, repoID, id); has {
			continue
		}
		if err := core.PutFSRaw(s.Obj, repoID, id, payload); err != nil {
			s.Log.Error("recv-fs store", "repo", repoID, "obj", id, "err", err)
			fail(w, http.StatusInternalServerError, "store object")
			return
		}
	}
	w.WriteHeader(http.StatusOK)
}

// packFS streams the requested objects back, compressed form intact.
func (s *Server) packFS(w http.ResponseWriter, r *http.Request, repoID string) {
	if _, _, ok := s.repoUser(r, repoID); !ok {
		fail(w, http.StatusForbidden, "invalid token")
		return
	}
	var ids []string
	if err := json.NewDecoder(r.Body).Decode(&ids); err != nil {
		fail(w, http.StatusBadRequest, "expected a list of object ids")
		return
	}

	var buf bytes.Buffer
	for _, id := range ids {
		if !isObjectID(id) {
			fail(w, http.StatusBadRequest, "invalid object id")
			return
		}
		data, err := core.GetFSRaw(s.Obj, repoID, id)
		if err != nil {
			fail(w, http.StatusNotFound, "fs object not found")
			return
		}
		buf.WriteString(id)
		var sizeBuf [4]byte
		binary.BigEndian.PutUint32(sizeBuf[:], uint32(len(data)))
		buf.Write(sizeBuf[:])
		buf.Write(data)
		if buf.Len() >= maxObjectPackSize {
			break
		}
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", fmt.Sprintf("%d", buf.Len()))
	w.WriteHeader(http.StatusOK)
	w.Write(buf.Bytes())
}

func (s *Server) getFSIDList(w http.ResponseWriter, r *http.Request, repoID string) {
	if _, _, ok := s.repoUser(r, repoID); !ok {
		fail(w, http.StatusForbidden, "invalid token")
		return
	}
	ids := make([]string, 0, 1024)
	err := s.Obj.Walk(store.Fs, repoID, func(id string, _ int64) error {
		ids = append(ids, id)
		return nil
	})
	if err != nil {
		fail(w, http.StatusInternalServerError, "walk")
		return
	}
	writeJSON(w, http.StatusOK, ids)
}

// ---- blocks -----------------------------------------------------------

func (s *Server) getBlock(w http.ResponseWriter, r *http.Request, repoID, blockID string) {
	if _, _, ok := s.repoUser(r, repoID); !ok {
		fail(w, http.StatusForbidden, "invalid token")
		return
	}
	if !isObjectID(blockID) {
		fail(w, http.StatusBadRequest, "invalid block id")
		return
	}
	data, err := s.Obj.Get(store.Blocks, repoID, blockID)
	if err != nil {
		fail(w, http.StatusNotFound, "block not found")
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", fmt.Sprintf("%d", len(data)))
	w.WriteHeader(http.StatusOK)
	w.Write(data)
}

// putBlock stores one block. The id is the SHA1 of the bytes, so we verify it.
func (s *Server) putBlock(w http.ResponseWriter, r *http.Request, repoID, blockID string) {
	u, repo, ok := s.repoUser(r, repoID)
	if !ok {
		fail(w, http.StatusForbidden, "invalid token")
		return
	}
	if !s.canWrite(repo, u) {
		denyReadOnly(w)
		return
	}
	if !isObjectID(blockID) {
		fail(w, http.StatusBadRequest, "invalid block id")
		return
	}
	data, err := io.ReadAll(r.Body)
	if err != nil {
		fail(w, http.StatusBadRequest, "read body")
		return
	}
	if core.FSObjectDigest(data) != blockID {
		fail(w, http.StatusBadRequest, "block id does not match its content")
		return
	}
	if err := s.Obj.Put(store.Blocks, repoID, blockID, data); err != nil {
		fail(w, http.StatusInternalServerError, "store block")
		return
	}
	w.WriteHeader(http.StatusOK)
}

// ---- misc -------------------------------------------------------------

func (s *Server) quotaCheck(w http.ResponseWriter, r *http.Request, repoID string) {
	_, repo, ok := s.repoUser(r, repoID)
	if !ok {
		fail(w, http.StatusForbidden, "invalid token")
		return
	}
	// quota 0 means unlimited, which is what a self-hosted install reports
	writeJSON(w, http.StatusOK, map[string]any{"quota": 0, "usage": repo.Size})
}

// canWrite mirrors the web layer's single gate: owner and admins always pass,
// a share only when it is read-write.
func (s *Server) canWrite(repo *db.Repo, u *db.User) bool {
	return u.IsAdmin || repo.Owner == u.ID || repo.Perm == db.PermRW
}

// denyReadOnly answers 403 for a sync write attempted on a read-only share.
// The desktop client shows "permission denied" and stops retrying, which is the
// behaviour we want; silently accepting the upload would fork the library.
func denyReadOnly(w http.ResponseWriter) {
	fail(w, http.StatusForbidden, "permission denied: read-only library")
}

func (s *Server) permissionCheck(w http.ResponseWriter, r *http.Request, repoID string) {
	_, repo, ok := s.repoUser(r, repoID)
	if !ok {
		fail(w, http.StatusForbidden, "invalid token")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"permission": repoPerm(repo)})
}

// getJWTToken mints the short-lived JWT the client uses to talk to the
// notification server. The daemon only needs it to be a valid HS256 token.
func (s *Server) getJWTToken(w http.ResponseWriter, r *http.Request, repoID string) {
	u, _, ok := s.repoUser(r, repoID)
	if !ok {
		fail(w, http.StatusForbidden, "invalid token")
		return
	}
	claims := fmt.Sprintf(`{"exp":%d,"repo_id":%q,"username":%q}`,
		time.Now().Add(300*time.Second).Unix(), repoID, u.Email)
	writeJSON(w, http.StatusOK, map[string]string{"jwt_token": signHS256(claims, s.jwtKey())})
}

func (s *Server) jwtKey() []byte {
	// the key only has to be stable within one process lifetime; the client
	// never verifies it itself
	return []byte("seafile-go-notification")
}

func signHS256(claims string, key []byte) string {
	enc := func(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }
	head := enc([]byte(`{"alg":"HS256","typ":"JWT"}`))
	body := enc([]byte(claims))
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(head + "." + body))
	return head + "." + body + "." + enc(mac.Sum(nil))
}

func isObjectID(s string) bool {
	if len(s) != 40 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') {
			continue
		}
		return false
	}
	return true
}
