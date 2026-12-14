// Package web embeds the dashboard so the binary is fully self-contained:
// index.html, the CSS design system, vanilla ES modules, the self-hosted
// Inter font and the favicon. There is no build step.
package web

import (
	"embed"
	"io/fs"
	"net/http"
)

//go:embed index.html manifest.webmanifest css js assets
var files embed.FS

// FS returns the dashboard files; index.html is at the root.
func FS() fs.FS { return files }

// Handler serves the dashboard files as they are (no SPA fallback; the API
// server adds that).
func Handler() http.Handler { return http.FileServer(http.FS(FS())) }
