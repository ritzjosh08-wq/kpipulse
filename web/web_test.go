package web

import (
	"io"
	"io/fs"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestEmbeddedAssets(t *testing.T) {
	tests := []struct {
		path        string
		contentType string
		contains    []string
	}{
		{"/", "text/html", []string{`href="/styles.css"`, `src="/app.js"`, `id="detector"`, `id="inc-timeline"`}},
		{"/app.js", "javascript", []string{"/api/stream", "/api/kpis", "waterfall", "correlations"}},
		{"/styles.css", "text/css", []string{`[data-theme="dark"]`, ".wf", ".tl"}},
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
	if _, err := fs.Stat(FS(), "index.html"); err != nil {
		t.Fatal(err)
	}
}
