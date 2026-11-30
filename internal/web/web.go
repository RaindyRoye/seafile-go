package web

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"io/fs"
	"net/http"
	"strconv"
	"strings"
)

//go:embed all:static
var assets embed.FS

// FS returns the embedded web UI rooted at static/.
func FS() (fs.FS, error) {
	return fs.Sub(assets, "static")
}

// Handler serves the web UI with index.html as the default document.
//
// The whole UI is one embedded HTML file. It is compressed once at startup and
// served with a representation-specific ETag, so a normal reload costs a 304
// and the first load transfers ~1/4 of the bytes.
func Handler() (http.Handler, error) {
	sub, err := FS()
	if err != nil {
		return nil, err
	}
	index, err := fs.ReadFile(sub, "index.html")
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(index)
	baseETag := `"` + hex.EncodeToString(sum[:]) + `"`
	gzETag := `"` + hex.EncodeToString(sum[:]) + `-gz"`

	var compressed bytes.Buffer
	zw, err := gzip.NewWriterLevel(&compressed, gzip.BestCompression)
	if err != nil {
		return nil, err
	}
	if _, err := zw.Write(index); err != nil {
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	gz := compressed.Bytes()

	fileServer := http.FileServer(http.FS(sub))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// API paths are never served from the UI
		if strings.HasPrefix(r.URL.Path, "/api/") {
			http.NotFound(w, r)
			return
		}
		// Known static files keep normal file-server semantics.
		if r.URL.Path != "/" {
			if _, err := fs.Stat(sub, strings.TrimPrefix(r.URL.Path, "/")); err == nil {
				w.Header().Set("Cache-Control", "public, max-age=3600")
				fileServer.ServeHTTP(w, r)
				return
			}
		}

		// / and unknown SPA routes use the embedded index with no-cache
		// revalidation (rather than no-store), so deploy updates are picked up
		// immediately but an unchanged tab does not re-download 86 KB.
		cacheable := acceptsGzip(r.Header.Get("Accept-Encoding"))
		etag := baseETag
		body := index
		if cacheable {
			etag = gzETag
			body = gz
			w.Header().Set("Content-Encoding", "gzip")
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("ETag", etag)
		w.Header().Set("Vary", "Accept-Encoding")
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		if inm := r.Header.Get("If-None-Match"); inm != "" && (strings.Contains(inm, etag) || inm == "*") {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.WriteHeader(http.StatusOK)
		if r.Method != http.MethodHead {
			_, _ = w.Write(body)
		}
	}), nil
}

func acceptsGzip(header string) bool {
	for _, part := range strings.Split(header, ",") {
		fields := strings.Split(strings.TrimSpace(part), ";")
		if !strings.EqualFold(strings.TrimSpace(fields[0]), "gzip") {
			continue
		}
		for _, p := range fields[1:] {
			p = strings.TrimSpace(strings.ToLower(p))
			if strings.HasPrefix(p, "q=") {
				q := strings.TrimSpace(strings.TrimPrefix(p, "q="))
				if q == "0" || q == "0.0" || q == "0.00" || q == "0.000" {
					return false
				}
			}
		}
		return true
	}
	return false
}
