package web

import (
	"embed"
	"io/fs"
	"net/http"
)

//go:embed all:static
var assets embed.FS

// FS returns the embedded web UI rooted at static/.
func FS() (fs.FS, error) {
	return fs.Sub(assets, "static")
}

// Handler serves the web UI with index.html as the default document.
func Handler() (http.Handler, error) {
	sub, err := FS()
	if err != nil {
		return nil, err
	}
	fileServer := http.FileServer(http.FS(sub))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// API paths are never served from the UI
		if len(r.URL.Path) >= 5 && r.URL.Path[:5] == "/api/" {
			http.NotFound(w, r)
			return
		}
		// unknown paths fall back to the SPA
		if r.URL.Path != "/" {
			if _, err := fs.Stat(sub, r.URL.Path[1:]); err != nil {
				r = r.Clone(r.Context())
				r.URL.Path = "/"
			}
		}
		if r.URL.Path == "/" {
			w.Header().Set("Cache-Control", "no-store")
		} else {
			w.Header().Set("Cache-Control", "public, max-age=3600")
		}
		fileServer.ServeHTTP(w, r)
	}), nil
}
