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
	"path"
	"strconv"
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

	_ = s.Meta.CountLinkView(token)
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

type linkEntry struct {
	Name        string
	RelPath     string
	IsDir       bool
	Size        int64
	SizeText    string
	Preview     bool
	PreviewKind string
}

type linkView struct {
	Token        string
	Kind         string
	RepoName     string
	Path         string
	Entries      []linkEntry
	Bread        []linkCrumb
	NeedPass     bool
	Err          string
	ViewOnly     bool
	DownloadOK   bool
	Base         string
	FileName     string
	FileSize     int64
	FileSizeText string
	FileKind     string
	PreviewURL   string
	DownloadURL  string
	Description  string
}

type linkCrumb struct {
	Name string
	Href string
}

func linkSizeText(n int64) string {
	if n <= 0 {
		return "—"
	}
	units := []string{"B", "KB", "MB", "GB", "TB"}
	v := float64(n)
	i := 0
	for v >= 1024 && i < len(units)-1 {
		v /= 1024
		i++
	}
	if i == 0 {
		return fmt.Sprintf("%d B", n)
	}
	return fmt.Sprintf("%.1f %s", v, units[i])
}

func linkPreviewKind(name string) string {
	switch strings.ToLower(path.Ext(name)) {
	case ".pdf":
		return "pdf"
	case ".png", ".jpg", ".jpeg", ".gif", ".webp", ".bmp", ".avif":
		return "image"
	case ".mp4", ".m4v", ".webm", ".ogv", ".mov", ".mkv":
		return "video"
	case ".mp3", ".m4a", ".wav", ".aac", ".flac", ".ogg", ".oga", ".opus":
		return "audio"
	default:
		return ""
	}
}

var linkTmpl = template.Must(template.New("link").Parse(`<!doctype html>
<html lang="zh"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>{{.RepoName}} · Seafile 分享</title>
<style>
:root{--bg:#f4f5ff;--panel:rgba(255,255,255,.86);--line:rgba(79,70,150,.15);--text:#181a33;--muted:#757a99;
 --accent:#5b5bff;--accent2:#a855f7;--pink:#ec4899;--shadow:0 24px 70px rgba(48,38,130,.14);--radius:20px}
@media (prefers-color-scheme: dark){:root{--bg:#0b0e1d;--panel:rgba(22,26,46,.88);--line:rgba(178,176,255,.15);
 --text:#f0f1ff;--muted:#9da3c7;--accent:#8b8bff;--accent2:#c084fc;--pink:#ff7ba4;--shadow:0 30px 80px rgba(0,0,0,.38)}}
*{box-sizing:border-box}
body{margin:0;min-height:100vh;font:14px/1.65 -apple-system,BlinkMacSystemFont,"Segoe UI","PingFang SC","Microsoft YaHei",sans-serif;
 color:var(--text);background:
 radial-gradient(46% 38% at 12% 8%,rgba(91,91,255,.18),transparent 70%),
 radial-gradient(42% 38% at 88% 2%,rgba(236,72,153,.16),transparent 70%),
 radial-gradient(46% 42% at 50% 110%,rgba(34,211,238,.13),transparent 72%),var(--bg);
 background-attachment:fixed}
.wrap{max-width:1040px;margin:0 auto;padding:38px 20px 60px}
.hero{display:flex;align-items:center;gap:14px;margin:0 4px 18px}
.logo{width:46px;height:46px;border-radius:14px;display:grid;place-items:center;color:#fff;font-weight:800;
 background:linear-gradient(135deg,#5b5bff,#a855f7 55%,#ec4899);box-shadow:0 14px 34px rgba(91,91,255,.3);flex:none}
.hero h1{margin:0;font-size:clamp(20px,3vw,28px);line-height:1.2;letter-spacing:-.5px}
.hero p{margin:3px 0 0;color:var(--muted);font-size:12.5px}
.badge{display:inline-flex;align-items:center;gap:5px;margin-left:auto;font-size:11px;font-weight:700;
 color:var(--accent);border:1px solid rgba(91,91,255,.25);background:rgba(91,91,255,.08);padding:5px 9px;border-radius:999px}
.card{background:var(--panel);border:1px solid var(--line);border-radius:var(--radius);box-shadow:var(--shadow);
 overflow:hidden;backdrop-filter:blur(18px) saturate(1.25)}
.cardhead{padding:18px 20px;border-bottom:1px solid var(--line);
 background:linear-gradient(100deg,rgba(91,91,255,.10),rgba(236,72,153,.06))}
.cardhead h2{margin:0;font-size:16px;letter-spacing:-.2px}
.cardhead p{margin:4px 0 0;color:var(--muted);font-size:12px}
.path{font-family:ui-monospace,SFMono-Regular,Menlo,monospace;font-size:11.5px;color:var(--muted);
 overflow:hidden;text-overflow:ellipsis;white-space:nowrap}
.filemeta{display:flex;align-items:center;gap:10px;padding:14px 20px;border-bottom:1px solid var(--line)}
.fileicon{width:46px;height:46px;border-radius:13px;display:grid;place-items:center;font-size:22px;flex:none;
 background:linear-gradient(145deg,rgba(91,91,255,.14),rgba(236,72,153,.1));color:var(--accent)}
.filename{min-width:0;flex:1;font-weight:700;font-size:15px;overflow:hidden;text-overflow:ellipsis;white-space:nowrap}
.filesub{color:var(--muted);font-size:11.5px;margin-top:2px}
.preview{background:#0b1020;min-height:300px;display:grid;place-items:center}
.preview.pdf{padding:0;display:block}
.preview iframe{width:100%;height:min(72vh,760px);border:0;display:block;background:#fff}
.preview img{display:block;max-width:100%;max-height:min(72vh,760px);object-fit:contain;
 box-shadow:0 16px 48px rgba(0,0,0,.36);background:repeating-conic-gradient(#1b2430 0% 25%,#141b24 0% 50%) 50%/24px 24px}
.preview.image{display:block;background:transparent;min-height:0}
.preview.image img{width:100%;height:auto;max-height:80vh;box-shadow:none;background:transparent}
.preview video{display:block;width:100%;max-height:min(72vh,760px);background:#000}
.audio{width:min(580px,100%);padding:34px 28px;text-align:center;color:#e9eff7}
.audio .disc{width:82px;height:82px;margin:0 auto 16px;border-radius:50%;display:grid;place-items:center;font-size:36px;
 color:#9fc0ff;background:radial-gradient(circle,#263a61,#17243b);border:1px solid #385174}
.audio audio{width:100%;margin-top:12px}
.fallback{max-width:460px;padding:54px 24px;text-align:center;color:#dce5f0}
.fallback .big{font-size:44px;opacity:.55;margin-bottom:10px}
.fallback p{color:#aeb9ca;font-size:13px;margin:0}
.actions{display:flex;gap:10px;padding:14px 20px;flex-wrap:wrap}
.btn{display:inline-flex;align-items:center;justify-content:center;gap:7px;min-height:38px;padding:8px 16px;
 border-radius:11px;font-size:13px;font-weight:600;text-decoration:none;border:1px solid var(--line);color:var(--text);background:rgba(255,255,255,.55)}
.btn:hover{border-color:rgba(91,91,255,.35);color:var(--accent);text-decoration:none}
.btn.primary{border:0;color:#fff;background:linear-gradient(135deg,#5b5bff,#a855f7 55%,#ec4899);
 box-shadow:0 10px 26px rgba(105,76,255,.26)}
.btn.primary:hover{color:#fff;filter:brightness(1.05)}
.list{padding:0}
.row{display:flex;align-items:center;gap:10px;padding:12px 20px;border-bottom:1px solid var(--line);
 transition:background .15s}
.row:last-child{border-bottom:0}
.row:hover{background:linear-gradient(90deg,rgba(91,91,255,.08),rgba(236,72,153,.04))}
.rowmain{display:flex;align-items:center;gap:12px;min-width:0;flex:1;color:var(--text);text-decoration:none}
.rowmain:hover{text-decoration:none;color:var(--text)}
.row .ic{width:34px;height:34px;border-radius:10px;display:grid;place-items:center;flex:none;font-size:16px;
 background:rgba(91,91,255,.09);color:var(--accent)}
.row .nm{min-width:0;flex:1}
.row .nm b{display:block;font-size:13.5px;overflow:hidden;text-overflow:ellipsis;white-space:nowrap}
.row .nm small{display:block;color:var(--muted);font-size:10.5px;overflow:hidden;text-overflow:ellipsis;white-space:nowrap}
.row .sz{color:var(--muted);font-size:11.5px;white-space:nowrap}
.row .dl{color:var(--muted);font-size:11px;border:1px solid var(--line);border-radius:7px;padding:4px 8px;white-space:nowrap;text-decoration:none}
.row .dl:hover{color:var(--accent);border-color:rgba(91,91,255,.35);text-decoration:none}
.crumbs{display:flex;align-items:center;gap:5px;padding:12px 20px;border-bottom:1px solid var(--line);flex-wrap:wrap;font-size:12px}
.crumbs a{color:var(--muted);text-decoration:none}.crumbs a:hover{color:var(--accent)}
.crumbs .cur{color:var(--text);font-weight:600}
.empty{padding:54px 20px;text-align:center;color:var(--muted)}
.pass{padding:34px 24px;max-width:420px;margin:0 auto}
.pass h2{margin:0 0 4px;font-size:19px}
.pass p{margin:0 0 20px;color:var(--muted);font-size:12.5px}
.pass form{display:flex;gap:9px}
.pass input{flex:1;min-width:0;height:42px;padding:9px 12px;border:1px solid var(--line);border-radius:11px;
 font:inherit;background:rgba(255,255,255,.72);color:var(--text)}
.pass input:focus{outline:none;border-color:var(--accent);box-shadow:0 0 0 4px rgba(91,91,255,.12)}
.err{color:#e5484d;font-size:12.5px;margin-top:10px}
.foot{text-align:center;color:var(--muted);font-size:10.5px;margin-top:16px;letter-spacing:.03em}
@media (max-width:640px){.wrap{padding:22px 12px 40px}.hero{align-items:flex-start}.badge{margin-left:0}
 .hero{flex-wrap:wrap}.hero h1{font-size:21px}.row .nm small{display:none}.actions .btn{flex:1}.card{border-radius:16px}}
@media (prefers-color-scheme: dark){.btn{background:rgba(255,255,255,.05)}.pass input{background:rgba(255,255,255,.07)}
 .preview{background:#050914}}
</style></head><body><div class="wrap">
<div class="hero"><div class="logo">S</div><div><h1>{{.RepoName}}</h1>
<p>{{if eq .Kind "f"}}文件分享{{else}}目录分享{{end}}{{if .Description}} · {{.Description}}{{end}}</p></div>
<span class="badge">{{if .ViewOnly}}仅预览{{else}}可预览 · 可下载{{end}}</span></div>
<div class="card">
{{if .NeedPass}}
 <div class="pass"><h2>需要访问密码</h2><p>这个分享链接受密码保护，输入后即可查看。</p>
 <form method="post"><input type="password" name="password" placeholder="输入链接密码" autofocus required><button class="btn primary" type="submit">打开</button></form>
 {{if .Err}}<div class="err">{{.Err}}</div>{{end}}</div>
{{else if eq .Kind "f"}}
 <div class="filemeta"><div class="fileicon">{{if eq .FileKind "pdf"}}▤{{else if eq .FileKind "image"}}▧{{else if eq .FileKind "video"}}▶{{else if eq .FileKind "audio"}}♪{{else}}▩{{end}}</div>
  <div class="filename">{{.FileName}}<div class="filesub">{{.FileSizeText}} · <span class="path">{{.Path}}</span></div></div></div>
 {{if eq .FileKind "pdf"}}<div class="preview pdf"><iframe src="{{.PreviewURL}}" title="{{.FileName}}"></iframe></div>
 {{else if eq .FileKind "image"}}<div class="preview image"><img src="{{.PreviewURL}}" alt="{{.FileName}}"></div>
 {{else if eq .FileKind "video"}}<div class="preview"><video controls preload="metadata" src="{{.PreviewURL}}"></video></div>
 {{else if eq .FileKind "audio"}}<div class="preview"><div class="audio"><div class="disc">♪</div><div>{{.FileName}}</div><audio controls preload="metadata" src="{{.PreviewURL}}"></audio></div></div>
 {{else}}<div class="preview"><div class="fallback"><div class="big">▩</div><p>这个文件类型不支持网页预览，{{if .DownloadOK}}可以下载后打开。{{else}}该链接只允许预览。{{end}}</p></div></div>{{end}}
 <div class="actions">{{if .DownloadOK}}<a class="btn primary" href="{{.DownloadURL}}">下载文件</a>{{else}}<span class="btn">仅预览，不提供下载</span>{{end}}</div>
{{else}}
 <div class="crumbs">{{range .Bread}}<a href="?p={{.Href}}">{{.Name}}</a><span>/</span>{{end}}<span class="cur">{{if .Path}}{{.Path}}{{else}}根目录{{end}}</span></div>
 <div class="list">
 {{range .Entries}}<div class="row">
   <a class="rowmain" href="{{if .IsDir}}?p={{.RelPath}}{{else if .Preview}}/s/{{$.Token}}/preview?p={{.RelPath}}{{else}}/s/{{$.Token}}/raw?p={{.RelPath}}{{end}}">
   <span class="ic">{{if .IsDir}}▰{{else if eq .PreviewKind "pdf"}}▤{{else if eq .PreviewKind "image"}}▧{{else if eq .PreviewKind "video"}}▶{{else if eq .PreviewKind "audio"}}♪{{else}}▩{{end}}</span>
   <span class="nm"><b>{{.Name}}</b><small>{{if .IsDir}}文件夹{{else if .Preview}}点击在线预览{{else}}点击下载{{end}}</small></span>
   <span class="sz">{{if .IsDir}}—{{else}}{{.SizeText}}{{end}}</span>
   </a>
   {{if and (not .IsDir) $.DownloadOK}}<a class="dl" href="/s/{{$.Token}}/raw?p={{.RelPath}}">下载</a>{{end}}
 </div>{{else}}<div class="empty">这个目录还是空的</div>{{end}}
 </div>
{{end}}
</div>
<div class="foot">由 Seafile Go 分享 · 链接访问受所有者控制</div>
</div></body></html>`))

func (s *Server) renderLink(w http.ResponseWriter, l *db.Link, repo *db.Repo, entries []core.Dirent,
	rel, errMsg string, needPass bool) {
	v := linkView{
		Token: l.Token, Kind: l.Kind, RepoName: repo.Name, Path: strings.Trim(rel, "/"),
		NeedPass: needPass, Err: errMsg, ViewOnly: l.Permission == db.PermViewOnly,
		DownloadOK: l.Permission != db.PermViewOnly, Description: l.Description,
	}
	if l.Kind == "f" {
		v.Path = l.Path
		v.FileName = path.Base(l.Path)
		v.FileSize = 0
		v.FileKind = linkPreviewKind(v.FileName)
		v.PreviewURL = "/s/" + l.Token + "/preview"
		v.DownloadURL = "/s/" + l.Token + "/raw"
		if e, _, err := s.linkResolveFile(repo, l.Path); err == nil {
			v.FileSize = e.Size
		}
		v.FileSizeText = linkSizeText(v.FileSize)
	} else if entries != nil {
		v.Bread = []linkCrumb{{Name: repo.Name, Href: ""}}
		if v.Path == "" {
			if strings.Trim(l.Path, "/") == "" {
				v.Path = "根目录"
			} else {
				v.Path = path.Base(strings.TrimSuffix(l.Path, "/"))
			}
		}
		var acc []string
		for _, seg := range core.SplitPath(rel) {
			acc = append(acc, seg)
			v.Bread = append(v.Bread, linkCrumb{Name: seg, Href: strings.Join(acc, "/")})
		}
		for _, e := range entries {
			relPath := strings.Trim(strings.TrimSuffix(rel, "/")+"/"+e.Name, "/")
			v.Entries = append(v.Entries, linkEntry{
				Name: e.Name, RelPath: relPath, IsDir: e.IsDir(), Size: e.Size,
				SizeText: linkSizeText(e.Size), Preview: !e.IsDir() && linkPreviewKind(e.Name) != "",
				PreviewKind: linkPreviewKind(e.Name),
			})
		}
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_ = linkTmpl.Execute(w, v)
}

// linkResolveFile resolves a path inside a public link's library.
func (s *Server) linkResolveFile(repo *db.Repo, p string) (*core.Dirent, *core.File, error) {
	parts := core.SplitPath(p)
	root, err := s.rootID(repo.ID, repo.Head)
	if err != nil {
		return nil, nil, err
	}
	tree := &core.Tree{St: s.Obj, RepoID: repo.ID}
	e, err := tree.Resolve(root, parts)
	if err != nil || e.IsDir() {
		return nil, nil, fmt.Errorf("file not found")
	}
	f, err := core.LoadFile(s.Obj, repo.ID, e.ID)
	if err != nil {
		return nil, nil, err
	}
	return &e, f, nil
}

// handleLinkRaw streams a file as a download.
func (s *Server) handleLinkRaw(w http.ResponseWriter, r *http.Request) {
	s.serveLinkFile(w, r, false)
}

// handleLinkPreview serves the same bytes inline and supports Range, so a
// public PDF, image, video or audio file can be viewed without downloading.
// view_only links are allowed here; they still cannot use /raw.
func (s *Server) handleLinkPreview(w http.ResponseWriter, r *http.Request) {
	s.serveLinkFile(w, r, true)
}

func (s *Server) serveLinkFile(w http.ResponseWriter, r *http.Request, inline bool) {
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
	if !inline && l.Permission == db.PermViewOnly {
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
	e, f, err := s.linkResolveFile(repo, p)
	if err != nil {
		http.Error(w, "文件不存在", http.StatusNotFound)
		return
	}
	name := path.Base(p)
	contentType := "application/octet-stream"
	if inline {
		contentType = inlineMime(name)
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Accept-Ranges", "bytes")
	w.Header().Set("ETag", `"`+e.ID+`"`)
	w.Header().Set("Last-Modified", time.Unix(e.Mtime, 0).UTC().Format(http.TimeFormat))
	if inline {
		w.Header().Set("Content-Disposition", contentDispositionKind("inline", name))
	} else {
		w.Header().Set("Content-Disposition", contentDisposition(name))
	}

	start, length := int64(0), int64(-1)
	if rng := r.Header.Get("Range"); rng != "" {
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
	if _, err := core.ReadRange(s.Obj, repo.ID, f, start, length, w); err != nil {
		s.Log.Error("link stream", "err", err)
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
