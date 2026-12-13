package detect

import (
	"log/slog"
	"math"
	"sync/atomic"
	"time"

	"github.com/ritzjosh08-wq/kpipulse/internal/config"
	"github.com/ritzjosh08-wq/kpipulse/internal/ingest"
	"github.com/ritzjosh08-wq/kpipulse/internal/model"
	"github.com/ritzjosh08-wq/kpipulse/internal/window"
)

// MaxMetricsPerShard bounds the metrics one shard will track; points for
// further new metrics are dropped and counted.
const MaxMetricsPerShard = 5000

// Result is what a shard emits for every closed bucket of every metric.
type Result struct {
	Metric  string
	Agg     window.AggKind
	Point   model.SeriesPoint
	Anomaly *model.Anomaly // nil unless the ensemble fired
	// Bucket carries the per-segment aggregates of an anomalous bucket (nil
	// otherwise). The receiver owns it and must call window.Release.
	Bucket *window.Bucket
	// Baseline holds the expected per-segment values of an anomalous
	// bucket, learned from recent normal buckets (nil otherwise).
	Baseline map[string]window.Stat
	// Latency is the wall time from receiving the bucket's newest point to
	// emitting the result; 0 for gap-filled buckets.
	Latency time.Duration
}

// metricState is everything a shard keeps per metric.
type metricState struct {
	name     string
	agg      window.AggKind
	bucketer *window.Bucketer
	ens      *Ensemble
	base     *SegmentBaseline
}

// Processor runs bucketing and detection for the metrics routed to one
// shard. It implements ingest.Processor[Result] and is only ever used from
// its shard's goroutine.
type Processor struct {
	cfg     config.Config
	step    time.Duration
	metrics map[string]*metricState
	now     func() time.Time
	log     *slog.Logger
	// Counters, safe to read from other goroutines.
	Overflow atomic.Uint64 // points dropped because of MaxMetricsPerShard
	Refused  atomic.Uint64 // points for buckets that were already emitted
}

// NewProcessor returns a processor for one shard.
func NewProcessor(cfg config.Config, log *slog.Logger, now func() time.Time) *Processor {
	if now == nil {
		now = time.Now
	}
	if log == nil {
		log = slog.New(slog.NewTextHandler(discardWriter{}, nil))
	}
	return &Processor{cfg: cfg, step: cfg.Bucket.D(), metrics: map[string]*metricState{}, now: now, log: log}
}

type discardWriter struct{}

func (discardWriter) Write(b []byte) (int, error) { return len(b), nil }

func (p *Processor) state(name string) *metricState {
	if m := p.metrics[name]; m != nil {
		return m
	}
	if len(p.metrics) >= MaxMetricsPerShard {
		return nil
	}
	mc := p.cfg.Metric(name)
	agg, err := window.ParseAgg(mc.Agg)
	if err != nil {
		agg = window.AggSum
	}
	ens, err := NewEnsemble(p.cfg.DetectorsFor(name), p.cfg.Detectors, p.step)
	if err != nil { // config was validated; only reachable with a bad hand-built config
		p.log.Error("detector setup failed", "metric", name, "err", err)
		return nil
	}
	m := &metricState{name: name, agg: agg, bucketer: window.NewBucketer(p.step), ens: ens, base: NewSegmentBaseline(p.cfg.RootCause.Baseline)}
	p.metrics[name] = m
	return m
}

// Process implements ingest.Processor.
func (p *Processor) Process(it ingest.Item, wm int64, emit func(Result)) {
	m := p.state(it.Metric)
	if m == nil {
		p.Overflow.Add(1)
		return
	}
	if !m.bucketer.Add(it.TS, it.Seg, it.Value, it.Recv) {
		p.Refused.Add(1)
		return
	}
	p.closeMetric(m, wm, emit)
}

// Advance implements ingest.Processor.
func (p *Processor) Advance(wm int64, emit func(Result)) {
	for _, m := range p.metrics {
		p.closeMetric(m, wm, emit)
	}
}

// Flush implements ingest.Processor.
func (p *Processor) Flush(emit func(Result)) {
	for _, m := range p.metrics {
		m.bucketer.Flush(func(b *window.Bucket) { p.score(m, b, emit) })
	}
}

func (p *Processor) closeMetric(m *metricState, wm int64, emit func(Result)) {
	m.bucketer.Close(wm, func(b *window.Bucket) { p.score(m, b, emit) })
}

// score runs detection on a closed bucket and emits the result.
func (p *Processor) score(m *metricState, b *window.Bucket, emit func(Result)) {
	v := b.Total.Value(m.agg)
	sp := model.SeriesPoint{TS: b.Time(), Value: model.Num(v), Count: b.Total.Count, Expected: model.NaN(), Lower: model.NaN(), Upper: model.NaN()}
	r := Result{Metric: m.name, Agg: m.agg}
	if b.Last > 0 {
		r.Latency = p.now().Sub(time.Unix(0, b.Last))
	}
	if math.IsNaN(v) { // avg/min/max bucket with no data: nothing to score
		r.Point = sp
		window.Release(b)
		emit(r)
		return
	}
	a, fired := m.ens.Update(model.Point{Metric: m.name, TS: sp.TS, Value: v})
	sp.Expected, sp.Lower, sp.Upper = model.Num(a.Expected), model.Num(a.Lower), model.Num(a.Upper)
	sp.Anomaly = fired
	sp.Detectors = make([]model.DetectorView, len(m.ens.dets))
	for i, d := range m.ens.dets {
		e := m.ens.Last[i]
		sp.Detectors[i] = model.DetectorView{Name: d.Name(), Expected: model.Num(e.Expected), Lower: model.Num(e.Lower),
			Upper: model.Num(e.Upper), Score: model.Num(e.Score), Fired: m.ens.LastFired[i], Warm: d.Warm()}
	}
	r.Point = sp
	if fired {
		r.Anomaly = &a
		r.Bucket = b
		r.Baseline = m.base.Expected(b, m.agg, a.Expected)
	} else {
		m.base.Learn(b)
		window.Release(b)
	}
	emit(r)
}

// Metrics returns the names of the metrics this shard tracks.
func (p *Processor) Metrics() []string {
	out := make([]string, 0, len(p.metrics))
	for n := range p.metrics {
		out = append(out, n)
	}
	return out
}
