package server

// Editor entry point: mint a WOPI access token and build the iframe URL from
// the editor's own discovery document. The document id is the same UUID SeaDoc
// uses, so a file keeps one identity whichever editor opens it.

import (
	"encoding/xml"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"seafile-go/internal/core"
	"seafile-go/internal/db"
)

type wopiDiscovery struct {
	XMLName xml.Name `xml:"discovery"`
	Actions []struct {
		Name   string `xml:"name,attr"`
		URLSrc string `xml:"urlsrc,attr"`
	} `xml:"netzone>action"`
}

var (
	discoveryMu    sync.Mutex
	discoveryCache string
	discoveryAt    time.Time
)

func (s *Server) wopiEditorURL(wopiSrc, token string) string {
	base := s.wopiURL
	if s.wopiDiscoveryURL != "" {
		base = s.wopiDiscoveryURL
	}
	if base == "" {
		return ""
	}
	discoveryMu.Lock()
	defer discoveryMu.Unlock()
	if time.Since(discoveryAt) > 10*time.Minute {
		if u, err := fetchWopiURISrc(base, "edit"); err == nil {
			discoveryCache, discoveryAt = u, time.Now()
		}
	}
	tpl := discoveryCache
	if tpl == "" {
		// older CODE builds; a fresh deployment normally answers discovery
		tpl = base + "/browser/dist/cool.html?WOPISrc=<WOPISrc>"
	}
	tpl = strings.ReplaceAll(tpl, "&amp;", "&")
	u := strings.ReplaceAll(tpl, "<WOPISrc>", url.QueryEscape(wopiSrc))
	if strings.Contains(u, "access_token=") {
		return u
	}
	sep := "&"
	if !strings.Contains(u, "?") {
		sep = "?"
	}
	return u + sep + "access_token=" + url.QueryEscape(token)
}

func fetchWopiURISrc(base, action string) (string, error) {
	client := &http.Client{Timeout: 6 * time.Second}
	resp, err := client.Get(strings.TrimRight(base, "/") + "/hosting/discovery")
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", io.ErrUnexpectedEOF
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", err
	}
	var d wopiDiscovery
	if err := xml.Unmarshal(body, &d); err != nil {
		return "", err
	}
	for _, a := range d.Actions {
		if strings.EqualFold(a.Name, action) && a.URLSrc != "" {
			return a.URLSrc, nil
		}
	}
	return "", io.ErrUnexpectedEOF
}

func (s *Server) handleWopiToken(w http.ResponseWriter, r *http.Request, u *db.User) {
	repo, err := s.Meta.RepoByID(r.PathValue("id"), u.ID, u.IsAdmin)
	if err != nil {
		fail(w, http.StatusNotFound, "library not found")
		return
	}
	if s.wopiURL == "" {
		fail(w, http.StatusServiceUnavailable, "wopi editor is not configured (start with --wopi-url)")
		return
	}
	p := r.URL.Query().Get("path")
	parts := core.SplitPath(p)
	if len(parts) == 0 {
		fail(w, http.StatusBadRequest, "path is required")
		return
	}
	unlock := s.repoLock(repo.ID)
	defer unlock()
	root, err := s.rootID(repo.ID, repo.Head)
	if err != nil {
		fail(w, http.StatusInternalServerError, "library head is broken")
		return
	}
	e, err := (&core.Tree{St: s.Obj, RepoID: repo.ID}).Resolve(root, parts)
	if err != nil || e.IsDir() {
		fail(w, http.StatusNotFound, "file not found")
		return
	}
	parent := "/"
	if len(parts) > 1 {
		parent = "/" + strings.Join(parts[:len(parts)-1], "/")
	}
	f, err := s.Meta.EnsureFileUUID(repo.ID, parent, parts[len(parts)-1], false)
	if err != nil {
		fail(w, http.StatusInternalServerError, "could not allocate a document id")
		return
	}
	perm, _ := s.Meta.RepoPerm(repo.ID, u.ID, u.IsAdmin)
	if repo.Encrypted {
		perm = "r"
	}
	if perm == "" {
		fail(w, http.StatusForbidden, "no access to this library")
		return
	}
	token, err := s.Sync.SignWopiToken(f.UUID, repo.ID, u.ID, perm, 8*time.Hour)
	if err != nil {
		fail(w, http.StatusInternalServerError, "could not sign the editor token")
		return
	}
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
	origin := scheme + "://" + host
	if s.publicURL != "" {
		origin = s.publicURL
	}
	wopiSrc := origin + "/wopi/files/" + f.UUID
	editor := s.wopiEditorURL(wopiSrc, token)
	writeJSON(w, http.StatusOK, map[string]any{
		"file_id":      f.UUID,
		"filename":     f.Filename,
		"permission":   perm,
		"access_token": token,
		"wopi_src":     wopiSrc,
		"editor_url":   editor,
	})
}
