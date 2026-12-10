package api

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ritzjosh08-wq/kpipulse/internal/engine"
	"github.com/ritzjosh08-wq/kpipulse/internal/model"
	"github.com/ritzjosh08-wq/kpipulse/internal/sim"
	"github.com/ritzjosh08-wq/kpipulse/web"
)

var quiet = slog.New(slog.NewTextHandler(io.Discard, nil))

// newTestServer starts an engine and an httptest server around it.
func newTestServer(t *testing.T, queue int, run bool) (*engine.Engine, *httptest.Server) {
	t.Helper()
	eng, err := engine.New(engine.DefaultConfig(), queue)
	if err != nil {
		t.Fatal(err)
	}
	if run {
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { eng.Run(ctx); close(done) }()
		t.Cleanup(func() { cancel(); <-done })
	}
	srv := httptest.NewServer(New(eng, Options{Static: web.Handler(), Logger: quiet, Heartbeat: 50 * time.Millisecond}))
	t.Cleanup(srv.Close)
	return eng, srv
}

func ndjson(t *testing.T, minutes int) string {
	t.Helper()
	g := sim.New(sim.Config{Seed: 3})
	var b strings.Builder
	enc := json.NewEncoder(&b)
	for g.Minute() < minutes {
		for _, e := range g.Next() {
			enc.Encode(e)
		}
	}
	return b.String()
}

func post(t *testing.T, url, body string) (*http.Response, IngestResponse) {
	t.Helper()
	resp, err := http.Post(url+"/api/ingest", "application/x-ndjson", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out IngestResponse
	json.NewDecoder(resp.Body).Decode(&out)
	return resp, out
}

func getJSON(t *testing.T, url string, v any) {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s: %s", url, resp.Status)
	}
	if err := json.NewDecoder(resp.Body).Decode(v); err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
}

func TestIngestNDJSONThenQuery(t *testing.T) {
	eng, srv := newTestServer(t, 100000, true)
	resp, out := post(t, srv.URL, ndjson(t, 30))
	if resp.StatusCode != http.StatusAccepted || out.Accepted != 30*36 || out.Rejected != 0 {
		t.Fatalf("ingest: %s %+v", resp.Status, out)
	}
	deadline := time.Now().Add(5 * time.Second)
	for eng.Metrics.Windows.Load() < 29 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	var kpis []model.KPISeries
	getJSON(t, srv.URL+"/api/kpis?points=10", &kpis)
	if len(kpis) != 5 || kpis[0].Name != "sessions" || len(kpis[0].Points) != 10 {
		t.Fatalf("kpis: %d series, first %q with %d points", len(kpis), kpis[0].Name, len(kpis[0].Points))
	}
	if v := float64(kpis[0].Points[9].Value); v < 5000 || v > 15000 {
		t.Fatalf("latest sessions = %v", v)
	}
	var anomalies []engine.Anomaly
	getJSON(t, srv.URL+"/api/anomalies?limit=5", &anomalies)
	var incidents []engine.Incident
	getJSON(t, srv.URL+"/api/incidents", &incidents)
	var health map[string]any
	getJSON(t, srv.URL+"/healthz", &health)
	if health["status"] != "ok" {
		t.Fatalf("healthz = %v", health)
	}
}

func TestIngestJSONArrayAndBadInput(t *testing.T) {
	_, srv := newTestServer(t, 1000, true)
	resp, out := post(t, srv.URL, `[{"dims":{"device":"ios"},"measures":{"sessions":3}},
		{"ts":"2026-01-05T00:00:00Z","measures":{"sessions":4}}]`)
	if resp.StatusCode != http.StatusAccepted || out.Accepted != 2 {
		t.Fatalf("array ingest: %s %+v", resp.Status, out)
	}
	for _, body := range []string{"", "{not json}", `[{"ts":"yesterday"}]`, `{"measures":{"x":1}}` + "\n{oops"} {
		resp, out := post(t, srv.URL, body)
		if resp.StatusCode != http.StatusBadRequest || out.Error == "" {
			t.Errorf("body %q: %s %+v, want 400 with error", body, resp.Status, out)
		}
	}
	resp, err := http.Get(srv.URL + "/api/ingest")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("GET /api/ingest = %s", resp.Status)
	}
}

func TestMissingTimestampUsesNow(t *testing.T) {
	eng, err := engine.New(engine.DefaultConfig(), 10)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	h := New(eng, Options{Logger: quiet, Now: func() time.Time { return now }})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", "/api/ingest", strings.NewReader(`{"measures":{"sessions":1}}`)))
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status %d", rec.Code)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	eng.Run(ctx) // cancelled context: drains the queue, flushes, returns
	if got := eng.Metrics.LastBucket.Load(); got != now.Unix() {
		t.Fatalf("event bucketed at %v, want %v", time.Unix(got, 0).UTC(), now)
	}
}

func TestBackpressure(t *testing.T) {
	_, srv := newTestServer(t, 5, false) // engine not running: queue fills up
	resp, out := post(t, srv.URL, ndjson(t, 1))
	if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get("Retry-After") == "" || out.Accepted != 5 {
		t.Fatalf("backpressure: %s retry=%q %+v", resp.Status, resp.Header.Get("Retry-After"), out)
	}
}

func TestBodyTooLarge(t *testing.T) {
	_, srv := newTestServer(t, 10, false)
	big := "[" + strings.Repeat(" ", MaxBodyBytes+10) + "]"
	resp, _ := post(t, srv.URL, big)
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("status %s, want 413", resp.Status)
	}
}

func TestMetricsAndDashboard(t *testing.T) {
	_, srv := newTestServer(t, 10, true)
	resp, err := http.Get(srv.URL + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(body), "kpipulse_events_ingested_total") || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/plain") {
		t.Fatalf("metrics: %s\n%s", resp.Header.Get("Content-Type"), body)
	}
	resp, err = http.Get(srv.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "<title>KPI Pulse</title>") {
		t.Fatalf("dashboard: %s", resp.Status)
	}
}

func TestServerSentEvents(t *testing.T) {
	eng, srv := newTestServer(t, 100000, true)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", srv.URL+"/api/stream", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("content type %q", ct)
	}
	for eng.Hub.Subscribers() == 0 {
		time.Sleep(time.Millisecond)
	}
	post(t, srv.URL, ndjson(t, 3))

	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	seen := map[string]bool{}
	var event string
	for sc.Scan() && !(seen["bucket"] && seen["heartbeat"]) {
		line := sc.Text()
		if strings.HasPrefix(line, "event: ") {
			event = strings.TrimPrefix(line, "event: ")
		}
		if strings.HasPrefix(line, "data: ") && event == "bucket" {
			var br engine.BucketResult
			if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &br); err != nil || len(br.Points) != 5 {
				t.Fatalf("bad bucket payload: %v %s", err, line)
			}
		}
		if event != "" {
			seen[event] = true
		}
	}
	if !seen["bucket"] || !seen["heartbeat"] {
		t.Fatalf("events seen: %v (scan err %v)", seen, sc.Err())
	}
}
