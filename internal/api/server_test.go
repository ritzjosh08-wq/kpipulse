package api

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/ritzjosh08-wq/kpipulse/internal/engine"
	"github.com/ritzjosh08-wq/kpipulse/internal/model"
	"github.com/ritzjosh08-wq/kpipulse/internal/sim"
)

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

type fixture struct {
	eng *engine.Engine
	srv *httptest.Server
}

// start runs an engine and an HTTP server for the test's lifetime.
func start(t *testing.T, opts Options) *fixture {
	t.Helper()
	eng, err := engine.NewWith(engine.DefaultConfig(), 1<<20, engine.Options{Replay: 64})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = eng.Run(ctx); close(done) }()
	for !eng.Ready() {
		time.Sleep(time.Millisecond)
	}
	if opts.Logger == nil {
		opts.Logger = quiet
	}
	srv := httptest.NewServer(New(eng, opts))
	t.Cleanup(func() {
		srv.Close()
		cancel()
		<-done
	})
	return &fixture{eng: eng, srv: srv}
}

func ndjson(minutes int) []byte {
	var buf bytes.Buffer
	g := sim.New(sim.Config{Seed: 42})
	enc := json.NewEncoder(&buf)
	for g.Minute() < minutes {
		for _, e := range g.Next() {
			_ = enc.Encode(e)
		}
	}
	return buf.Bytes()
}

func (f *fixture) do(t *testing.T, method, path string, body []byte, hdr ...string) (*http.Response, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, f.srv.URL+path, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, b
}

func (f *fixture) getJSON(t *testing.T, path string, v any) {
	t.Helper()
	resp, b := f.do(t, "GET", path, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("GET %s: %s %s", path, resp.Status, b)
	}
	if err := json.Unmarshal(b, v); err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
}

// feed posts minutes of simulated traffic and waits until it is analysed.
func (f *fixture) feed(t *testing.T, minutes int) {
	t.Helper()
	resp, b := f.do(t, "POST", "/api/ingest", ndjson(minutes), "Content-Type", "application/x-ndjson")
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("ingest: %s %s", resp.Status, b)
	}
	deadline := time.Now().Add(20 * time.Second)
	for f.eng.Metrics.Windows.Load() < int64(minutes-1) && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	if n := f.eng.Metrics.Windows.Load(); n < int64(minutes-1) {
		t.Fatalf("only %d windows analysed", n)
	}
}

func TestIngestAndQueryKPIs(t *testing.T) {
	f := start(t, Options{})
	f.feed(t, 40)
	var kpis []model.KPISeries
	f.getJSON(t, "/api/kpis?points=10", &kpis)
	if len(kpis) != 6 || kpis[0].Name != "sessions" || len(kpis[0].Points) != 10 || kpis[3].Format != "percent" {
		t.Fatalf("kpis: %d series, first %+v", len(kpis), kpis[0].KPIInfo)
	}
	if v := float64(kpis[0].Points[9].Value); !(v > 0) {
		t.Fatalf("sessions = %v", v)
	}
	from := kpis[0].Points[5].Time
	var one model.KPISeries
	f.getJSON(t, fmt.Sprintf("/api/kpis/sessions?from=%d&to=%s", from.Unix(), from.Add(2*time.Minute).Format(time.RFC3339)), &one)
	if len(one.Points) != 2 || !one.Points[0].Time.Equal(from) {
		t.Fatalf("time range returned %d points", len(one.Points))
	}
	if resp, _ := f.do(t, "GET", "/api/kpis/nope", nil); resp.StatusCode != 404 {
		t.Fatalf("unknown kpi: %s", resp.Status)
	}
	if resp, _ := f.do(t, "GET", "/api/kpis?from=yesterday", nil); resp.StatusCode != 400 {
		t.Fatalf("bad from: %s", resp.Status)
	}
}

func TestIngestErrors(t *testing.T) {
	f := start(t, Options{})
	body := "{\"ts\":\"2026-01-05T00:00:00Z\",\"measures\":{\"x\":1}}\n\n{\"measures\":{\"x\":2}}\n{\"ts\": oops}\n"
	resp, b := f.do(t, "POST", "/api/ingest", []byte(body))
	var e ErrorResponse
	_ = json.Unmarshal(b, &e)
	if resp.StatusCode != 400 || !strings.Contains(e.Error, "line 4") || e.RequestID == "" {
		t.Fatalf("bad line: %s %s", resp.Status, b)
	}
	if resp, _ := f.do(t, "POST", "/api/ingest", []byte("  \n")); resp.StatusCode != 400 {
		t.Fatalf("empty body: %s", resp.Status)
	}
	arr := `[{"ts":"2026-01-05T00:00:00Z","measures":{"x":1}},{"ts":"2026-01-05T00:00:01Z","dims":{"":"x"},"measures":{"x":1}}]`
	resp, b = f.do(t, "POST", "/api/ingest", []byte(arr))
	var ir IngestResponse
	_ = json.Unmarshal(b, &ir)
	if resp.StatusCode != 202 || ir.Accepted != 1 || ir.Rejected != 1 || !strings.HasPrefix(ir.Errors[0], "line 2:") {
		t.Fatalf("array: %s %+v", resp.Status, ir)
	}
	if resp, _ := f.do(t, "GET", "/api/ingest", nil); resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("GET ingest: %s", resp.Status)
	}
}

func TestBackpressure(t *testing.T) {
	eng, _ := engine.New(engine.DefaultConfig(), 2) // never started: the queue fills
	srv := httptest.NewServer(New(eng, Options{Logger: quiet}))
	defer srv.Close()
	resp, err := http.Post(srv.URL+"/api/ingest", "application/x-ndjson", bytes.NewReader(ndjson(1)))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var ir IngestResponse
	_ = json.NewDecoder(resp.Body).Decode(&ir)
	if resp.StatusCode != 503 || resp.Header.Get("Retry-After") != "1" || ir.Accepted != 2 {
		t.Fatalf("backpressure: %s %+v", resp.Status, ir)
	}
	r2, err := http.Post(srv.URL+"/api/incidents/INC-0001/ack", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	r2.Body.Close()
	if r2.StatusCode != 503 {
		t.Fatalf("ack without engine: %s", r2.Status)
	}
	r3, err := http.Get(srv.URL + "/readyz")
	if err != nil {
		t.Fatal(err)
	}
	r3.Body.Close()
	if r3.StatusCode != 503 {
		t.Fatalf("readyz without engine: %s", r3.Status)
	}
}

func TestIncidentWorkflow(t *testing.T) {
	f := start(t, Options{})
	f.feed(t, sim.AndroidOutage.StartMinute+6)

	var active []model.Incident
	f.getJSON(t, "/api/incidents?status=active", &active)
	var conv *model.Incident
	for i := range active {
		if active[i].KPI == "conversion_rate" {
			conv = &active[i]
		}
	}
	if conv == nil || !strings.HasPrefix(conv.TopCause, "device=android") {
		t.Fatalf("active incidents: %+v", active)
	}
	path := "/api/incidents/" + conv.ID
	var got model.Incident
	f.getJSON(t, path, &got)
	if got.ID != conv.ID || len(got.Timeline) == 0 {
		t.Fatalf("incident = %+v", got)
	}

	resp, b := f.do(t, "POST", path+"/ack", []byte(`{"by":"dana","note":"rolling back SDK 4.2"}`))
	_ = json.Unmarshal(b, &got)
	if resp.StatusCode != 200 || got.Status != model.StatusAcknowledged || got.AckedBy != "dana" || len(got.Notes) != 1 {
		t.Fatalf("ack: %s %s", resp.Status, b)
	}
	resp, b = f.do(t, "POST", path+"/notes", []byte(`{"by":"sam","note":"rollback at 52%"}`))
	_ = json.Unmarshal(b, &got)
	if resp.StatusCode != 200 || len(got.Notes) != 2 {
		t.Fatalf("note: %s %s", resp.Status, b)
	}
	for _, body := range []string{`{"note":""}`, `{"bogus":1}`} {
		if resp, _ := f.do(t, "POST", path+"/notes", []byte(body)); resp.StatusCode != 400 {
			t.Fatalf("note %s: %s", body, resp.Status)
		}
	}
	if resp, _ := f.do(t, "POST", path+"/feedback", []byte(`{"label":"meh"}`)); resp.StatusCode != 400 {
		t.Fatalf("bad label: %s", resp.Status)
	}
	resp, b = f.do(t, "POST", path+"/feedback", []byte(`{"label":"true_positive","by":"dana"}`))
	_ = json.Unmarshal(b, &got)
	if resp.StatusCode != 200 || got.Label != model.LabelTruePositive {
		t.Fatalf("feedback: %s %s", resp.Status, b)
	}
	var cal []CalibrationEntry
	f.getJSON(t, "/api/calibration", &cal)
	if len(cal) != 1 || cal[0].KPI != "conversion_rate" || cal[0].Multiplier >= 1 {
		t.Fatalf("calibration = %+v", cal)
	}
	if resp, _ := f.do(t, "GET", "/api/incidents/INC-9999", nil); resp.StatusCode != 404 {
		t.Fatalf("unknown incident: %s", resp.Status)
	}
	if resp, _ := f.do(t, "POST", "/api/incidents/INC-9999/ack", []byte(`{}`)); resp.StatusCode != 404 {
		t.Fatalf("ack unknown incident: %s", resp.Status)
	}
	if resp, _ := f.do(t, "GET", "/api/incidents?status=sleeping", nil); resp.StatusCode != 400 {
		t.Fatalf("bad status filter: %s", resp.Status)
	}

	var anoms []model.Anomaly
	f.getJSON(t, "/api/anomalies?kpi=conversion_rate&severity=major&limit=3", &anoms)
	if len(anoms) == 0 || len(anoms) > 3 || anoms[0].KPI != "conversion_rate" || model.SeverityRank(anoms[0].Severity) < 2 {
		t.Fatalf("anomalies = %+v", anoms)
	}
	if resp, _ := f.do(t, "GET", "/api/anomalies?severity=apocalyptic", nil); resp.StatusCode != 400 {
		t.Fatalf("bad severity: %s", resp.Status)
	}

	var bd engine.Breakdown
	f.getJSON(t, "/api/breakdown/conversion_rate?dim=device", &bd)
	if bd.Dimension != "device" || len(bd.Segments) < 2 || bd.Segments[0].Value != "android" || len(bd.Dimensions) < 2 {
		t.Fatalf("breakdown = %+v", bd)
	}
	if resp, _ := f.do(t, "GET", "/api/breakdown/nope", nil); resp.StatusCode != 404 {
		t.Fatalf("unknown breakdown: %s", resp.Status)
	}
}

func TestAPIKey(t *testing.T) {
	f := start(t, Options{APIKey: "s3cret"})
	cases := []struct {
		path string
		hdr  []string
		want int
	}{
		{"/api/kpis", nil, 401},
		{"/api/kpis", []string{"X-API-Key", "wrong"}, 401},
		{"/api/kpis", []string{"X-API-Key", "s3cret"}, 200},
		{"/api/kpis?api_key=s3cret", nil, 200},
		{"/metrics", nil, 401},
		{"/healthz", nil, 200},
		{"/api/openapi.json", nil, 200},
		{"/api/version", nil, 200},
	}
	for _, c := range cases {
		if resp, _ := f.do(t, "GET", c.path, nil, c.hdr...); resp.StatusCode != c.want {
			t.Errorf("GET %s %v: %s, want %d", c.path, c.hdr, resp.Status, c.want)
		}
	}
}

func TestRateLimit(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	f := start(t, Options{RateLimit: 1, Burst: 2, Now: clock})
	for i, want := range []int{200, 200, 429} {
		resp, _ := f.do(t, "GET", "/api/version", nil)
		if resp.StatusCode != want {
			t.Fatalf("request %d: %s", i, resp.Status)
		}
		if want == 429 && resp.Header.Get("Retry-After") != "1" {
			t.Fatalf("Retry-After = %q", resp.Header.Get("Retry-After"))
		}
	}
	if resp, _ := f.do(t, "GET", "/healthz", nil); resp.StatusCode != 200 {
		t.Fatal("health checks must not be rate limited")
	}
	if resp, _ := f.do(t, "GET", "/api/version", nil, "X-API-Key", "other-client"); resp.StatusCode != 200 {
		t.Fatal("limits must be per client")
	}
	mu.Lock()
	now = now.Add(1100 * time.Millisecond)
	mu.Unlock()
	if resp, _ := f.do(t, "GET", "/api/version", nil); resp.StatusCode != 200 {
		t.Fatal("token not refilled")
	}
}

type sseEvent struct {
	ID, Event, Data string
}

// readEvents parses the event stream until n events satisfy want.
func readEvents(t *testing.T, r *bufio.Reader, n int, want func(sseEvent) bool) []sseEvent {
	t.Helper()
	var out []sseEvent
	var cur sseEvent
	for len(out) < n {
		line, err := r.ReadString('\n')
		if err != nil {
			t.Fatalf("stream ended after %d events: %v", len(out), err)
		}
		line = strings.TrimRight(line, "\n")
		switch {
		case strings.HasPrefix(line, "id: "):
			cur.ID = line[4:]
		case strings.HasPrefix(line, "event: "):
			cur.Event = line[7:]
		case strings.HasPrefix(line, "data: "):
			cur.Data = line[6:]
		case line == "" && cur.Event != "":
			if want(cur) {
				out = append(out, cur)
			}
			cur = sseEvent{}
		}
	}
	return out
}

func openStream(ctx context.Context, t *testing.T, url string, hdr ...string) *bufio.Reader {
	t.Helper()
	req, _ := http.NewRequestWithContext(ctx, "GET", url, nil)
	req.Header.Set("Accept-Encoding", "gzip") // must be ignored for streams
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	resp, err := (&http.Transport{DisableCompression: true}).RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	if resp.Header.Get("Content-Type") != "text/event-stream" || resp.Header.Get("Content-Encoding") != "" {
		t.Fatalf("stream headers: %v", resp.Header)
	}
	return bufio.NewReader(resp.Body)
}

func TestServerSentEventsResume(t *testing.T) {
	f := start(t, Options{Heartbeat: 20 * time.Millisecond})
	ctx, cancel := context.WithCancel(context.Background())
	r := openStream(ctx, t, f.srv.URL+"/api/stream")
	hello := readEvents(t, r, 1, func(e sseEvent) bool { return e.Event == "hello" })
	if hello[0].ID != "0" {
		t.Fatalf("hello = %+v", hello[0])
	}
	readEvents(t, r, 1, func(e sseEvent) bool { return e.Event == "heartbeat" })
	f.feed(t, 4)
	got := readEvents(t, r, 2, func(e sseEvent) bool { return e.Event == "bucket" })
	var br engine.BucketResult
	if err := json.Unmarshal([]byte(got[0].Data), &br); err != nil || len(br.Points) != 6 {
		t.Fatalf("bucket payload: %v %s", err, got[0].Data)
	}
	cancel()

	// Resume after the first bucket: the second is replayed.
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	r2 := openStream(ctx2, t, f.srv.URL+"/api/stream", "Last-Event-ID", got[0].ID)
	replayed := readEvents(t, r2, 1, func(e sseEvent) bool { return e.Event == "bucket" })
	if replayed[0].ID != got[1].ID {
		t.Fatalf("resumed at id %s, want %s", replayed[0].ID, got[1].ID)
	}

	// A position the server cannot replay: the client is told to reset.
	ctx3, cancel3 := context.WithCancel(context.Background())
	defer cancel3()
	r3 := openStream(ctx3, t, f.srv.URL+"/api/stream?last_event_id=999999")
	if ev := readEvents(t, r3, 1, func(sseEvent) bool { return true }); ev[0].Event != "reset" {
		t.Fatalf("first event = %+v, want reset", ev[0])
	}
}

func TestMiddleware(t *testing.T) {
	static := http.FileServer(http.FS(fstest.MapFS{
		"index.html": {Data: []byte("<!doctype html><title>KPI Pulse</title>")},
		"app.js":     {Data: []byte("console.log(1)")},
	}))
	f := start(t, Options{Static: static, CORSOrigins: []string{"https://ops.example"}})

	resp, _ := f.do(t, "GET", "/healthz", nil, "X-Request-ID", "abc-123")
	if resp.Header.Get("X-Request-ID") != "abc-123" {
		t.Fatal("request ID not propagated")
	}
	resp, _ = f.do(t, "GET", "/healthz", nil, "X-Request-ID", "bad id")
	if id := resp.Header.Get("X-Request-ID"); len(id) != 16 {
		t.Fatalf("generated request ID = %q", id)
	}

	req, _ := http.NewRequest("GET", f.srv.URL+"/api/openapi.json", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	raw, err := (&http.Transport{DisableCompression: true}).RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Body.Close()
	if raw.Header.Get("Content-Encoding") != "gzip" {
		t.Fatalf("not gzipped: %v", raw.Header)
	}
	zr, err := gzip.NewReader(raw.Body)
	if err != nil {
		t.Fatal(err)
	}
	var spec map[string]any
	if err := json.NewDecoder(zr).Decode(&spec); err != nil || spec["openapi"] != "3.1.0" {
		t.Fatalf("gzipped spec: %v", err)
	}

	resp, _ = f.do(t, "OPTIONS", "/api/kpis", nil, "Origin", "https://ops.example", "Access-Control-Request-Method", "GET")
	if resp.StatusCode != 204 || resp.Header.Get("Access-Control-Allow-Origin") != "https://ops.example" {
		t.Fatalf("preflight: %s %v", resp.Status, resp.Header)
	}
	resp, _ = f.do(t, "GET", "/api/version", nil, "Origin", "https://evil.example")
	if resp.Header.Get("Access-Control-Allow-Origin") != "" {
		t.Fatal("CORS allowed an unknown origin")
	}

	if resp, b := f.do(t, "GET", "/", nil); resp.StatusCode != 200 || !bytes.Contains(b, []byte("KPI Pulse")) {
		t.Fatalf("dashboard: %s", resp.Status)
	}
	if resp, _ := f.do(t, "GET", "/assets/app.js", nil); resp.StatusCode != 200 {
		t.Fatalf("asset: %s", resp.Status)
	}
	resp, b := f.do(t, "GET", "/api/nothing", nil)
	if resp.StatusCode != 404 || !bytes.Contains(b, []byte(`"error"`)) {
		t.Fatalf("unknown api path: %s %s", resp.Status, b)
	}

	resp, b = f.do(t, "GET", "/metrics", nil)
	if resp.StatusCode != 200 || !bytes.Contains(b, []byte("kpipulse_windows_total")) {
		t.Fatalf("metrics: %s %s", resp.Status, b)
	}
	var ready map[string]any
	f.getJSON(t, "/readyz", &ready)
	if ready["status"] != "ready" {
		t.Fatalf("readyz = %v", ready)
	}
}

func TestRecoverMiddleware(t *testing.T) {
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	h := Chain(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("boom") }), RequestID(), Recover(log))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/x", nil))
	if rec.Code != 500 || !strings.Contains(rec.Body.String(), "internal error") || !strings.Contains(logs.String(), "boom") {
		t.Fatalf("recover: %d %s / %s", rec.Code, rec.Body, logs.String())
	}
}

func TestOpenAPICoversEveryRoute(t *testing.T) {
	var spec struct {
		Paths map[string]map[string]any `json:"paths"`
	}
	if err := json.Unmarshal(OpenAPI(), &spec); err != nil {
		t.Fatal(err)
	}
	routes := map[string]string{
		"/api/ingest": "post", "/api/kpis": "get", "/api/kpis/{name}": "get", "/api/anomalies": "get",
		"/api/incidents": "get", "/api/incidents/{id}": "get", "/api/incidents/{id}/ack": "post",
		"/api/incidents/{id}/notes": "post", "/api/incidents/{id}/feedback": "post",
		"/api/breakdown/{kpi}": "get", "/api/calibration": "get", "/api/stream": "get",
		"/api/openapi.json": "get", "/api/version": "get", "/metrics": "get", "/healthz": "get", "/readyz": "get",
	}
	for path, method := range routes {
		if _, ok := spec.Paths[path][method]; !ok {
			t.Errorf("openapi.json lacks %s %s", strings.ToUpper(method), path)
		}
	}
	if len(spec.Paths) != len(routes) {
		t.Errorf("openapi.json documents %d paths, server has %d", len(spec.Paths), len(routes))
	}
}

func TestGracefulShutdown(t *testing.T) {
	eng, _ := engine.New(engine.DefaultConfig(), 16)
	s := New(eng, Options{Logger: quiet, Heartbeat: time.Hour})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Serve(ctx, ln, 2*time.Second) }()
	url := "http://" + ln.Addr().String()

	r := openStream(context.Background(), t, url+"/api/stream")
	readEvents(t, r, 1, func(e sseEvent) bool { return e.Event == "hello" })
	began := time.Now()
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Serve: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("shutdown hung on an open event stream")
	}
	if d := time.Since(began); d > time.Second {
		t.Fatalf("shutdown took %v", d)
	}
	if _, err := io.ReadAll(r); err != nil && !strings.Contains(err.Error(), "EOF") {
		t.Fatalf("stream did not end cleanly: %v", err)
	}
	if resp, err := http.Get(url + "/healthz"); err == nil {
		resp.Body.Close()
		t.Fatal("server still accepting connections")
	}
}
