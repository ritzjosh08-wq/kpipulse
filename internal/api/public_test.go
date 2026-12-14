package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ritzjosh08-wq/kpipulse/internal/alert"
	"github.com/ritzjosh08-wq/kpipulse/internal/config"
	"github.com/ritzjosh08-wq/kpipulse/internal/demo"
	"github.com/ritzjosh08-wq/kpipulse/internal/store"
)

func TestTriggerGuard(t *testing.T) {
	type step struct {
		after  time.Duration // since the previous step
		client string
		ok     bool
	}
	tests := []struct {
		name     string
		cooldown time.Duration
		perHour  int
		steps    []step
	}{
		{"per-client cooldown", time.Minute, 0, []step{{0, "a", true}, {10 * time.Second, "a", false}, {0, "b", true}, {50 * time.Second, "a", true}}},
		{"global hourly cap", 0, 2, []step{{0, "a", true}, {time.Second, "b", true}, {time.Second, "c", false}, {time.Hour, "c", true}}},
		{"both", time.Minute, 2, []step{{0, "a", true}, {time.Minute, "a", true}, {time.Minute, "a", false}, {time.Minute, "b", false}}},
		{"disabled", 0, 0, []step{{0, "a", true}, {0, "a", true}, {0, "a", true}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			now := t0
			g := NewTriggerGuard(tt.cooldown, tt.perHour, func() time.Time { return now })
			for i, st := range tt.steps {
				now = now.Add(st.after)
				ok, retry, why := g.Allow(st.client)
				if ok != st.ok {
					t.Fatalf("step %d (%s): ok=%v want %v (%s)", i, st.client, ok, st.ok, why)
				}
				if !ok && (retry <= 0 || why == "") {
					t.Errorf("step %d: refusal without retry/reason: %v %q", i, retry, why)
				}
			}
		})
	}
}

func TestRealIP(t *testing.T) {
	tests := []struct {
		name  string
		trust bool
		hdr   map[string]string
		want  string
	}{
		{"untrusted ignores headers", false, map[string]string{"X-Forwarded-For": "1.2.3.4"}, "192.0.2.1"},
		{"fly", true, map[string]string{"Fly-Client-IP": "1.2.3.4", "X-Forwarded-For": "9.9.9.9"}, "1.2.3.4"},
		{"cloudflare", true, map[string]string{"CF-Connecting-IP": "2001:db8::1"}, "2001:db8::1"},
		{"last forwarded hop", true, map[string]string{"X-Forwarded-For": "6.6.6.6, 5.6.7.8"}, "5.6.7.8"},
		{"garbage falls back", true, map[string]string{"X-Forwarded-For": "not-an-ip"}, "192.0.2.1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got string
			h := RealIP(tt.trust)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { got = clientIP(r) }))
			req := httptest.NewRequest("GET", "/", nil)
			for k, v := range tt.hdr {
				req.Header.Set(k, v)
			}
			h.ServeHTTP(httptest.NewRecorder(), req)
			if got != tt.want {
				t.Errorf("client IP %q, want %q", got, tt.want)
			}
		})
	}
}

func newDemoServer(t *testing.T, mutate func(*config.Config), warming func() bool) (*Server, *demo.Runner) {
	t.Helper()
	cfg := config.Default()
	cfg.Server.RateLimit = 0
	if mutate != nil {
		mutate(&cfg)
	}
	st, _, err := store.Open(store.Options{History: 100})
	if err != nil {
		t.Fatal(err)
	}
	r := demo.NewRunner(demo.RunnerOptions{Sink: &lockedSink{}, Backfill: time.Hour, Speed: 6000})
	s := New(Options{Config: cfg, Store: st, Alerts: alert.NewManager(cfg.Alerts, alert.Options{Step: time.Minute}), Demo: r, Ingest: &fakeSub{}, Warming: warming})
	t.Cleanup(func() { r.Stop(); s.cancel() })
	return s, r
}

func TestPublicMode(t *testing.T) {
	public := func(c *config.Config) { c.Public.Enabled = true; c.Public.RateLimit = 0 }
	tests := []struct {
		name   string
		mutate func(*config.Config)
		method string
		path   string
		body   string
		want   int
	}{
		{"ingest open by default", nil, "POST", "/api/ingest", `{"metric":"x","ts":"2026-01-01T00:00:00Z","value":1}`, 202},
		{"ingest refused in public mode", public, "POST", "/api/ingest", `{"metric":"x","ts":"2026-01-01T00:00:00Z","value":1}`, 403},
		{"demo stop refused in public mode", public, "POST", "/api/demo/stop", "", 403},
		{"demo start allowed in public mode", public, "POST", "/api/demo/start", "", 202},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, _ := newDemoServer(t, tt.mutate, nil)
			rec := do(s.Handler(), tt.method, tt.path, tt.body)
			if rec.Code != tt.want {
				t.Fatalf("%s %s = %d, want %d: %s", tt.method, tt.path, rec.Code, tt.want, rec.Body)
			}
		})
	}

	t.Run("version reports public mode", func(t *testing.T) {
		s, _ := newDemoServer(t, public, nil)
		var info buildInfo
		if rec := do(s.Handler(), "GET", "/api/version", ""); json.Unmarshal(rec.Body.Bytes(), &info) != nil || !info.Public || !info.Demo {
			t.Fatalf("%s", rec.Body)
		}
	})

	t.Run("trigger cooldown per client", func(t *testing.T) {
		s, r := newDemoServer(t, public, nil)
		h := s.Handler()
		r.Start()
		for r.Status().WarmingUp {
			time.Sleep(time.Millisecond)
		}
		if rec := do(h, "POST", "/api/demo/incident", `{}`); rec.Code != 202 {
			t.Fatalf("first trigger: %d %s", rec.Code, rec.Body)
		}
		rec := do(h, "POST", "/api/demo/incident", `{}`)
		if rec.Code != 429 || rec.Header().Get("Retry-After") == "" || !strings.Contains(rec.Body.String(), "rate_limited") {
			t.Fatalf("second trigger: %d %v %s", rec.Code, rec.Header(), rec.Body)
		}
	})
}

func TestProbes(t *testing.T) {
	tests := []struct {
		name    string
		warming bool
		want    int
		status  string
	}{
		{"ready", false, 200, `"status":"ready"`},
		{"warming", true, 503, `"status":"warming"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, _ := newDemoServer(t, nil, func() bool { return tt.warming })
			rec := do(s.Handler(), "GET", "/readyz", "")
			if rec.Code != tt.want || !strings.Contains(rec.Body.String(), tt.status) || !strings.Contains(rec.Body.String(), `"demo":"off"`) {
				t.Fatalf("%d %s", rec.Code, rec.Body)
			}
			if rec := do(s.Handler(), "GET", "/healthz", ""); rec.Code != 200 || !strings.Contains(rec.Body.String(), "uptime_seconds") {
				t.Fatalf("healthz %d %s", rec.Code, rec.Body)
			}
		})
	}
}

func TestSecurityAndCacheHeaders(t *testing.T) {
	s, _, _ := newTestServer(t, nil)
	h := s.Handler()
	for _, path := range []string{"/api/kpis", "/", "/js/main.js", "/healthz"} {
		rec := do(h, "GET", path, "")
		for _, k := range []string{"Content-Security-Policy", "X-Content-Type-Options", "Referrer-Policy"} {
			if rec.Header().Get(k) == "" {
				t.Errorf("%s: missing %s", path, k)
			}
		}
		if !strings.Contains(rec.Header().Get("Content-Security-Policy"), "frame-ancestors 'none'") {
			t.Errorf("%s: CSP %q", path, rec.Header().Get("Content-Security-Policy"))
		}
	}
	tests := []struct{ path, cache string }{
		{"/js/main.js", "no-cache"},
		{"/assets/a.woff2", "public, max-age=86400"},
		{"/incidents/INC-1", "no-cache"}, // client route -> index.html
	}
	for _, tt := range tests {
		t.Run(tt.path, func(t *testing.T) {
			rec := do(h, "GET", tt.path, "")
			tag := rec.Header().Get("ETag")
			if rec.Code != 200 || len(tag) < 10 || rec.Header().Get("Cache-Control") != tt.cache {
				t.Fatalf("%d etag %q cache %q", rec.Code, tag, rec.Header().Get("Cache-Control"))
			}
			if again := do(h, "GET", tt.path, "", "If-None-Match", tag); again.Code != http.StatusNotModified || again.Body.Len() != 0 {
				t.Fatalf("revalidation: %d (%d bytes)", again.Code, again.Body.Len())
			}
			if stale := do(h, "GET", tt.path, "", "If-None-Match", `"stale"`); stale.Code != 200 {
				t.Fatalf("stale tag: %d", stale.Code)
			}
		})
	}
}

func TestStreamClientCap(t *testing.T) {
	s, _, _ := newTestServer(t, func(c *config.Config) { c.Server.MaxStreamClients = 1 })
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)
	first, err := http.Get(srv.URL + "/api/stream")
	if err != nil {
		t.Fatal(err)
	}
	defer first.Body.Close()
	if first.StatusCode != 200 {
		t.Fatalf("first client: %d", first.StatusCode)
	}
	second, err := http.Get(srv.URL + "/api/stream")
	if err != nil {
		t.Fatal(err)
	}
	second.Body.Close()
	if second.StatusCode != 503 || second.Header.Get("Retry-After") == "" {
		t.Fatalf("second client: %d %v", second.StatusCode, second.Header)
	}
	first.Body.Close()
	deadline := time.Now().Add(2 * time.Second)
	for s.streams.Load() != 0 {
		if time.Now().After(deadline) {
			t.Fatal("slot not released after disconnect")
		}
		time.Sleep(5 * time.Millisecond)
	}
	third, err := http.Get(srv.URL + "/api/stream")
	if err != nil {
		t.Fatal(err)
	}
	third.Body.Close()
	if third.StatusCode != 200 {
		t.Fatalf("after release: %d", third.StatusCode)
	}
}
