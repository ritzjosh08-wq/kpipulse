package api

import (
	"bufio"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/ritzjosh08-wq/kpipulse/internal/alert"
	"github.com/ritzjosh08-wq/kpipulse/internal/config"
	"github.com/ritzjosh08-wq/kpipulse/internal/model"
	"github.com/ritzjosh08-wq/kpipulse/internal/store"
)

var t0 = time.Date(2026, 3, 2, 12, 0, 0, 0, time.UTC)

type fakeSub struct{ got []model.Point }

func (f *fakeSub) Submit(p model.Point) error                        { f.got = append(f.got, p); return nil }
func (f *fakeSub) SubmitWait(_ context.Context, p model.Point) error { return f.Submit(p) }

func newTestServer(t *testing.T, mutate func(*config.Config)) (*Server, *alert.Manager, *fakeSub) {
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
	st.Describe("revenue", "Revenue", "$", "sum")
	for i := 0; i < 10; i++ {
		st.AddPoint("revenue", model.SeriesPoint{TS: t0.Add(time.Duration(i) * time.Minute), Value: model.Num(100 + i), Expected: 100, Lower: 90, Upper: 110,
			Detectors: []model.DetectorView{{Name: "ewma", Expected: 101, Lower: 95, Upper: 107, Fired: i == 9}}})
	}
	now := t0.Add(10 * time.Minute)
	am := alert.NewManager(cfg.Alerts, alert.Options{Step: time.Minute, Now: func() time.Time { return now }})
	an := &model.Anomaly{Metric: "revenue", TS: t0.Add(9 * time.Minute), Value: 40, Expected: 100, Score: -6, Detector: "ewma+seasonal", Severity: model.SeverityCritical}
	rc := &model.RootCauseReport{Metric: "revenue", Summary: "revenue dropped 60%", TopPath: []model.Dimension{{Name: "region", Value: "eu"}}}
	am.Observe("revenue", an.TS, an, rc)
	st.AddAnomaly(*an)
	sub := &fakeSub{}
	s := New(Options{Config: cfg, Store: st, Alerts: am, Ingest: sub, Version: "test", Heartbeat: 20 * time.Millisecond,
		Static: fstest.MapFS{
			"index.html":     {Data: []byte("<h1>KPI Pulse</h1>")},
			"js/main.js":     {Data: []byte("export {}")},
			"assets/a.woff2": {Data: []byte("wOF2")},
		},
		Metrics: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "kpipulse_up 1\n") })})
	t.Cleanup(func() { s.cancel() })
	return s, am, sub
}

func do(h http.Handler, method, target, body string, hdr ...string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestRoutes(t *testing.T) {
	s, _, sub := newTestServer(t, nil)
	h := s.Handler()
	tests := []struct {
		method, target, body string
		status               int
		contains             string
	}{
		{"GET", "/healthz", "", 200, `"ok"`},
		{"GET", "/readyz", "", 200, `"ready"`},
		{"GET", "/api/version", "", 200, `"test"`},
		{"GET", "/api/kpis", "", 200, `"unit":"$"`},
		{"GET", "/api/kpis/revenue", "", 200, `"detectors":["ewma","robust_z","seasonal","cusum"]`},
		{"GET", "/api/kpis/nope", "", 404, "unknown metric"},
		{"GET", "/api/kpis/revenue/series", "", 200, `"value":109`},
		{"GET", "/api/kpis/revenue/series?step=5m", "", 200, `"value":510`},
		{"GET", "/api/kpis/revenue/series?from=" + t0.Add(8*time.Minute).Format(time.RFC3339), "", 200, `"value":108`},
		{"GET", "/api/kpis/revenue/series?detector=ewma&limit=1", "", 200, `"upper":107`},
		{"GET", "/api/kpis/revenue/series?detector=ensemble&limit=1", "", 200, `"upper":110`},
		{"GET", "/api/kpis/revenue/series?detector=bogus", "", 400, "unknown"},
		{"GET", "/api/kpis/revenue/series?step=soon", "", 400, "step"},
		{"GET", "/api/kpis/revenue/series?from=yesterday", "", 400, "from"},
		{"GET", "/api/kpis/revenue/series?limit=-1", "", 400, "limit"},
		{"GET", "/api/kpis/nope/series", "", 404, "unknown metric"},
		{"GET", "/api/anomalies", "", 200, `"severity":"critical"`},
		{"GET", "/api/anomalies?metric=orders", "", 200, "[]"},
		{"GET", "/api/anomalies?severity=loud", "", 400, "severity"},
		{"GET", "/api/incidents", "", 200, `"INC-0001"`},
		{"GET", "/api/incidents?state=active", "", 200, `"INC-0001"`},
		{"GET", "/api/incidents?state=resolved", "", 200, "[]"},
		{"GET", "/api/incidents?state=weird", "", 400, "state"},
		{"GET", "/api/incidents/INC-0001", "", 200, `"summary":"revenue dropped 60%"`},
		{"GET", "/api/incidents/INC-9999", "", 404, "not found"},
		{"POST", "/api/incidents/INC-9999/ack", "", 404, "not found"},
		{"POST", "/api/incidents/INC-0001/ack", "{bad", 400, "body"},
		{"POST", "/api/incidents/INC-0001/ack", `{"by":"ana","note":"looking"}`, 200, `"state":"acknowledged"`},
		{"POST", "/api/incidents/INC-0001/resolve", "", 200, `"state":"resolved"`},
		{"POST", "/api/incidents/INC-0001/ack", "", 409, "already resolved"},
		{"POST", "/api/ingest", `{"metric":"revenue","ts":1772452800,"value":5,"dims":{"region":"eu"}}`, 202, `"accepted":1`},
		{"POST", "/api/ingest", `{"metric":""}`, 202, `"rejected":1`},
		{"DELETE", "/api/kpis", "", 405, "method not allowed"},
		{"GET", "/api/nothing", "", 404, "not found"},
		{"GET", "/metrics", "", 200, "kpipulse_up 1"},
		{"GET", "/", "", 200, "KPI Pulse"},
	}
	for _, tt := range tests {
		t.Run(tt.method+" "+tt.target, func(t *testing.T) {
			rec := do(h, tt.method, tt.target, tt.body)
			if rec.Code != tt.status || !strings.Contains(rec.Body.String(), tt.contains) {
				t.Fatalf("%d %s", rec.Code, rec.Body)
			}
			if strings.HasPrefix(tt.target, "/api/") && !strings.HasPrefix(rec.Header().Get("Content-Type"), "application/json") {
				t.Fatalf("content type %q", rec.Header().Get("Content-Type"))
			}
			if rec.Header().Get("X-Request-ID") == "" {
				t.Fatal("no request id")
			}
		})
	}
	if len(sub.got) != 1 || sub.got[0].Dims["region"] != "eu" {
		t.Fatalf("ingested %+v", sub.got)
	}
	if rec := do(h, "DELETE", "/api/kpis", ""); rec.Header().Get("Allow") != "GET" {
		t.Fatalf("Allow %q", rec.Header().Get("Allow"))
	}
}

func TestMiddleware(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*config.Config)
		method string
		target string
		hdr    []string
		status int
		check  func(t *testing.T, rec *httptest.ResponseRecorder)
	}{
		{name: "auth required", mutate: func(c *config.Config) { c.Server.AuthToken = "s3cret" }, target: "/api/kpis", status: 401,
			check: func(t *testing.T, r *httptest.ResponseRecorder) {
				if !strings.HasPrefix(r.Header().Get("WWW-Authenticate"), "Bearer") {
					t.Fatal("no challenge")
				}
			}},
		{name: "wrong token", mutate: func(c *config.Config) { c.Server.AuthToken = "s3cret" }, target: "/api/kpis", hdr: []string{"Authorization", "Bearer nope"}, status: 401},
		{name: "bearer ok", mutate: func(c *config.Config) { c.Server.AuthToken = "s3cret" }, target: "/api/kpis", hdr: []string{"Authorization", "bearer s3cret"}, status: 200},
		{name: "query token (EventSource)", mutate: func(c *config.Config) { c.Server.AuthToken = "s3cret" }, target: "/api/kpis?access_token=s3cret", status: 200},
		{name: "health is public", mutate: func(c *config.Config) { c.Server.AuthToken = "s3cret" }, target: "/healthz", status: 200},
		{name: "dashboard is public", mutate: func(c *config.Config) { c.Server.AuthToken = "s3cret" }, target: "/", status: 200},
		{name: "metrics protected", mutate: func(c *config.Config) { c.Server.AuthToken = "s3cret" }, target: "/metrics", status: 401},
		{name: "cors preflight", mutate: func(c *config.Config) { c.Server.CORSOrigins = []string{"http://localhost:5173"} }, method: "OPTIONS", target: "/api/kpis",
			hdr: []string{"Origin", "http://localhost:5173", "Access-Control-Request-Method", "GET"}, status: 204,
			check: func(t *testing.T, r *httptest.ResponseRecorder) {
				if r.Header().Get("Access-Control-Allow-Origin") != "http://localhost:5173" || !strings.Contains(r.Header().Get("Access-Control-Allow-Headers"), "Authorization") {
					t.Fatalf("headers %v", r.Header())
				}
			}},
		{name: "cors other origin", mutate: func(c *config.Config) { c.Server.CORSOrigins = []string{"http://localhost:5173"} }, target: "/api/kpis", hdr: []string{"Origin", "http://evil.example"}, status: 200,
			check: func(t *testing.T, r *httptest.ResponseRecorder) {
				if r.Header().Get("Access-Control-Allow-Origin") != "" {
					t.Fatal("allowed a foreign origin")
				}
			}},
		{name: "gzip", target: "/api/kpis", hdr: []string{"Accept-Encoding", "gzip"}, status: 200,
			check: func(t *testing.T, r *httptest.ResponseRecorder) {
				zr, err := gzip.NewReader(r.Body)
				if err != nil || r.Header().Get("Content-Encoding") != "gzip" {
					t.Fatal("not gzipped")
				}
				b, _ := io.ReadAll(zr)
				if !json.Valid(b) {
					t.Fatalf("body %q", b)
				}
			}},
		{name: "request id echoed", target: "/healthz", hdr: []string{"X-Request-ID", "abc-123"}, status: 200,
			check: func(t *testing.T, r *httptest.ResponseRecorder) {
				if r.Header().Get("X-Request-ID") != "abc-123" {
					t.Fatal("request id not kept")
				}
			}},
		{name: "bad request id replaced", target: "/healthz", hdr: []string{"X-Request-ID", "<script>"}, status: 200,
			check: func(t *testing.T, r *httptest.ResponseRecorder) {
				if id := r.Header().Get("X-Request-ID"); id == "<script>" || id == "" {
					t.Fatal("unsafe request id kept")
				}
			}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, _, _ := newTestServer(t, tt.mutate)
			method := tt.method
			if method == "" {
				method = "GET"
			}
			rec := do(s.Handler(), method, tt.target, "", tt.hdr...)
			if rec.Code != tt.status {
				t.Fatalf("status %d: %s", rec.Code, rec.Body)
			}
			if tt.check != nil {
				tt.check(t, rec)
			}
		})
	}
}

func TestRateLimiter(t *testing.T) {
	now := t0
	l := NewRateLimiter(2, 3, func() time.Time { return now })
	tests := []struct {
		advance time.Duration
		client  string
		ok      bool
	}{
		{0, "a", true}, {0, "a", true}, {0, "a", true}, {0, "a", false}, // burst 3
		{0, "b", true},                      // separate bucket
		{500 * time.Millisecond, "a", true}, // refilled one token at 2/s
		{0, "a", false},
	}
	for i, tt := range tests {
		now = now.Add(tt.advance)
		ok, retry := l.Allow(tt.client)
		if ok != tt.ok || (!ok && retry <= 0) {
			t.Fatalf("step %d: ok=%v retry=%v", i, ok, retry)
		}
	}
	s, _, _ := newTestServer(t, func(c *config.Config) { c.Server.RateLimit = 1; c.Server.Burst = 1 })
	do(s.Handler(), "GET", "/api/kpis", "")
	rec := do(s.Handler(), "GET", "/api/kpis", "")
	if rec.Code != 429 || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("status %d", rec.Code)
	}
	if rec := do(s.Handler(), "GET", "/healthz", ""); rec.Code != 200 {
		t.Fatal("health checks are not limited")
	}
}

func TestRecoverPanics(t *testing.T) {
	h := Chain(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("boom") }), RequestID(), Recover(slogDiscard()))
	rec := do(h, "GET", "/", "")
	if rec.Code != 500 || !strings.Contains(rec.Body.String(), "internal error") {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
}

func TestHub(t *testing.T) {
	h := NewHub(3)
	ch, unsub := h.Subscribe(2)
	for i := 0; i < 4; i++ {
		h.Publish("point", []byte("{}"))
	}
	if h.Dropped() != 2 || len(ch) != 2 || h.LastID() != 4 || h.Subscribers() != 1 {
		t.Fatalf("dropped %d queued %d", h.Dropped(), len(ch))
	}
	tests := []struct {
		after    uint64
		n        int
		complete bool
	}{
		{4, 0, true}, {3, 1, true}, {1, 3, true}, {0, 3, false}, {9, 0, false},
	}
	for _, tt := range tests {
		msgs, complete := h.Since(tt.after)
		if len(msgs) != tt.n || complete != tt.complete {
			t.Fatalf("Since(%d) = %d msgs, complete %v", tt.after, len(msgs), complete)
		}
	}
	unsub()
	unsub()
	if h.Subscribers() != 0 {
		t.Fatal("unsubscribe")
	}
	if err := h.PublishJSON("x", func() {}); err == nil {
		t.Fatal("unmarshalable value published")
	}
}

// readEvents reads SSE events until n named events (other than heartbeat)
// arrived.
func readEvents(t *testing.T, r *bufio.Reader, n int) []string {
	t.Helper()
	var events []string
	var ev, id string
	for len(events) < n {
		line, err := r.ReadString('\n')
		if err != nil {
			t.Fatalf("after %v: %v", events, err)
		}
		line = strings.TrimRight(line, "\n")
		switch {
		case strings.HasPrefix(line, "event: "):
			ev = line[7:]
		case strings.HasPrefix(line, "id: "):
			id = line[4:]
		case line == "" && ev != "":
			if ev != "heartbeat" {
				events = append(events, ev+"#"+id)
			}
			ev, id = "", ""
		}
	}
	return events
}

func TestStream(t *testing.T) {
	s, _, _ := newTestServer(t, nil)
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()
	hub := s.Hub()
	hub.Publish("point", []byte(`{"n":1}`))
	hub.Publish("anomaly", []byte(`{"n":2}`))

	tests := []struct {
		name  string
		query string
		hdr   string
		want  []string
	}{
		{"fresh", "", "", []string{"hello#", "incident#3"}}, // incident#3 is published live
		// later cases replay incident#3 from the hub's memory
		{"resume header", "", "1", []string{"anomaly#2", "incident#3", "hello#"}},
		{"resume query", "?last_event_id=0", "", []string{"point#1", "anomaly#2", "incident#3", "hello#"}},
		{"bad id resets", "", "x", []string{"reset#", "hello#"}},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req, _ := http.NewRequest("GET", srv.URL+"/api/stream"+tt.query, nil)
			req.Header.Set("Accept-Encoding", "gzip")
			if tt.hdr != "" {
				req.Header.Set("Last-Event-ID", tt.hdr)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			resp, err := http.DefaultClient.Do(req.WithContext(ctx))
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if resp.Header.Get("Content-Type") != "text/event-stream" || resp.Header.Get("Content-Encoding") != "" {
				t.Fatalf("headers %v", resp.Header)
			}
			r := bufio.NewReader(resp.Body)
			first := readEvents(t, r, len(tt.want)-1)
			if i == 0 {
				// published live, after the subscription
				hub.Publish("incident", []byte(`{"n":3}`))
			}
			got := append(first, readEvents(t, r, 1)...)
			if strings.Join(got, ",") != strings.Join(tt.want, ",") {
				t.Fatalf("events %v, want %v", got, tt.want)
			}
		})
	}
}

func TestServeShutsDownWithOpenStreams(t *testing.T) {
	s, _, _ := newTestServer(t, nil)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Serve(ctx, ln, 5*time.Second) }()
	resp, err := http.Get("http://" + ln.Addr().String() + "/api/stream")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	readEvents(t, bufio.NewReader(resp.Body), 1)
	start := time.Now()
	cancel()
	select {
	case err := <-done:
		if err != nil || time.Since(start) > 2*time.Second {
			t.Fatalf("shutdown: %v after %v", err, time.Since(start))
		}
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown hung on an open stream")
	}
}

func TestServeDropsSilentConnections(t *testing.T) {
	// Connections that never send a request (browser preconnects) are not
	// idle to net/http for 5 s. Some are accepted while shutdown is
	// already under way; none may hold it up.
	tests := []struct {
		name   string
		before int // dialled and accepted before shutdown
		racing int // dialled as shutdown begins
	}{
		{"none", 0, 0},
		{"accepted", 5, 0},
		{"racing shutdown", 0, 50},
		{"both", 5, 50},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, _, _ := newTestServer(t, nil)
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			go func() { done <- s.Serve(ctx, ln, 10*time.Second) }()
			addr := ln.Addr().String()
			var conns []net.Conn
			defer func() {
				for _, c := range conns {
					c.Close()
				}
			}()
			for i := 0; i < tt.before; i++ {
				c, err := net.Dial("tcp", addr)
				if err != nil {
					t.Fatal(err)
				}
				conns = append(conns, c)
			}
			if resp, err := http.Get("http://" + addr + "/healthz"); err == nil {
				resp.Body.Close() // the server is accepting
			}
			start := time.Now()
			cancel()
			for i := 0; i < tt.racing; i++ {
				if c, err := net.Dial("tcp", addr); err == nil {
					conns = append(conns, c)
				}
			}
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
				if took := time.Since(start); took > 3*time.Second {
					t.Fatalf("shutdown took %v: a silent connection held it", took)
				}
			case <-time.After(8 * time.Second):
				t.Fatal("shutdown hung on a silent connection")
			}
		})
	}
}

func slogDiscard() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func TestDashboardRouting(t *testing.T) {
	const html = "text/html,application/xhtml+xml"
	tests := []struct {
		name     string
		target   string
		accept   string
		token    bool
		status   int
		contains string
		cache    string
	}{
		{"root", "/", html, false, 200, "KPI Pulse", "no-cache"},
		{"client route", "/incidents/INC-0042", html, false, 200, "KPI Pulse", "no-cache"},
		{"nested client route", "/metrics/revenue", "", false, 200, "KPI Pulse", "no-cache"},
		{"module", "/js/main.js", "*/*", false, 200, "export", "no-cache"},
		{"font is cached", "/assets/a.woff2", "*/*", false, 200, "wOF2", "max-age"},
		{"missing asset is 404 not html", "/js/nope.js", "*/*", false, 404, `"code":"not_found"`, ""},
		{"metrics page for browsers", "/metrics", html, false, 200, "KPI Pulse", "no-cache"},
		{"prometheus for scrapers", "/metrics", "text/plain;version=0.0.4", false, 200, "kpipulse_up 1", ""},
		{"prometheus on request", "/metrics?format=prometheus", html, false, 200, "kpipulse_up 1", ""},
		{"metrics page is public with a token", "/metrics", html, true, 200, "KPI Pulse", "no-cache"},
		{"prometheus needs the token", "/metrics", "*/*", true, 401, `"code":"unauthorized"`, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, _, _ := newTestServer(t, func(c *config.Config) {
				if tt.token {
					c.Server.AuthToken = "s3cret"
				}
			})
			rec := do(s.Handler(), "GET", tt.target, "", "Accept", tt.accept)
			if rec.Code != tt.status || !strings.Contains(rec.Body.String(), tt.contains) {
				t.Fatalf("%d %s", rec.Code, rec.Body)
			}
			if tt.cache != "" && !strings.Contains(rec.Header().Get("Cache-Control"), tt.cache) {
				t.Fatalf("Cache-Control %q", rec.Header().Get("Cache-Control"))
			}
			if tt.status == 200 && strings.Contains(tt.contains, "KPI Pulse") && !strings.Contains(rec.Header().Get("Content-Security-Policy"), "default-src 'self'") {
				t.Fatal("dashboard without CSP")
			}
		})
	}
}

func TestErrorShape(t *testing.T) {
	s, _, _ := newTestServer(t, nil)
	tests := []struct {
		method, target, body string
		status               int
		code, message        string
	}{
		{"GET", "/api/incidents/INC-9999", "", 404, "not_found", "incident not found"},
		{"GET", "/api/incidents?state=weird", "", 400, "bad_request", "state: want active, open, acknowledged or resolved"},
		{"DELETE", "/api/kpis", "", 405, "method_not_allowed", "method not allowed"},
		{"POST", "/api/ingest", "{bad json", 400, "bad_request", "line 1"},
	}
	for _, tt := range tests {
		t.Run(tt.method+" "+tt.target, func(t *testing.T) {
			rec := do(s.Handler(), tt.method, tt.target, tt.body)
			var e ErrorBody
			if err := json.Unmarshal(rec.Body.Bytes(), &e); err != nil || rec.Code != tt.status {
				t.Fatalf("%d %s: %v", rec.Code, rec.Body, err)
			}
			if e.Error.Code != tt.code || !strings.Contains(e.Error.Message, tt.message) || e.RequestID == "" || e.RequestID != rec.Header().Get("X-Request-ID") {
				t.Fatalf("%+v (header %q)", e, rec.Header().Get("X-Request-ID"))
			}
		})
	}
}

func TestKPIExtras(t *testing.T) {
	s, _, _ := newTestServer(t, nil)
	h := s.Handler()
	rec := do(h, "GET", "/api/kpis/revenue", "")
	var v struct {
		Better    string   `json:"better"`
		Yesterday *float64 `json:"yesterday"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil || v.Better != "up" || v.Yesterday != nil {
		t.Fatalf("%s %+v", rec.Body, v)
	}
	s.opts.Store.AddPoint("revenue", model.SeriesPoint{TS: t0.Add(10 * time.Minute), Value: 150, Expected: 100, Lower: 90, Upper: 110, Anomaly: true})
	s.opts.Store.AddPoint("revenue", model.SeriesPoint{TS: t0.Add(11 * time.Minute), Value: 100, Expected: 100, Lower: 90, Upper: 110})
	rec = do(h, "GET", "/api/kpis/revenue/series?max_points=4", "")
	var ser struct {
		Step   string `json:"step"`
		Points []struct {
			Anomaly bool `json:"anomaly"`
		} `json:"points"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &ser); err != nil || len(ser.Points) < 4 || len(ser.Points) > 5 || ser.Step != "1m0s" {
		t.Fatalf("%s", rec.Body)
	}
	kept := 0
	for _, p := range ser.Points {
		if p.Anomaly {
			kept++
		}
	}
	if kept != 1 {
		t.Fatalf("the anomaly must survive downsampling: %s", rec.Body)
	}
	if rec := do(h, "GET", "/api/kpis/revenue/series?max_points=-1", ""); rec.Code != 400 {
		t.Fatalf("%d", rec.Code)
	}
}
