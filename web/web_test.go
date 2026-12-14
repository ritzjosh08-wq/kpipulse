package web

import (
	"io"
	"io/fs"
	"net/http/httptest"
	"path"
	"regexp"
	"strings"
	"testing"
)

func TestEmbeddedAssets(t *testing.T) {
	tests := []struct {
		path        string
		contentType string
		contains    []string
	}{
		{"/", "text/html", []string{`<main id="main"`, `type="module" src="/js/main.js"`, `href="/css/tokens.css"`, `rel="manifest"`, `property="og:image"`}},
		{"/css/tokens.css", "text/css", []string{`[data-theme="light"]`, "--gray-950", "--space-4", "InterVariable.woff2"}},
		{"/css/app.css", "text/css", []string{"tabular-nums", ":focus-visible", "prefers-reduced-motion"}},
		{"/js/main.js", "javascript", []string{"startRouter", "connect"}},
		{"/js/api.js", "javascript", []string{"/api/stream", "request_id"}},
		{"/assets/fonts/InterVariable.woff2", "font/woff2", []string{"wOF2"}},
		{"/assets/fonts/OFL.txt", "text/plain", []string{"SIL Open Font License"}},
		{"/assets/favicon.svg", "image/svg+xml", []string{"<svg"}},
		{"/manifest.webmanifest", "", []string{`"start_url"`}},
	}
	h := Handler()
	for _, tt := range tests {
		t.Run(tt.path, func(t *testing.T) {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest("GET", tt.path, nil))
			body, _ := io.ReadAll(rec.Body)
			if rec.Code != 200 || !strings.Contains(rec.Header().Get("Content-Type"), tt.contentType) {
				t.Fatalf("%d %q", rec.Code, rec.Header().Get("Content-Type"))
			}
			for _, want := range tt.contains {
				if !strings.Contains(string(body), want) {
					t.Errorf("missing %q", want)
				}
			}
		})
	}
}

var importRe = regexp.MustCompile(`(?m)^\s*import\s+(?:[^"']*?\s+from\s+)?["']([^"']+)["']`)

// Without a build step a typo in an import path only shows up in the
// browser; this walks the module graph from main.js and checks that every
// import resolves to an embedded file and every module is used.
func TestModuleGraphResolves(t *testing.T) {
	seen := map[string]bool{}
	var walk func(file string)
	walk = func(file string) {
		if seen[file] {
			return
		}
		seen[file] = true
		b, err := fs.ReadFile(FS(), file)
		if err != nil {
			t.Errorf("missing module %s", file)
			return
		}
		for _, m := range importRe.FindAllStringSubmatch(string(b), -1) {
			spec := m[1]
			if !strings.HasPrefix(spec, ".") {
				t.Errorf("%s imports %q: only relative imports work without a bundler", file, spec)
				continue
			}
			walk(path.Join(path.Dir(file), spec))
		}
	}
	walk("js/main.js")
	if len(seen) < 8 {
		t.Fatalf("only %d modules reachable from main.js", len(seen))
	}
	fs.WalkDir(FS(), "js", func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasSuffix(p, ".js") && p != "js/theme-init.js" && !seen[p] {
			t.Errorf("%s is not imported by anything", p)
		}
		return nil
	})
}
