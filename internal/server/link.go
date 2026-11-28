package server

// Public share links: /f/<token> for a file, /d/<token> for a directory.
// The page is deliberately self-contained (no login, no JS framework): it is
// what an outsider sees when someone pastes a link into a chat.

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"html/template"
	"net/http"
	"strings"
	"time"

	"seafile-go/internal/auth"
	"seafile-go/internal/core"
	"seafile-go/internal/db"
)

// linkCookie is the "this visitor typed the password" marker. Its value is an
// HMAC of the token with a per-process secret, so it cannot be forged and it
// stops working after a restart.
func (s *Server) linkCookie(token string) string {
	if len(s.linkSecret) == 0 {
		s.linkSecret = make([]byte, 32)
		rand.Read(s.linkSecret)
	}
	m := hmac.New(sha256.New, s.linkSecret)
	m.Write([]byte(token))
	return hex.EncodeToString(m.Sum(nil))
}

func (s *Server) linkAuthorised(r *http.Request, l *db.Link) bool {
	if l.Passwd == "" {
		return true
	}
	c, err := r.Cookie("sfl_" + l.Token)
	return err == nil && hmac.Equal([]byte(c.Value), []byte(s.linkCookie(l.Token)))
}

func (s *Server) linkRoute(w http.ResponseWriter, r *http.Request) {
	token := r.PathValue("token")
	l, err := s.Meta.LinkByToken(token)
	if err != nil {
		http.Error(w, "链接不存在或已被删除", http.StatusNotFound)
		return
	}
	if l.Expired() {
		http.Error(w, "链接已过期", http.StatusGone)
		return
	}
	repo, err := s.Meta.RepoByID(l.RepoID, "", true)
	if err != nil {
		http.Error(w, "库不存在", http.StatusNotFound)
		return
	}
	if repo.Encrypted {
		http.Error(w, "该库是加密库，公开链接无法解密；请下载后用客户端打开", http.StatusConflict)
		return
	}

	// keep /f and /d pointing at the right kind of link
	if l.Kind == "d" && !strings.HasPrefix(r.URL.Path, "/d/") {
		http.Redirect(w, r, "/d/"+l.Token+"/", http.StatusFound)
		return
	}
	if l.Kind == "f" && !strings.HasPrefix(r.URL.Path, "/f/") {
		http.Redirect(w, r, "/f/"+l.Token+"/", http.StatusFound)
		return
	}

	if !s.linkAuthorised(r, l) {
		if r.Method == http.MethodPost {
			r.ParseForm()
			if auth.VerifyDjangoPassword(l.Passwd, r.Form.Get("password")) {
				http.SetCookie(w, &http.Cookie{
					Name: "sfl_" + l.Token, Value: s.linkCookie(l.Token),
					Path: "/", HttpOnly: true, SameSite: http.SameSiteLaxMode,
					Expires: time.Now().Add(12 * time.Hour),
				})
				http.Redirect(w, r, r.URL.Path, http.StatusFound)
				return
			}
			s.renderLink(w, l, repo, nil, "", "密码不正确", true)
			return
		}
		s.renderLink(w, l, repo, nil, "", "", true)
		return
	}

	rel := r.URL.Query().Get("p")
	if l.Kind == "f" {
		s.renderLink(w, l, repo, nil, rel, "", false)
		return
	}
	entries, cur, err := s.linkEntries(repo, l, rel)
	if err != nil {
		http.Error(w, "目录不存在", http.StatusNotFound)
		return
	}
	_ = cur
	s.renderLink(w, l, repo, entries, rel, "", false)
}

// linkEntries resolves the link's base path plus the visitor's sub path.
func (s *Server) linkEntries(repo *db.Repo, l *db.Link, rel string) ([]core.Dirent, string, error) {
	if strings.Contains(rel, "..") {
		return nil, "", fmt.Errorf("path escapes the link")
	}
	parts := append(core.SplitPath(l.Path), core.SplitPath(rel)...)
	root, err := s.rootID(repo.ID, repo.Head)
	if err != nil {
		return nil, "", err
	}
	tree := &core.Tree{St: s.Obj, RepoID: repo.ID}
	dirID, err := tree.ResolveDir(root, parts)
	if err != nil {
		return nil, "", err
	}
	d, err := core.LoadDir(s.Obj, repo.ID, dirID)
	if err != nil {
		return nil, "", err
	}
	ents := append([]core.Dirent(nil), d.Entries...)
	return ents, strings.Join(parts, "/"), nil
}

type linkView struct {
	Token    string
	Kind     string
	RepoName string
	Path     string
	Entries  []core.Dirent
	Bread    []linkCrumb
	NeedPass bool
	Err      string
	ViewOnly bool
	Base     string // link base path, for breadcrumb root
	Size     int64
}

type linkCrumb struct {
	Name string
	Href string
}

var linkTmpl = template.Must(template.New("link").Parse(`<!doctype html>
<html lang="zh"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>{{.RepoName}} · 分享链接</title>
<style>
 body{margin:0;font:15px/1.6 -apple-system,BlinkMacSystemFont,"Segoe UI",Roboto,"Helvetica Neue",Arial,sans-serif;background:#f6f7f9;color:#222}
 .wrap{max-width:880px;margin:0 auto;padding:24px}
 .card{background:#fff;border:1px solid #e5e7eb;border-radius:12px;overflow:hidden}
 .head{padding:18px 20px;border-bottom:1px solid #eee}
 .head h1{margin:0;font-size:18px}
 .head p{margin:4px 0 0;color:#666;font-size:13px}
 table{width:100%;border-collapse:collapse}
 td{padding:11px 20px;border-bottom:1px solid #f1f2f4}
 td:last-child{color:#888;white-space:nowrap;text-align:right}
 a{color:#155bd4;text-decoration:none}
 a:hover{text-decoration:underline}
 .muted{color:#888}
 form{padding:20px;display:flex;gap:10px}
 input[type=password]{flex:1;padding:9px 12px;border:1px solid #d5d8dd;border-radius:8px;font-size:14px}
 button{padding:9px 18px;border:0;border-radius:8px;background:#155bd4;color:#fff;font-size:14px;cursor:pointer}
 .err{padding:0 20px 12px;color:#c0392b;font-size:13px}
</style></head><body><div class="wrap"><div class="card">
 <div class="head"><h1>{{.RepoName}}</h1>
   <p>{{if eq .Kind "f"}}文件{{else}}目录{{end}}分享{{if .Path}} · {{.Path}}{{end}}</p></div>
 {{if .NeedPass}}
  <form method="post"><input type="password" name="password" placeholder="输入链接密码" autofocus><button>打开</button></form>
  {{if .Err}}<div class="err">{{.Err}}</div>{{end}}
 {{else if eq .Kind "f"}}
  <table><tr><td><a href="/s/{{.Token}}/raw">⬇ 下载文件</a></td><td></td></tr></table>
 {{else}}
  <table>
  {{range .Bread}}<tr><td colspan="2" class="muted"><a href="?p={{.Href}}">{{.Name}}</a></td></tr>{{end}}
  {{range .Entries}}
   <tr><td>{{if .IsDir}}<a href="?p={{$.Path}}{{if $.Path}}/{{end}}{{.Name}}">📁 {{.Name}}</a>{{else if $.ViewOnly}}{{.Name}}{{else}}<a href="/s/{{$.Token}}/raw?p={{$.Path}}{{if $.Path}}/{{end}}{{.Name}}">📄 {{.Name}}</a>{{end}}</td>
       <td>{{if .IsDir}}目录{{else}}{{.Size}}{{end}}</td></tr>
  {{else}}<tr><td colspan="2" class="muted">空目录</td></tr>{{end}}
  </table>
 {{end}}
</div></div></body></html>`))

func (s *Server) renderLink(w http.ResponseWriter, l *db.Link, repo *db.Repo, entries []core.Dirent,
	rel, errMsg string, needPass bool) {
	v := linkView{
		Token: l.Token, Kind: l.Kind, RepoName: repo.Name, Path: rel, Entries: entries,
		NeedPass: needPass, Err: errMsg, ViewOnly: l.Permission == db.PermViewOnly,
	}
	if l.Kind == "d" && entries != nil {
		v.Bread = []linkCrumb{{Name: "↩ 根目录 " + repo.Name + l.Path, Href: ""}}
		var acc []string
		for _, seg := range core.SplitPath(rel) {
			acc = append(acc, seg)
			v.Bread = append(v.Bread, linkCrumb{Name: seg, Href: strings.Join(acc, "/")})
		}
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	linkTmpl.Execute(w, v)
}

// handleLinkRaw streams a file from a link.
func (s *Server) handleLinkRaw(w http.ResponseWriter, r *http.Request) {
	token := r.PathValue("token")
	l, err := s.Meta.LinkByToken(token)
	if err != nil {
		http.Error(w, "链接不存在或已被删除", http.StatusNotFound)
		return
	}
	if l.Expired() {
		http.Error(w, "链接已过期", http.StatusGone)
		return
	}
	if !s.linkAuthorised(r, l) {
		http.Error(w, "需要链接密码", http.StatusForbidden)
		return
	}
	if l.Permission == db.PermViewOnly {
		http.Error(w, "该链接只允许预览，不提供下载", http.StatusForbidden)
		return
	}
	repo, err := s.Meta.RepoByID(l.RepoID, "", true)
	if err != nil {
		http.Error(w, "库不存在", http.StatusNotFound)
		return
	}
	if repo.Encrypted {
		http.Error(w, "加密库的公开链接无法解密", http.StatusConflict)
		return
	}

	p := ""
	switch l.Kind {
	case "f":
		p = l.Path
	default:
		p = strings.TrimSuffix(l.Path, "/") + "/" + r.URL.Query().Get("p")
	}
	if strings.Contains(p, "..") {
		http.Error(w, "非法路径", http.StatusBadRequest)
		return
	}
	parts := core.SplitPath(p)
	if len(parts) == 0 {
		http.Error(w, "缺少文件路径", http.StatusBadRequest)
		return
	}
	root, err := s.rootID(repo.ID, repo.Head)
	if err != nil {
		http.Error(w, "库读取失败", http.StatusInternalServerError)
		return
	}
	tree := &core.Tree{St: s.Obj, RepoID: repo.ID}
	e, err := tree.Resolve(root, parts)
	if err != nil || e.IsDir() {
		http.Error(w, "文件不存在", http.StatusNotFound)
		return
	}
	f, err := core.LoadFile(s.Obj, repo.ID, e.ID)
	if err != nil {
		http.Error(w, "文件读取失败", http.StatusInternalServerError)
		return
	}

	s.Meta.CountLinkView(token)

	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", contentDisposition(parts[len(parts)-1]))
	w.Header().Set("Content-Length", fmt.Sprintf("%d", f.Size))
	w.WriteHeader(http.StatusOK)
	if _, err := core.ReadRange(s.Obj, repo.ID, f, 0, -1, w); err != nil {
		s.Log.Error("link download", "err", err)
	}
}

// ---- management API ---------------------------------------------------

func (s *Server) handleCreateLink(w http.ResponseWriter, r *http.Request, u *db.User) {
	repo, err := s.Meta.RepoByID(r.PathValue("id"), u.ID, u.IsAdmin)
	if err != nil {
		fail(w, http.StatusNotFound, "library not found")
		return
	}
	if !s.canManage(repo, u) {
		fail(w, http.StatusForbidden, "this library is read-only for you")
		return
	}
	var req struct {
		Path        string `json:"path"`
		Kind        string `json:"kind"`
		Permission  string `json:"permission"`
		Password    string `json:"password"`
		Description string `json:"description"`
		ExpireDays  int    `json:"expire_days"`
	}
	if err := readJSON(r, &req); err != nil {
		fail(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if strings.Contains(req.Path, "..") {
		fail(w, http.StatusBadRequest, "path must stay inside the library")
		return
	}
	parts := core.SplitPath(req.Path)
	root, err := s.rootID(repo.ID, repo.Head)
	if err != nil {
		fail(w, http.StatusInternalServerError, "library head is broken")
		return
	}
	tree := &core.Tree{St: s.Obj, RepoID: repo.ID}
	if len(parts) > 0 {
		e, err := tree.Resolve(root, parts)
		if err != nil {
			fail(w, http.StatusNotFound, "no such file or directory")
			return
		}
		req.Kind = "f"
		if e.IsDir() {
			req.Kind = "d"
		}
	} else {
		req.Kind = "d"
	}
	perm := db.PermViewDownload
	if req.Permission == db.PermViewOnly {
		perm = db.PermViewOnly
	}

	b := make([]byte, 20)
	rand.Read(b)
	id, err := auth.NewToken()
	if err != nil {
		fail(w, http.StatusInternalServerError, "could not allocate a link id")
		return
	}
	l := &db.Link{
		ID: id, Token: hex.EncodeToString(b),
		RepoID: repo.ID, Path: "/" + strings.Trim(strings.Join(parts, "/"), "/"),
		Kind: req.Kind, Creator: u.ID, Permission: perm,
		CTime: time.Now().Unix(), Description: req.Description,
	}
	if l.Path == "/" {
		l.Path = ""
	}
	if req.Password != "" {
		l.Passwd = auth.HashDjangoPassword(req.Password)
	}
	if req.ExpireDays > 0 {
		l.ExpireAt = time.Now().Add(time.Duration(req.ExpireDays) * 24 * time.Hour).Unix()
	}
	if err := s.Meta.CreateLink(l); err != nil {
		fail(w, http.StatusInternalServerError, "could not create the link")
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"link": l, "url": linkURL(l), "has_password": l.Passwd != "",
	})
}

func linkURL(l *db.Link) string {
	if l.Kind == "f" {
		return "/f/" + l.Token
	}
	return "/d/" + l.Token
}

func (s *Server) handleListLinks(w http.ResponseWriter, r *http.Request, u *db.User) {
	repo, err := s.Meta.RepoByID(r.PathValue("id"), u.ID, u.IsAdmin)
	if err != nil {
		fail(w, http.StatusNotFound, "library not found")
		return
	}
	if !s.canManage(repo, u) {
		fail(w, http.StatusForbidden, "this library is read-only for you")
		return
	}
	links, err := s.Meta.ListLinks(repo.ID)
	if err != nil {
		fail(w, http.StatusInternalServerError, "could not list links")
		return
	}
	for _, l := range links {
		l.Creator = "" // do not leak account ids in a public-ish listing
	}
	writeJSON(w, http.StatusOK, map[string]any{"links": links})
}

func (s *Server) handleDeleteLink(w http.ResponseWriter, r *http.Request, u *db.User) {
	repo, err := s.Meta.RepoByID(r.PathValue("id"), u.ID, u.IsAdmin)
	if err != nil {
		fail(w, http.StatusNotFound, "library not found")
		return
	}
	if !s.canManage(repo, u) {
		fail(w, http.StatusForbidden, "this library is read-only for you")
		return
	}
	token := r.PathValue("token")
	l, err := s.Meta.LinkByToken(token)
	if err != nil || l.RepoID != repo.ID {
		fail(w, http.StatusNotFound, "link not found")
		return
	}
	if err := s.Meta.DeleteLink(token); err != nil {
		fail(w, http.StatusInternalServerError, "could not delete the link")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// canManage is the write gate for the REST layer: the owner, admins and
// read-write shares may manage links.
func (s *Server) canManage(repo *db.Repo, u *db.User) bool {
	return u.IsAdmin || repo.Owner == u.ID || repo.Perm == db.PermRW
}
