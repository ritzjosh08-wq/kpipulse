package detect

import (
	"math"
	"math/rand"
	"testing"
	"time"

	"github.com/ritzjosh08-wq/kpipulse/internal/config"
	"github.com/ritzjosh08-wq/kpipulse/internal/ingest"
	"github.com/ritzjosh08-wq/kpipulse/internal/window"
)

func TestProcessor(t *testing.T) {
	cfg := config.Default()
	cfg.Detectors.Default = []string{config.DetectorEWMA, config.DetectorRobustZ}
	segs := []string{"channel=mobile,region=eu", "channel=web,region=eu", "channel=web,region=us"}
	shares := []float64{0.2, 0.3, 0.5}
	now := start.Add(1000 * time.Hour)
	p := NewProcessor(cfg, nil, func() time.Time { return now })
	r := rand.New(rand.NewSource(1))
	var results []Result
	emit := func(res Result) { results = append(results, res) }
	const minutes = 120
	outage := 100
	for m := 0; m < minutes; m++ {
		for s, seg := range segs {
			for k := 0; k < 10; k++ { // ten points per segment per minute
				v := 100*shares[s] + r.NormFloat64()
				if m >= outage && m < outage+3 && s == 0 {
					v = 0 // EU mobile revenue collapses
				}
				ts := start.Add(time.Duration(m)*time.Minute + time.Duration(k)*5*time.Second).UnixNano()
				p.Process(ingest.Item{Metric: "revenue", TS: ts, Value: v, Seg: seg, Recv: now.Add(-time.Second).UnixNano()}, ts-int64(time.Minute), emit)
			}
		}
	}
	p.Flush(emit)
	if len(results) != minutes {
		t.Fatalf("%d results, want %d", len(results), minutes)
	}
	var anomalies []Result
	for i, res := range results {
		if !res.Point.TS.Equal(start.Add(time.Duration(i) * time.Minute)) {
			t.Fatalf("result %d at %v", i, res.Point.TS)
		}
		if res.Point.Count != 30 || len(res.Point.Detectors) != 2 {
			t.Fatalf("point %+v", res.Point)
		}
		if res.Latency != time.Second {
			t.Fatalf("latency %v", res.Latency)
		}
		if res.Anomaly != nil {
			anomalies = append(anomalies, res)
		} else if res.Bucket != nil {
			t.Fatal("normal result carries a bucket")
		}
	}
	if len(anomalies) == 0 || !anomalies[0].Point.TS.Equal(start.Add(time.Duration(outage)*time.Minute)) {
		t.Fatalf("anomalies at %v", anomalies)
	}
	a := anomalies[0]
	if a.Anomaly.Score >= 0 || a.Bucket == nil || len(a.Baseline) != 3 {
		t.Fatalf("anomaly %+v baseline %v", a.Anomaly, a.Baseline)
	}
	// expected EU mobile ≈ 20% of the expected total; actual ≈ 0
	eu := a.Baseline["channel=mobile,region=eu"]
	if got := eu.Sum / a.Anomaly.Expected; math.Abs(got-0.2) > 0.02 {
		t.Fatalf("expected share of EU mobile = %.3f, want 0.2", got)
	}
	if a.Bucket.Segs["channel=mobile,region=eu"].Sum != 0 {
		t.Fatal("actual EU mobile should be 0")
	}
	window.Release(a.Bucket)
	if got := p.Metrics(); len(got) != 1 || got[0] != "revenue" {
		t.Fatalf("metrics %v", got)
	}
}

func TestProcessorGapsAvgAndOverflow(t *testing.T) {
	cfg := config.Default()
	p := NewProcessor(cfg, nil, nil)
	var results []Result
	emit := func(r Result) { results = append(results, r) }
	ts := start.UnixNano()
	p.Process(ingest.Item{Metric: "p95_latency_ms", TS: ts, Value: 100}, ts, emit)
	p.Process(ingest.Item{Metric: "revenue", TS: ts, Value: 5}, ts, emit)
	p.Advance(ts+int64(3*time.Minute), emit)
	// two metrics × three buckets (one real, two empty)
	if len(results) != 6 {
		t.Fatalf("%d results", len(results))
	}
	for _, r := range results {
		empty := !r.Point.TS.Equal(start)
		switch {
		case r.Metric == "p95_latency_ms" && empty && r.Point.Value.Valid():
			t.Fatal("empty avg bucket should be NaN (no data)")
		case r.Metric == "revenue" && empty && float64(r.Point.Value) != 0:
			t.Fatal("empty sum bucket should be 0")
		case empty && r.Latency != 0:
			t.Fatal("gap bucket has latency")
		}
	}
	p.Process(ingest.Item{Metric: "revenue", TS: ts, Value: 5}, ts, emit)
	if p.Refused.Load() != 1 {
		t.Fatalf("refused = %d", p.Refused.Load())
	}
	for i := 0; i < MaxMetricsPerShard; i++ {
		p.metrics[string(rune(i+1000))] = &metricState{bucketer: window.NewBucketer(time.Minute)}
	}
	p.Process(ingest.Item{Metric: "one-too-many", TS: ts}, ts, emit)
	if p.Overflow.Load() != 1 {
		t.Fatalf("overflow = %d", p.Overflow.Load())
	}
}

func BenchmarkProcessor(b *testing.B) {
	cfg := config.Default()
	p := NewProcessor(cfg, nil, nil)
	segs := []string{"channel=mobile,region=eu", "channel=web,region=eu", "channel=web,region=us", "channel=app,region=apac"}
	emit := func(r Result) {
		if r.Bucket != nil {
			window.Release(r.Bucket)
		}
	}
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		ts := start.UnixNano() + int64(i)*int64(10*time.Millisecond) // 6000 points per bucket
		p.Process(ingest.Item{Metric: "revenue", TS: ts, Value: float64(i % 100), Seg: segs[i%4]}, ts-int64(time.Minute), emit)
	}
}
