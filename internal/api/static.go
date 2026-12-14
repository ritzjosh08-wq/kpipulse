package api

import (
	"io/fs"
	"net/http"
	"path"
	"strings"
	"time"
)

// spa serves the embedded single-page dashboard.
//
//   - Existing files are served as they are: HTML, JS and CSS with
//     "no-cache" so a new binary is picked up on reload; fonts and images
//     with a one-day cache.
//   - Any other path without a file extension (/metrics/revenue,
//     /incidents/INC-0042) is a client-side route and gets index.html, so
//     deep links and reloads work with the History API.
//   - Paths with an extension that do not exist are 404s, so a missing
//     asset is not answered with HTML.
type spa struct {
	files http.Handler
	fsys  fs.FS
	index []byte
}

func newSPA(fsys fs.FS) *spa {
	index, _ := fs.ReadFile(fsys, "index.html")
	return &spa{files: http.FileServer(http.FS(fsys)), fsys: fsys, index: index}
}

// securityHeaders are set on every dashboard response. The CSP allows only
// same-origin scripts, styles, fonts and connections; inline style
// attributes are allowed because charts size bars with them.
func securityHeaders(h http.Header) {
	h.Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; font-src 'self'; connect-src 'self'; manifest-src 'self'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "same-origin")
	h.Set("X-Frame-Options", "DENY")
}

func (s *spa) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		writeError(w, r, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	securityHeaders(w.Header())
	name := strings.TrimPrefix(path.Clean("/"+r.URL.Path), "/")
	if name == "" || name == "index.html" {
		s.serveIndex(w, r)
		return
	}
	if fi, err := fs.Stat(s.fsys, name); err == nil && !fi.IsDir() {
		switch path.Ext(name) {
		case ".woff2", ".svg", ".png", ".jpg", ".ico":
			w.Header().Set("Cache-Control", "public, max-age=86400")
		default:
			w.Header().Set("Cache-Control", "no-cache")
		}
		if path.Ext(name) == ".webmanifest" {
			w.Header().Set("Content-Type", "application/manifest+json")
		}
		s.files.ServeHTTP(w, r)
		return
	}
	if path.Ext(name) == "" {
		s.serveIndex(w, r)
		return
	}
	writeError(w, r, http.StatusNotFound, "not found")
}

func (s *spa) serveIndex(w http.ResponseWriter, r *http.Request) {
	if s.index == nil {
		writeError(w, r, http.StatusNotFound, "dashboard not embedded")
		return
	}
	securityHeaders(w.Header())
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-cache")
	h.Set("Last-Modified", startTime.UTC().Format(http.TimeFormat))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		w.Write(s.index)
	}
}

var startTime = time.Now()

// wantsHTML reports whether a request is a browser navigation. /metrics
// serves the dashboard's Metrics page to browsers and the Prometheus text
// format to everything else: scrapers never ask for text/html.
func wantsHTML(r *http.Request) bool {
	return strings.Contains(r.Header.Get("Accept"), "text/html") && r.URL.Query().Get("format") != "prometheus"
}
