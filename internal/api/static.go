package api

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"net/http"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"
)

// spa serves the embedded single-page dashboard.
//
//   - Existing files are served as they are, each with a strong ETag (a
//     content hash), so revalidation costs a 304 rather than the body:
//     HTML, JS and CSS with "no-cache" (always revalidate, so a new binary
//     is picked up on reload), fonts and images with a one-day cache.
//   - Any other path without a file extension (/metrics/revenue,
//     /incidents/INC-0042) is a client-side route and gets index.html, so
//     deep links and reloads work with the History API.
//   - Paths with an extension that do not exist are 404s, so a missing
//     asset is not answered with HTML.
type spa struct {
	fsys  fs.FS
	etags sync.Map // name|size|modtime -> quoted ETag
}

func newSPA(fsys fs.FS) *spa {
	return &spa{fsys: fsys}
}

// file reads name and its ETag. Hashes are cached by size and modification
// time: embedded files never change, and -web-dir edits change modtime.
func (s *spa) file(name string) ([]byte, string, time.Time, error) {
	b, err := fs.ReadFile(s.fsys, name)
	if err != nil {
		return nil, "", time.Time{}, err
	}
	var mod time.Time
	if fi, err := fs.Stat(s.fsys, name); err == nil {
		mod = fi.ModTime()
	}
	key := name + "|" + mod.String() + "|" + strconv.Itoa(len(b))
	if tag, ok := s.etags.Load(key); ok {
		return b, tag.(string), mod, nil
	}
	sum := sha256.Sum256(b)
	tag := `"` + hex.EncodeToString(sum[:12]) + `"`
	s.etags.Store(key, tag)
	return b, tag, mod, nil
}

// serve writes a file with its ETag; http.ServeContent answers
// If-None-Match with 304 and handles HEAD and ranges.
func (s *spa) serve(w http.ResponseWriter, r *http.Request, name string) bool {
	b, tag, mod, err := s.file(name)
	if err != nil {
		return false
	}
	w.Header().Set("ETag", tag)
	http.ServeContent(w, r, name, mod, bytes.NewReader(b))
	return true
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
		if !s.serve(w, r, name) {
			writeError(w, r, http.StatusNotFound, "not found")
		}
		return
	}
	if path.Ext(name) == "" {
		s.serveIndex(w, r)
		return
	}
	writeError(w, r, http.StatusNotFound, "not found")
}

func (s *spa) serveIndex(w http.ResponseWriter, r *http.Request) {
	// Read per request (about 10 kB, from memory when embedded) so a
	// -web-dir checkout picks up edits without a restart.
	securityHeaders(w.Header())
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Cache-Control", "no-cache")
	if !s.serve(w, r, "index.html") {
		h.Del("Content-Type")
		writeError(w, r, http.StatusNotFound, "dashboard not embedded")
	}
}

// wantsHTML reports whether a request is a browser navigation. /metrics
// serves the dashboard's Metrics page to browsers and the Prometheus text
// format to everything else: scrapers never ask for text/html.
func wantsHTML(r *http.Request) bool {
	return strings.Contains(r.Header.Get("Accept"), "text/html") && r.URL.Query().Get("format") != "prometheus"
}
