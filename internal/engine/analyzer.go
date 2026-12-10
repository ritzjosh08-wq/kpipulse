// Package engine wires the building blocks into a running system:
// windows → analyzer (detection + root cause) → incidents → store → hub.
package engine

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/ritzjosh08-wq/kpipulse/internal/detect"
	"github.com/ritzjosh08-wq/kpipulse/internal/num"
	"github.com/ritzjosh08-wq/kpipulse/internal/rootcause"
	"github.com/ritzjosh08-wq/kpipulse/internal/stream"
)

// Point is one analysed bucket of one KPI, as drawn on the dashboard.
type Point struct {
	Time     time.Time `json:"t"`
	Value    num.Float `json:"v"`
	Expected num.Float `json:"e"`
	Lower    num.Float `json:"lo"`
	Upper    num.Float `json:"hi"`
	Anomaly  bool      `json:"a,omitempty"`
}

// Anomaly is one KPI value the detectors agreed was abnormal, with its
// explanation and business impact.
type Anomaly struct {
	ID            string            `json:"id"`
	KPI           string            `json:"kpi"`
	Time          time.Time         `json:"time"`
	Value         num.Float         `json:"value"`
	Expected      num.Float         `json:"expected"`
	Score         num.Float         `json:"score"`
	RobustScore   num.Float         `json:"robust_score"`
	Confidence    float64           `json:"confidence"`
	Severity      string            `json:"severity"`
	Direction     string            `json:"direction"` // spike | drop
	Votes         int               `json:"votes"`
	Causes        []rootcause.Cause `json:"causes"`
	Impact        num.Float         `json:"impact"` // actual − expected of ImpactMeasure
	ImpactMeasure string            `json:"impact_measure,omitempty"`
	IncidentID    string            `json:"incident_id,omitempty"`
}

// BucketResult is everything learned from one closed window. It is what
// the pipeline stores and streams to dashboards.
type BucketResult struct {
	Start     time.Time        `json:"start"`
	End       time.Time        `json:"end"`
	Rows      float64          `json:"rows"`
	Points    map[string]Point `json:"points"`
	Anomalies []Anomaly        `json:"anomalies"`
	Incidents []Incident       `json:"incidents,omitempty"` // incidents changed by this bucket
}

// ErrBucketChange is returned by Reconfigure when the bucket size differs:
// existing models and windows are tied to the old size.
var ErrBucketChange = errors.New("bucket size cannot change while running; restart instead")

// baseline forecasts every tracked measure and the row count of one
// segment (or of the total), so root cause knows what "expected" means.
type baseline struct {
	measures map[string]*detect.HoltWinters
	rows     *detect.HoltWinters
}

func newBaseline(measures []string, c detect.Config) *baseline {
	hw := func() *detect.HoltWinters {
		return detect.NewHoltWinters(c.Alpha, c.Beta, c.Gamma, c.SeasonLength, c.RelStdFloor)
	}
	b := &baseline{measures: make(map[string]*detect.HoltWinters, len(measures)), rows: hw()}
	for _, m := range measures {
		b.measures[m] = hw()
	}
	return b
}

// expected returns the forecast as an Agg; unknown values count as zero.
func (b *baseline) expected() *stream.Agg {
	a := stream.NewAgg()
	for m, h := range b.measures {
		if f := h.Forecast(); !math.IsNaN(f) {
			a.Sums[m] = f
		}
	}
	if f := b.rows.Forecast(); !math.IsNaN(f) {
		a.N = f
	}
	return a
}

func (b *baseline) learn(a *stream.Agg) {
	for m, h := range b.measures {
		h.Update(a.Sum(m))
	}
	b.rows.Update(a.Count())
}

// Analyzer scores each window for every KPI and explains anomalies. It is
// driven by a single goroutine (the pipeline) and fans work out to a
// bounded pool of Config.Workers goroutines.
type Analyzer struct {
	cfg      Config
	kpis     []KPI
	ens      []*detect.Ensemble
	calib    *detect.Calibrator
	measures []string
	total    *baseline
	segs     map[string]map[string]*baseline // dimension → value → baseline
	cross    map[stream.CrossKey]*baseline   // two-dimensional cells for drill-down
	seq      int
	hold     int // consecutive buckets with anomalies
}

// NewAnalyzer validates cfg and builds one ensemble per KPI.
func NewAnalyzer(cfg Config) (*Analyzer, error) {
	a := &Analyzer{calib: detect.NewCalibrator()}
	if err := a.configure(cfg, true); err != nil {
		return nil, err
	}
	return a, nil
}

// Config returns the validated configuration in use.
func (a *Analyzer) Config() Config { return a.cfg }

// KPIs returns the compiled KPIs in configuration order.
func (a *Analyzer) KPIs() []KPI { return a.kpis }

// Calibrator returns the feedback calibrator (safe for concurrent use).
func (a *Analyzer) Calibrator() *detect.Calibrator { return a.calib }

// SetSeq sets the last anomaly sequence number, so IDs stay unique after a
// restart that restored history.
func (a *Analyzer) SetSeq(n int) { a.seq = max(a.seq, n) }

// Reconfigure swaps in a new configuration. Detector state is kept for
// every KPI whose formula, direction and detector settings are unchanged,
// so a reload does not trigger a fresh warm-up. Segment baselines are kept
// when the set of measures is unchanged. Changing the bucket size is
// rejected with ErrBucketChange.
func (a *Analyzer) Reconfigure(cfg Config) error {
	return a.configure(cfg, false)
}

func (a *Analyzer) configure(cfg Config, initial bool) error {
	if err := cfg.Validate(); err != nil {
		return err
	}
	if !initial && cfg.Bucket != a.cfg.Bucket {
		return fmt.Errorf("%w (%v → %v)", ErrBucketChange, a.cfg.Bucket.D(), cfg.Bucket.D())
	}
	kpis, err := cfg.CompileKPIs()
	if err != nil {
		return err
	}
	old := map[string]int{}
	for i, k := range a.kpis {
		old[k.Name] = i
	}
	ens := make([]*detect.Ensemble, len(kpis))
	set := map[string]bool{}
	for i, k := range kpis {
		if j, ok := old[k.Name]; ok && a.kpis[j].Expr == k.Expr && a.kpis[j].Dir == k.Dir && a.cfg.Detector == cfg.Detector {
			ens[i] = a.ens[j]
		} else {
			ens[i] = detect.NewEnsemble(cfg.Detector, k.Dir)
		}
		for _, m := range k.Formula.Measures() {
			set[m] = true
		}
		if k.ImpactMeasure != "" {
			set[k.ImpactMeasure] = true
		}
	}
	measures := make([]string, 0, len(set))
	for m := range set {
		measures = append(measures, m)
	}
	sort.Strings(measures)

	if initial || !slices.Equal(measures, a.measures) || a.cfg.Detector != cfg.Detector {
		a.total = newBaseline(measures, cfg.Detector)
		a.segs = map[string]map[string]*baseline{}
		a.cross = map[stream.CrossKey]*baseline{}
	}
	a.cfg, a.kpis, a.ens, a.measures = cfg, kpis, ens, measures
	return nil
}

// parallel runs fn(0..n-1) on at most workers goroutines and waits.
func parallel(n, workers int, fn func(i int)) {
	if n == 0 {
		return
	}
	sem := make(chan struct{}, max(1, min(workers, n)))
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		sem <- struct{}{}
		wg.Add(1)
		go func(i int) {
			defer func() { <-sem; wg.Done() }()
			fn(i)
		}(i)
	}
	wg.Wait()
}

// Process analyses one closed window. It does not keep references to w.
func (a *Analyzer) Process(w *stream.Window) BucketResult {
	res := BucketResult{Start: w.Start, End: w.End, Rows: w.Total.Count(),
		Points: make(map[string]Point, len(a.kpis)), Anomalies: []Anomaly{}}

	// 1. Score every KPI. Each task owns one ensemble.
	verdicts := make([]detect.Result, len(a.kpis))
	parallel(len(a.kpis), a.cfg.Workers, func(i int) {
		a.ens[i].SetThresholdMultiplier(a.calib.Multiplier(a.kpis[i].Name))
		verdicts[i] = a.ens[i].Observe(a.kpis[i].Formula.Eval(w.Total))
	})

	totalExp := a.total.expected()
	byName := make(map[string]*KPI, len(a.kpis))
	for i, k := range a.kpis {
		byName[k.Name] = &a.kpis[i]
		v := verdicts[i]
		res.Points[k.Name] = Point{Time: w.Start, Value: num.Float(v.Value), Expected: num.Float(v.Expected),
			Lower: num.Float(v.Lower), Upper: num.Float(v.Upper), Anomaly: v.Anomaly}
		if !v.Anomaly {
			continue
		}
		a.seq++
		an := Anomaly{
			ID: fmt.Sprintf("A%06d", a.seq), KPI: k.Name, Time: w.Start,
			Value: num.Float(v.Value), Expected: num.Float(v.Expected),
			Score: num.Float(v.Score), RobustScore: num.Float(v.RobustScore), Confidence: v.Confidence,
			Direction: "drop", Votes: v.Votes, ImpactMeasure: k.ImpactMeasure, Causes: []rootcause.Cause{},
		}
		if v.Score > 0 {
			an.Direction = "spike"
		}
		rel := math.NaN()
		if k.ImpactMeasure != "" {
			act, exp := w.Total.Sum(k.ImpactMeasure), totalExp.Sum(k.ImpactMeasure)
			an.Impact = num.Float(act - exp)
			if exp > 0 {
				rel = (act - exp) / exp
			}
		}
		an.Severity = detect.Severity(v.Score, v.RobustScore, rel)
		res.Anomalies = append(res.Anomalies, an)
	}

	// 2. Explain anomalies. Baselines are only read here; learning happens
	// afterwards on this goroutine.
	if len(res.Anomalies) > 0 {
		dims := a.dimensions(w)
		parallel(len(res.Anomalies), a.cfg.Workers, func(i int) {
			an := &res.Anomalies[i]
			f := byName[an.KPI].Formula
			causes := rootcause.Analyze(f, w.Total, dims)
			if len(causes) == 0 {
				return
			}
			dim, val := causes[0].Dimension, causes[0].Contributors[0].Value
			if seg := w.Slices[dim][val]; seg != nil {
				causes[0].Drill = rootcause.Drill(f, seg, a.within(w, dim, val))
			}
			an.Causes = causes
		})
	}

	// 3. Learn: only from normal buckets, unless anomalies have lasted so
	// long that they are the new normal.
	if len(res.Anomalies) > 0 {
		a.hold++
	} else {
		a.hold = 0
	}
	if len(res.Anomalies) == 0 || a.hold > a.cfg.Detector.MaxHold {
		a.learn(w)
	}
	return res
}

// dimensions builds the root-cause input: every known segment (missing
// ones count as zero) plus new segments (expected zero) up to the
// cardinality cap.
func (a *Analyzer) dimensions(w *stream.Window) []rootcause.Dimension {
	empty := stream.NewAgg()
	var out []rootcause.Dimension
	for _, dim := range a.dimNames(w) {
		known := a.segs[dim]
		values := a.values(dim, w)
		d := rootcause.Dimension{Name: dim, Slices: make([]rootcause.Slice, 0, len(values))}
		for _, v := range values {
			s := rootcause.Slice{Value: v, Actual: empty, Expected: empty}
			if act, ok := w.Slices[dim][v]; ok {
				s.Actual = act
			}
			if b, ok := known[v]; ok {
				s.Expected = b.expected()
			}
			d.Slices = append(d.Slices, s)
		}
		out = append(out, d)
	}
	return out
}

// within builds the breakdown of every other dimension inside the segment
// dim=value, from the window's two-dimensional cells and their baselines.
func (a *Analyzer) within(w *stream.Window, dim, value string) []rootcause.Dimension {
	empty := stream.NewAgg()
	var out []rootcause.Dimension
	for _, d2 := range a.dimNames(w) {
		if d2 == dim {
			continue
		}
		actual := w.Within(dim, value, d2)
		vals := map[string]bool{}
		for v := range actual {
			vals[v] = true
		}
		for k := range a.cross {
			if v2, ok := crossOther(k, dim, value, d2); ok {
				vals[v2] = true
			}
		}
		names := make([]string, 0, len(vals))
		for v := range vals {
			names = append(names, v)
		}
		sort.Strings(names)
		d := rootcause.Dimension{Name: d2}
		for _, v2 := range names {
			s := rootcause.Slice{Value: v2, Actual: empty, Expected: empty}
			if act, ok := actual[v2]; ok {
				s.Actual = act
			}
			if b, ok := a.cross[crossKey(dim, value, d2, v2)]; ok {
				s.Expected = b.expected()
			}
			d.Slices = append(d.Slices, s)
		}
		if len(d.Slices) > 0 {
			out = append(out, d)
		}
	}
	return out
}

// crossKey builds the canonical key (dimensions in alphabetical order).
func crossKey(d1, v1, d2, v2 string) stream.CrossKey {
	if d2 < d1 {
		d1, v1, d2, v2 = d2, v2, d1, v1
	}
	return stream.CrossKey{Dim: d1, Value: v1, Dim2: d2, Value2: v2}
}

// crossOther returns the d2 value of k if k is a cell of dim=value × d2.
func crossOther(k stream.CrossKey, dim, value, d2 string) (string, bool) {
	switch {
	case k.Dim == dim && k.Value == value && k.Dim2 == d2:
		return k.Value2, true
	case k.Dim2 == dim && k.Value2 == value && k.Dim == d2:
		return k.Value, true
	}
	return "", false
}

// dimNames returns the sorted union of known and current dimension names.
func (a *Analyzer) dimNames(w *stream.Window) []string {
	set := map[string]bool{}
	for d := range a.segs {
		set[d] = true
	}
	for d := range w.Slices {
		set[d] = true
	}
	names := make([]string, 0, len(set))
	for d := range set {
		names = append(names, d)
	}
	sort.Strings(names)
	return names
}

// values returns known values of dim plus new ones from w, capped at
// MaxCardinality, sorted for deterministic output.
func (a *Analyzer) values(dim string, w *stream.Window) []string {
	known := a.segs[dim]
	out := make([]string, 0, len(known))
	for v := range known {
		out = append(out, v)
	}
	var fresh []string
	for v := range w.Slices[dim] {
		if _, ok := known[v]; !ok {
			fresh = append(fresh, v)
		}
	}
	sort.Strings(fresh)
	if room := a.cfg.MaxCardinality - len(out); len(fresh) > room {
		fresh = fresh[:max(room, 0)]
	}
	out = append(out, fresh...)
	sort.Strings(out)
	return out
}

func (a *Analyzer) learn(w *stream.Window) {
	a.total.learn(w.Total)
	empty := stream.NewAgg()
	for _, dim := range a.dimNames(w) {
		known, ok := a.segs[dim]
		if !ok {
			known = map[string]*baseline{}
			a.segs[dim] = known
		}
		for _, v := range a.values(dim, w) {
			b, ok := known[v]
			if !ok {
				b = newBaseline(a.measures, a.cfg.Detector)
				known[v] = b
			}
			if act, ok := w.Slices[dim][v]; ok {
				b.learn(act)
			} else {
				b.learn(empty)
			}
		}
	}
	for k := range w.Cross {
		if _, ok := a.cross[k]; !ok && len(a.cross) < a.cfg.MaxCardinality*a.cfg.MaxCardinality && len(a.cross) < stream.MaxCrossCells {
			a.cross[k] = newBaseline(a.measures, a.cfg.Detector)
		}
	}
	for k, b := range a.cross {
		if cell, ok := w.Cross[k]; ok {
			b.learn(cell)
		} else {
			b.learn(empty)
		}
	}
}
