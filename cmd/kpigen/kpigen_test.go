package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ritzjosh08-wq/kpipulse/internal/ingest"
	"github.com/ritzjosh08-wq/kpipulse/internal/model"
)

var t0 = time.Date(2026, 3, 2, 0, 0, 0, 0, time.UTC)

func sum(pts []model.Point, metric string, match func(model.Point) bool) float64 {
	s := 0.0
	for _, p := range pts {
		if p.Metric == metric && (match == nil || match(p)) {
			s += p.Value
		}
	}
	return s
}

func euMobile(p model.Point) bool { return p.Dims["region"] == "EU" && p.Dims["channel"] == "mobile" }

func TestScenarios(t *testing.T) {
	at := t0.Add(12 * time.Hour)
	tests := []struct {
		scenario string
		check    func(t *testing.T, normal, incident []model.Point)
	}{
		{"none", func(t *testing.T, n, i []model.Point) {
			if r := sum(i, "revenue", nil) / sum(n, "revenue", nil); math.Abs(r-1) > 0.1 {
				t.Fatalf("revenue ratio %.2f without an incident", r)
			}
		}},
		{"payment-outage", func(t *testing.T, n, i []model.Point) {
			if r := sum(i, "revenue", euMobile) / sum(n, "revenue", euMobile); r > 0.1 {
				t.Fatalf("EU/mobile revenue ratio %.2f, want < 0.1", r)
			}
			other := func(p model.Point) bool { return !euMobile(p) }
			if r := sum(i, "revenue", other) / sum(n, "revenue", other); math.Abs(r-1) > 0.1 {
				t.Fatalf("other segments' revenue ratio %.2f, want ~1", r)
			}
			if e := sum(i, "checkout_errors", nil); e < 5*sum(n, "checkout_errors", nil) {
				t.Fatalf("checkout errors %v vs %v normal", e, sum(n, "checkout_errors", nil))
			}
		}},
		{"traffic-drop", func(t *testing.T, n, i []model.Point) {
			if r := sum(i, "sessions", nil) / sum(n, "sessions", nil); math.Abs(r-0.65) > 0.07 {
				t.Fatalf("sessions ratio %.2f, want ~0.65", r)
			}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.scenario, func(t *testing.T) {
			normal := NewGenerator(1, Scenarios[tt.scenario], time.Time{}, time.Time{}, 4).Points(at)
			incident := NewGenerator(1, Scenarios[tt.scenario], at.Add(-10*time.Minute), at.Add(time.Hour), 4).Points(at)
			tt.check(t, normal, incident)
		})
	}
}

func TestGeneratorShape(t *testing.T) {
	g := NewGenerator(7, Scenarios["none"], time.Time{}, time.Time{}, 3)
	pts := g.Points(t0)
	if want := 3 * (2*len(Segments) + 3); len(pts) != want {
		t.Fatalf("%d points, want %d", len(pts), want)
	}
	for _, p := range pts {
		if err := p.Validate(); err != nil || p.TS.Before(t0) || !p.TS.Before(t0.Add(time.Minute)) {
			t.Fatalf("point %+v: %v", p, err)
		}
	}
	again := NewGenerator(7, Scenarios["none"], time.Time{}, time.Time{}, 3).Points(t0)
	for i := range pts {
		if pts[i].Value != again[i].Value {
			t.Fatal("same seed, different data")
		}
	}
	// continuous across midnight: no step for the detectors to flag
	before, after := daily(t0.Add(-time.Minute))*weekly(t0.Add(-time.Minute)), daily(t0)*weekly(t0)
	if math.Abs(after/before-1) > 0.002 {
		t.Fatalf("step at midnight: %.4f -> %.4f", before, after)
	}
	// a busy evening beats the small hours
	night := sum(g.Points(t0.Add(4*time.Hour)), "revenue", nil)
	evening := sum(g.Points(t0.Add(20*time.Hour)), "revenue", nil)
	if evening < 1.5*night {
		t.Fatalf("no daily cycle: night %.0f evening %.0f", night, evening)
	}
	tests := []struct {
		at     time.Duration
		active bool
		ramp   float64
	}{
		{-time.Minute, false, 0}, {0, true, 1.0 / 3}, {2 * time.Minute, true, 1}, {10 * time.Minute, false, 0},
	}
	g = NewGenerator(1, Scenarios["payment-outage"], t0, t0.Add(10*time.Minute), 1)
	for _, tt := range tests {
		on, ramp := g.Active(t0.Add(tt.at))
		if on != tt.active || math.Abs(ramp-tt.ramp) > 1e-9 {
			t.Fatalf("at %v: active %v ramp %v", tt.at, on, ramp)
		}
	}
}

// The files kpigen writes are read back by kpipulse's own parsers.
func TestOutputFormatsRoundTrip(t *testing.T) {
	tests := []struct {
		mode string
		read func(r io.Reader, sub ingest.Submitter) (int, error)
	}{
		{"csv", func(r io.Reader, sub ingest.Submitter) (int, error) {
			st, err := ingest.ReplayCSV(context.Background(), r, 0, sub)
			return st.Rows, err
		}},
		{"ndjson", func(r io.Reader, sub ingest.Submitter) (int, error) {
			n := 0
			err := ingest.DecodeNDJSON(r, func(p model.Point) error { n++; return sub.Submit(p) }, func(e *ingest.LineError) { t.Errorf("bad line: %v", e) })
			return n, err
		}},
	}
	for _, tt := range tests {
		t.Run(tt.mode, func(t *testing.T) {
			var buf bytes.Buffer
			o := options{mode: tt.mode, seed: 3, backfill: 30 * time.Minute, duration: 30 * time.Minute, perBucket: 2,
				scenario: Scenarios["payment-outage"], incidentAt: 10 * time.Minute, incidentFor: 5 * time.Minute, now: t0}
			n, err := writeFile(&buf, o)
			if err != nil || n != 60*2*(2*len(Segments)+3) {
				t.Fatalf("wrote %d: %v", n, err)
			}
			sub := &collect{}
			got, err := tt.read(&buf, sub)
			if err != nil || got != n || len(sub.pts) != n {
				t.Fatalf("read %d of %d (%d submitted): %v", got, n, len(sub.pts), err)
			}
			// the incident is in the file
			in := func(p model.Point) bool {
				return euMobile(p) && !p.TS.Before(t0.Add(12*time.Minute)) && p.TS.Before(t0.Add(15*time.Minute))
			}
			before := func(p model.Point) bool {
				return euMobile(p) && p.TS.Before(t0) && !p.TS.Before(t0.Add(-3*time.Minute))
			}
			if r := sum(sub.pts, "revenue", in) / sum(sub.pts, "revenue", before); r > 0.15 {
				t.Fatalf("incident missing from %s output: ratio %.2f", tt.mode, r)
			}
		})
	}
}

type collect struct {
	mu  sync.Mutex
	pts []model.Point
}

func (c *collect) Submit(p model.Point) error {
	c.mu.Lock()
	c.pts = append(c.pts, p)
	c.mu.Unlock()
	return nil
}
func (c *collect) SubmitWait(_ context.Context, p model.Point) error { return c.Submit(p) }

func TestAppendNDJSON(t *testing.T) {
	tests := []model.Point{
		{Metric: "revenue", TS: t0, Value: 12.5, Dims: map[string]string{"region": "EU", "channel": "mobile"}},
		{Metric: `we"ird`, TS: t0.Add(1500 * time.Millisecond), Value: -1e-9},
		{Metric: "x", TS: t0, Value: 0, Dims: map[string]string{"k": "ü\n"}},
	}
	for _, p := range tests {
		t.Run(p.Metric, func(t *testing.T) {
			line := AppendNDJSON(nil, p)
			got, err := ingest.ParsePoint(bytes.TrimSpace(line))
			if err != nil || got.Metric != p.Metric || !got.TS.Equal(p.TS) || got.Value != p.Value || len(got.Dims) != len(p.Dims) {
				t.Fatalf("%s -> %+v, %v", line, got, err)
			}
			for k, v := range p.Dims {
				if got.Dims[k] != v {
					t.Fatalf("dim %s = %q", k, got.Dims[k])
				}
			}
		})
	}
}

// fakeServer imitates kpipulse's ingest endpoint with a queue that
// refuses the tail of a batch once full, and a stream of closed buckets.
type fakeServer struct {
	mu       sync.Mutex
	got      int
	capacity atomic.Int64 // points accepted per request before refusing (<=0: unlimited)
	refusals atomic.Int64 // requests left that hit the limit
	bucket   time.Duration
	lateness time.Duration
}

func (f *fakeServer) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {})
	mux.HandleFunc("GET /api/kpis", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"bucket":%q,"metrics":[]}`, f.bucket.String())
	})
	mux.HandleFunc("POST /api/ingest", func(w http.ResponseWriter, r *http.Request) {
		n := 0
		if err := ingest.DecodeNDJSON(r.Body, func(model.Point) error { n++; return nil }, nil); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		accepted, status := n, http.StatusAccepted
		if c := f.capacity.Load(); c > 0 && int64(n) > c && f.refusals.Add(-1) >= 0 {
			accepted, status = int(c), http.StatusServiceUnavailable
		}
		f.mu.Lock()
		f.got += accepted
		f.mu.Unlock()
		w.WriteHeader(status)
		json.NewEncoder(w).Encode(map[string]int{"accepted": accepted, "dropped": n - accepted})
	})
	mux.HandleFunc("GET /api/stream", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		w.(http.Flusher).Flush()
		tick := time.NewTicker(20 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-r.Context().Done():
				return
			case now := <-tick.C:
				// a bucket that became closable 5ms ago
				ts := now.Add(-f.bucket - f.lateness - 5*time.Millisecond)
				fmt.Fprintf(w, "event: point\ndata: {\"metric\":\"load_00\",\"point\":{\"ts\":%q}}\n\n", ts.Format(time.RFC3339Nano))
				fmt.Fprintf(w, "event: point\ndata: {\"metric\":\"revenue\",\"point\":{\"ts\":%q}}\n\n", ts.Format(time.RFC3339Nano))
				w.(http.Flusher).Flush()
			}
		}
	})
	mux.HandleFunc("GET /metrics", func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "# TYPE x histogram\n"+
			"kpipulse_pipeline_latency_seconds_bucket{le=\"0.5\"} 0\n"+
			"kpipulse_pipeline_latency_seconds_bucket{le=\"1\"} 50\n"+
			"kpipulse_pipeline_latency_seconds_bucket{le=\"2.5\"} 100\n"+
			"kpipulse_pipeline_latency_seconds_bucket{le=\"+Inf\"} 100\n"+
			"kpipulse_points_ingested_total 1234\n")
	})
	return mux
}

func TestSenderResendsDroppedTail(t *testing.T) {
	f := &fakeServer{bucket: time.Second}
	f.capacity.Store(3)
	f.refusals.Store(2)
	srv := httptest.NewServer(f.handler())
	defer srv.Close()
	s := &Sender{URL: srv.URL, Client: srv.Client(), Retry: true}
	pts := NewGenerator(1, Scenarios["none"], time.Time{}, time.Time{}, 1).Points(t0) // 15 points
	if err := s.Send(context.Background(), pts); err != nil {
		t.Fatal(err)
	}
	// 15 → 3 accepted, 12 resent → 3 accepted, 9 resent → all accepted
	if f.got != len(pts) || s.Accepted.Load() != uint64(len(pts)) || s.Dropped.Load() != 12+9 || s.Requests.Load() != 3 {
		t.Fatalf("server got %d, accepted %d, dropped %d, requests %d", f.got, s.Accepted.Load(), s.Dropped.Load(), s.Requests.Load())
	}
	// without Retry the drops are only counted
	f.capacity.Store(5)
	f.refusals.Store(1)
	s2 := &Sender{URL: srv.URL, Client: srv.Client()}
	if err := s2.Send(context.Background(), pts); err != nil || s2.Accepted.Load() != 5 || s2.Dropped.Load() != 10 {
		t.Fatalf("no-retry: accepted %d dropped %d %v", s2.Accepted.Load(), s2.Dropped.Load(), err)
	}
}

func TestRunLoad(t *testing.T) {
	f := &fakeServer{bucket: time.Second, lateness: 200 * time.Millisecond}
	srv := httptest.NewServer(f.handler())
	defer srv.Close()
	rep, err := RunLoad(context.Background(), LoadOptions{URL: srv.URL, Rate: 20000, Duration: 600 * time.Millisecond,
		Metrics: 4, Segments: 2, Workers: 2, Batch: 500, Lateness: 200 * time.Millisecond, Client: srv.Client()}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Sent < 10000 || rep.Accepted != rep.Sent || rep.Dropped != 0 || rep.Bucket != time.Second {
		t.Fatalf("report %+v", rep)
	}
	if rep.Buckets == 0 || rep.P50 < 4*time.Millisecond || rep.P50 > 200*time.Millisecond || rep.P99 < rep.P50 || rep.Max < rep.P99 {
		t.Fatalf("latencies: %d buckets p50 %v p99 %v max %v", rep.Buckets, rep.P50, rep.P99, rep.Max)
	}
	if math.Abs(rep.ServerP50-1) > 1e-9 || rep.ServerIngested != 1234 {
		t.Fatalf("server p50 %v ingested %v", rep.ServerP50, rep.ServerIngested)
	}
	var out bytes.Buffer
	printReport(&out, LoadOptions{Rate: 20000, Metrics: 4, Lateness: time.Second}, rep)
	for _, want := range []string{"throughput", "detection latency p99", "server: points ingested"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("report lacks %q:\n%s", want, out.String())
		}
	}
}

func TestHistQuantile(t *testing.T) {
	m, _ := parseExposition(strings.NewReader("# HELP h x\nh_bucket{le=\"1\"} 2\nh_bucket{le=\"2\"} 4\nh_bucket{le=\"+Inf\"} 5\nh_sum 9\nother 3\n"))
	tests := []struct {
		q    float64
		want float64
	}{
		{0.2, 0.5}, {0.4, 1}, {0.6, 1.5}, {0.99, 2},
	}
	for _, tt := range tests {
		if got := histQuantile(m, "h", tt.q); math.Abs(got-tt.want) > 1e-9 {
			t.Errorf("q%.2f = %v, want %v", tt.q, got, tt.want)
		}
	}
	if !math.IsNaN(histQuantile(m, "missing", 0.5)) || m["other"] != 3 {
		t.Fatal("missing histogram")
	}
}

func TestLiveMode(t *testing.T) {
	f := &fakeServer{bucket: time.Minute}
	srv := httptest.NewServer(f.handler())
	defer srv.Close()
	var log bytes.Buffer
	err := run(context.Background(), []string{"-mode", "live", "-target", srv.URL, "-backfill", "2h", "-duration", "30m",
		"-speed", "100000", "-incident-at", "5m", "-incident-for", "10m", "-per-bucket", "1", "-now", t0.Format(time.RFC3339)}, io.Discard, &log)
	if err != nil {
		t.Fatal(err)
	}
	per := 2*len(Segments) + 3
	if want := (120 + 30) * per; f.got != want {
		t.Fatalf("server got %d points, want %d\n%s", f.got, want, log.String())
	}
	for _, want := range []string{"backfill done", "00:05  incident payment-outage starts", "00:15  incident payment-outage ends", "done:"} {
		if !strings.Contains(log.String(), want) {
			t.Fatalf("log lacks %q:\n%s", want, log.String())
		}
	}
}

func TestParseFlags(t *testing.T) {
	tests := []struct {
		args []string
		err  string
	}{
		{[]string{"-mode", "csv"}, ""},
		{[]string{"-mode", "load", "-rate", "10"}, ""},
		{[]string{"-mode", "nope"}, "unknown -mode"},
		{[]string{"-scenario", "meteor"}, "unknown scenario"},
		{[]string{"-mode", "load", "-workers", "0"}, "must be positive"},
		{[]string{"-speed", "0"}, "-speed"},
		{[]string{"-now", "yesterday"}, "-now"},
	}
	for _, tt := range tests {
		t.Run(strings.Join(tt.args, " "), func(t *testing.T) {
			o, err := parseFlags(tt.args, io.Discard)
			if tt.err == "" && err != nil || tt.err != "" && (err == nil || !strings.Contains(err.Error(), tt.err)) {
				t.Fatalf("err %v, want %q", err, tt.err)
			}
			if err == nil && o.mode == "load" && o.duration != 30*time.Second {
				t.Fatalf("load default duration %v", o.duration)
			}
		})
	}
}
