package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ritzjosh08-wq/kpipulse/internal/config"
	"github.com/ritzjosh08-wq/kpipulse/internal/model"
	"github.com/ritzjosh08-wq/kpipulse/internal/store"
)

var start = time.Date(2026, 3, 2, 0, 0, 0, 0, time.UTC)

// outage generates minutes of revenue split by region and channel plus
// checkout_errors; from outageAt on, eu/mobile revenue collapses and
// errors spike.
func outage(minutes, outageAt int) []model.Point {
	rng := rand.New(rand.NewPCG(1, 2))
	share := map[[2]string]float64{{"eu", "mobile"}: 0.2, {"eu", "web"}: 0.2, {"us", "mobile"}: 0.3, {"us", "web"}: 0.3}
	var pts []model.Point
	for m := 0; m < minutes; m++ {
		ts := start.Add(time.Duration(m) * time.Minute)
		base := 10000 * (1 + 0.2*math.Sin(2*math.Pi*float64(m)/1440))
		bad := m >= outageAt
		for k, sh := range share {
			v := base * sh * (1 + 0.02*rng.NormFloat64())
			if bad && k == [2]string{"eu", "mobile"} {
				v *= 0.05
			}
			pts = append(pts, model.Point{Metric: "revenue", TS: ts, Value: v, Dims: map[string]string{"region": k[0], "channel": k[1]}})
		}
		errs := 20 + 2*rng.NormFloat64()
		if bad {
			errs = 220
		}
		pts = append(pts, model.Point{Metric: "checkout_errors", TS: ts, Value: errs})
	}
	return pts
}

func startApp(t *testing.T, cfg config.Config) (*App, string, func()) {
	t.Helper()
	return startAppWith(t, cfg, AppOptions{Version: "test"})
}

func startAppWith(t *testing.T, cfg config.Config, o AppOptions) (*App, string, func()) {
	t.Helper()
	app, err := NewApp(cfg, o)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- app.Run(ctx, ln, RunOptions{Grace: 2 * time.Second}) }()
	return app, "http://" + ln.Addr().String(), func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("run: %v", err)
		}
	}
}

func getJSON(t *testing.T, url string, v any) {
	t.Helper()
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("GET %s: %s", url, resp.Status)
	}
	if err := json.NewDecoder(resp.Body).Decode(v); err != nil {
		t.Fatal(err)
	}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestEndToEndOutageAndRestart(t *testing.T) {
	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	cfg.Shards = 4
	cfg.Lateness = model.Duration(0)
	cfg.SnapshotEvery = model.Duration(time.Hour)
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	const minutes, outageAt = 420, 400
	pts := outage(minutes, outageAt)

	app, base, stop := startApp(t, cfg)
	ctx := context.Background()
	for _, p := range pts {
		if err := app.Pipe.SubmitWait(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	lastTS := start.Add((minutes - 2) * time.Minute)
	waitFor(t, "buckets to close", func() bool {
		i, ok := app.Store.Info("revenue")
		return ok && !i.Last.TS.Before(lastTS)
	})

	var incidents []model.Incident
	waitFor(t, "an incident with a root cause", func() bool {
		getJSON(t, base+"/api/incidents", &incidents)
		return len(incidents) > 0 && incidents[0].HasMetric("revenue") && incidents[0].RootCause != nil && len(incidents[0].RootCause.TopPath) > 0
	})
	var in model.Incident
	getJSON(t, base+"/api/incidents/"+incidents[0].ID, &in)
	rc := in.RootCause
	if rc == nil || rc.TopSegment() != "region=eu/channel=mobile" && rc.TopSegment() != "channel=mobile/region=eu" {
		t.Fatalf("root cause %+v", rc)
	}
	if !in.HasMetric("revenue") || !strings.Contains(rc.Summary, "revenue dropped") {
		t.Fatalf("incident %+v / %q", in.Metrics, rc.Summary)
	}
	foundErrors := false
	for _, c := range rc.Correlations {
		if c.Metric == "checkout_errors" && c.R < -0.5 {
			foundErrors = true
		}
	}
	if !foundErrors {
		t.Fatalf("checkout_errors not correlated: %+v", rc.Correlations)
	}
	first := in.Start
	if first.Before(start.Add(outageAt*time.Minute)) || first.After(start.Add((outageAt+3)*time.Minute)) {
		t.Fatalf("detected at %v, outage began %v", first, start.Add(outageAt*time.Minute))
	}
	var anomalies []model.Anomaly
	getJSON(t, base+"/api/anomalies?metric=revenue", &anomalies)
	for _, a := range anomalies {
		if a.TS.Before(start.Add(outageAt * time.Minute)) {
			t.Errorf("false positive before the outage: %+v", a)
		}
	}
	mresp, err := http.Get(base + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	mbody, _ := io.ReadAll(mresp.Body)
	mresp.Body.Close()
	for _, want := range []string{
		fmt.Sprintf("kpipulse_points_ingested_total %d\n", len(pts)),
		`kpipulse_anomalies_total{detector="ewma"}`,
		"kpipulse_pipeline_latency_seconds_count",
		"kpipulse_incidents_active 1\n",
		"go_goroutines",
	} {
		if !strings.Contains(string(mbody), want) {
			t.Errorf("/metrics lacks %q", want)
		}
	}
	resp, err := http.Post(base+"/api/incidents/"+in.ID+"/ack", "application/json", strings.NewReader(`{"by":"oncall"}`))
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("ack: %v %v", resp, err)
	}
	resp.Body.Close()
	stop()

	// Restart on the same data directory: series, anomalies, incidents and
	// detector baselines come back, and detection continues without warm-up.
	app2, base2, stop2 := startApp(t, cfg)
	defer stop2()
	var series model.Series
	getJSON(t, base2+"/api/kpis/revenue/series", &series)
	if len(series.Points) < minutes-2 {
		t.Fatalf("series after restart: %d points", len(series.Points))
	}
	var after model.Incident
	getJSON(t, base2+"/api/incidents/"+in.ID, &after)
	if after.State != model.StateAcknowledged || after.AckedBy != "oncall" {
		t.Fatalf("incident after restart: %s by %q", after.State, after.AckedBy)
	}
	// New points right away: the baseline is still the pre-outage level, so
	// a continuing outage is still anomalous on the first bucket.
	next := start.Add(minutes * time.Minute)
	for m := 0; m < 3; m++ {
		ts := next.Add(time.Duration(m) * time.Minute)
		for _, d := range [][2]string{{"eu", "mobile"}, {"eu", "web"}, {"us", "mobile"}, {"us", "web"}} {
			v := 2000.0
			if d == [2]string{"eu", "mobile"} {
				v = 100
			}
			app2.Pipe.SubmitWait(ctx, model.Point{Metric: "revenue", TS: ts, Value: v, Dims: map[string]string{"region": d[0], "channel": d[1]}})
		}
	}
	waitFor(t, "post-restart bucket", func() bool {
		i, _ := app2.Store.Info("revenue")
		return !i.Last.TS.Before(next)
	})
	s2, _ := app2.Store.Series("revenue", storeQuery(next))
	if len(s2.Points) == 0 || !s2.Points[0].Expected.Valid() || float64(s2.Points[0].Expected) < 9000 {
		t.Fatalf("expected after restart: %+v", s2.Points)
	}
	if !s2.Points[0].Anomaly {
		t.Fatalf("continuing outage not flagged after restart: %+v", s2.Points[0])
	}
}

func storeQuery(from time.Time) store.SeriesQuery { return store.SeriesQuery{From: from} }
