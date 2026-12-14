package eval

import (
	"context"
	"fmt"
	"math"
	"sort"
	"time"

	"github.com/ritzjosh08-wq/kpipulse/internal/alert"
	"github.com/ritzjosh08-wq/kpipulse/internal/config"
	"github.com/ritzjosh08-wq/kpipulse/internal/detect"
	"github.com/ritzjosh08-wq/kpipulse/internal/ingest"
	"github.com/ritzjosh08-wq/kpipulse/internal/model"
	"github.com/ritzjosh08-wq/kpipulse/internal/rootcause"
	"github.com/ritzjosh08-wq/kpipulse/internal/window"
)

// Config returns the server's default configuration narrowed to the
// dataset's metrics, which is what every evaluation replays through.
func Config() config.Config {
	cfg := config.Default()
	var ms []config.MetricConfig
	for _, m := range cfg.Metrics {
		for _, want := range Metrics {
			if m.Name == want {
				m.Related = Metrics
				ms = append(ms, m)
			}
		}
	}
	cfg.Metrics = ms
	cfg.Lateness = model.Duration(0)
	cfg.Shards = len(Metrics)
	cfg.Bucket = model.Duration(Step)
	return cfg
}

// DetectorScore is one detector's view of a bucket.
type DetectorScore struct {
	Score float64 // signed; NaN while warming up
	Fired bool
}

// Bucket is one closed bucket of one metric as the pipeline scored it.
type Bucket struct {
	TS       time.Time
	Value    float64
	Expected float64
	Fired    bool            // the ensemble's verdict
	Dets     []DetectorScore // in Replayed.Detectors order
}

// Replayed is everything a replay of one dataset produced.
type Replayed struct {
	Detectors []string            // detector names, in ensemble order
	Series    map[string][]Bucket // per metric, by time
	Incidents []model.Incident    // as the alert manager left them
}

// Replay feeds rows (sorted by time) through the real pipeline: sharded
// ingest, bucketing and the detector ensemble, then root cause and the
// alert manager in bucket order. Anomalies before mutedUntil (the warm-up
// day) are not turned into incidents, as with the demo's generated history.
func Replay(ctx context.Context, cfg config.Config, rows []Row, mutedUntil time.Time) (*Replayed, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	type held struct {
		res detect.Result
		idx int // position in Series
	}
	out := &Replayed{Series: map[string][]Bucket{}}
	results := map[string][]detect.Result{} // anomalous results keep their segments for root cause
	pipe := ingest.New(ingest.Options{Shards: cfg.Shards, QueueSize: 1 << 16, Lateness: cfg.Lateness.D()},
		func(int) ingest.Processor[detect.Result] { return detect.NewProcessor(cfg, nil, nil) },
		func(r detect.Result) {
			p := r.Point
			b := Bucket{TS: p.TS, Value: float64(p.Value), Expected: float64(p.Expected), Fired: r.Anomaly != nil}
			if out.Detectors == nil && len(p.Detectors) > 0 {
				for _, d := range p.Detectors {
					out.Detectors = append(out.Detectors, d.Name)
				}
			}
			for _, d := range p.Detectors {
				s := float64(d.Score)
				if !d.Warm {
					s = math.NaN()
				}
				b.Dets = append(b.Dets, DetectorScore{Score: s, Fired: d.Fired})
			}
			out.Series[r.Metric] = append(out.Series[r.Metric], b)
			if r.Anomaly != nil {
				results[r.Metric] = append(results[r.Metric], r)
			}
		})
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	go pipe.Run(runCtx)
	dims := map[[3]string]map[string]string{}
	for _, r := range rows {
		k := [3]string{r.Region, r.Channel, r.Device}
		d := dims[k]
		if d == nil {
			d = map[string]string{"region": r.Region, "channel": r.Channel, "device": r.Device}
			dims[k] = d
		}
		if err := pipe.SubmitWait(ctx, model.Point{Metric: r.Metric, TS: r.TS, Value: r.Value, Dims: d}); err != nil {
			return nil, err
		}
	}
	pipe.Close()
	select {
	case <-pipe.Done():
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if st := pipe.Stats(); st.Invalid.Load()+st.Late.Load()+st.Dropped.Load() > 0 {
		return nil, fmt.Errorf("pipeline rejected points: %d invalid, %d late, %d dropped", st.Invalid.Load(), st.Late.Load(), st.Dropped.Load())
	}

	// Root cause and alerting in bucket order across metrics, with the
	// residual history the server's store would hold.
	step := cfg.Bucket.D()
	var t0 time.Time
	for _, s := range out.Series {
		if len(s) > 0 && (t0.IsZero() || s[0].TS.Before(t0)) {
			t0 = s[0].TS
		}
	}
	resid := map[string][]float64{}
	n := 0
	for m, s := range out.Series {
		for _, b := range s {
			i := int(b.TS.Sub(t0) / step)
			for len(resid[m]) <= i {
				resid[m] = append(resid[m], math.NaN())
			}
			resid[m][i] = b.Value - b.Expected
			n = max(n, i+1)
		}
	}
	history := func(metric string, i int) []float64 {
		w := cfg.RootCause.Window
		h := make([]float64, w)
		for j := range h {
			k := i - (w - 1) + j
			h[j] = math.NaN()
			if k >= 0 && k < len(resid[metric]) {
				h[j] = resid[metric][k]
			}
		}
		return h
	}
	var now time.Time
	mgr := alert.NewManager(cfg.Alerts, alert.Options{Step: step, Now: func() time.Time { return now }})
	pending := map[string]int{} // next anomalous result per metric
	metrics := make([]string, 0, len(out.Series))
	for m := range out.Series {
		metrics = append(metrics, m)
	}
	sort.Strings(metrics)
	pos := map[string]int{}
	for i := 0; i < n; i++ {
		ts := t0.Add(time.Duration(i) * step)
		now = ts.Add(step)
		for _, m := range metrics {
			s := out.Series[m]
			if pos[m] >= len(s) || !s[pos[m]].TS.Equal(ts) {
				continue
			}
			b := s[pos[m]]
			pos[m]++
			if !b.Fired {
				mgr.Observe(m, ts, nil, nil)
				continue
			}
			r := results[m][pending[m]]
			pending[m]++
			if ts.Before(mutedUntil) {
				window.Release(r.Bucket)
				mgr.Observe(m, ts, nil, nil)
				continue
			}
			mc := cfg.Metric(m)
			in := rootcause.Input{Metric: m, Unit: mc.Unit, TS: ts, Step: step, Agg: r.Agg,
				Actual: r.Anomaly.Value, Expected: r.Anomaly.Expected, Baseline: r.Baseline,
				Target: history(m, i), Residuals: true}
			if r.Bucket != nil {
				in.Segments = r.Bucket.Segs
			}
			for _, rel := range mc.Related {
				if rel != m {
					in.Related = append(in.Related, rootcause.History{Metric: rel, Values: history(rel, i)})
				}
			}
			rep := rootcause.Analyze(in, rootcause.Options{MaxDepth: cfg.RootCause.MaxDepth, MaxSegments: cfg.RootCause.MaxSegments, MaxLag: cfg.RootCause.MaxLag})
			window.Release(r.Bucket)
			mgr.Observe(m, ts, r.Anomaly, &rep)
		}
	}
	out.Incidents = mgr.List("", 0)
	return out, nil
}
