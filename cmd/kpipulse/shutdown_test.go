package main

import (
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ritzjosh08-wq/kpipulse/internal/config"
)

// TestGracefulShutdownWithDemoAndStreams runs the public-demo setup (demo
// generator, WAL in a temp dir, an open SSE stream) and cancels it as
// SIGTERM would: Run must return within the grace budget, end the stream
// and leave a WAL that recovers.
func TestGracefulShutdownWithDemoAndStreams(t *testing.T) {
	tests := []struct {
		name  string
		grace time.Duration
	}{
		{"default budget", 0},
		{"tight budget", 2 * time.Second},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := config.Default()
			cfg.Public.Enabled = true
			cfg.ApplyPublic()
			cfg.DataDir = t.TempDir()
			app, err := NewApp(cfg, AppOptions{Version: "test", DemoSpeed: 600})
			if err != nil {
				t.Fatal(err)
			}
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			base := "http://" + ln.Addr().String()
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			go func() { done <- app.Run(ctx, ln, RunOptions{Demo: true, Grace: tt.grace}) }()
			waitFor(t, "ready", func() bool {
				resp, err := http.Get(base + "/readyz")
				if err != nil {
					return false
				}
				resp.Body.Close()
				return resp.StatusCode == 200
			})
			stream, err := http.Get(base + "/api/stream")
			if err != nil {
				t.Fatal(err)
			}
			defer stream.Body.Close()

			began := time.Now()
			// a connection that never sends a request, as a browser's
			// speculative preconnect does, must not hold shutdown up
			idle, err := net.Dial("tcp", ln.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer idle.Close()
			cancel()
			budget := tt.grace
			if budget == 0 {
				budget = 10 * time.Second
			}
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(budget + time.Second):
				t.Fatalf("shutdown took longer than %s", budget)
			}
			// net/http waits 5 s before treating a connection that never
			// sent a request as idle; anything near that means a silent
			// connection or a timer held shutdown up. Under 1 s alone; a
			// CI runner running other packages' tests (eval replays use
			// every core) under -race has taken 3.4 s.
			if took := time.Since(began); took > 4500*time.Millisecond {
				t.Errorf("shutdown took %s: something waited for a timeout", took)
			}
			t.Logf("shutdown took %s", time.Since(began).Round(time.Millisecond))
			ended := make(chan struct{})
			go func() { _, _ = io.Copy(io.Discard, stream.Body); close(ended) }()
			select {
			case <-ended:
			case <-time.After(3 * time.Second):
				t.Error("SSE stream still open after shutdown")
			}
			files, _ := filepath.Glob(filepath.Join(cfg.DataDir, "*"))
			if len(files) == 0 {
				t.Fatal("no WAL or snapshot written")
			}
			again, err := NewApp(cfg, AppOptions{Version: "test"})
			if err != nil {
				t.Fatalf("recover after shutdown: %v", err)
			}
			if pts := again.Store.Metrics(); len(pts) != 6 {
				t.Errorf("recovered %d metrics, want 6", len(pts))
			}
			_ = again.Store.Close()
			_ = os.RemoveAll(cfg.DataDir)
		})
	}
}
