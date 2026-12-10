// Package web embeds the dashboard so the binary is fully self-contained.
package web

import (
	"embed"
	"io/fs"
	"net/http"
)

//go:embed static
var files embed.FS

// FS returns the dashboard files rooted at the static directory.
func FS() fs.FS {
	sub, err := fs.Sub(files, "static")
	if err != nil {
		panic(err) // "static" is embedded at compile time; cannot fail
	}
	return sub
}

// Handler serves the dashboard.
func Handler() http.Handler { return http.FileServer(http.FS(FS())) }
