// Package engine wires the building blocks into a running system:
// windows → analyzer (detection + root cause) → incidents → store → hub.
package engine

import (
	"fmt"
	"math"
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

// baseline forecasts every tracked measure and the row count of one
// segment (or of the total), so root cause knows what "expected" means.
type baseline struct {
	measures map[string]*detect.HoltWinters
	rows     *detect.HoltWinters
}

func newBaseline(measures []string, c detect.Config) *baseline {
	b := &baseline{measures: make(map[string]*detect.HoltWinters, len(measures)),
		rows: detect.NewHoltWinters(c.Alpha, c.Beta, c.Gamma, 0, c.RelStdFloor)}
	for _, m := range measures {
		b.measures[m] = detect.NewHoltWinters(c.Alpha, c.Beta, c.Gamma, 0, c.RelStdFloor)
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
// driven by a single goroutine (the pipeline) but fans out internally.
type Analyzer struct {
	cfg      Config
	kpis     []KPI
	ens      []*detect.Ensemble
	measures []string
	total    *baseline
	segs     map[string]map[string]*baseline // dimension → value → baseline
	seq      int
	hold     int // consecutive buckets with anomalies
}

// NewAnalyzer validates cfg and builds one ensemble per KPI.
func NewAnalyzer(cfg Config) (*Analyzer, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	kpis, err := cfg.CompileKPIs()
	if err != nil {
		return nil, err
	}
	set := map[string]bool{}
	a := &Analyzer{cfg: cfg, kpis: kpis, segs: map[string]map[string]*baseline{}}
	for _, k := range kpis {
		a.ens = append(a.ens, detect.NewEnsemble(cfg.Detector, k.Dir))
		for _, m := range k.Formula.Measures() {
			set[m] = true
		}
		if k.ImpactMeasure != "" {
			set[k.ImpactMeasure] = true
		}
	}
	for m := range set {
		a.measures = append(a.measures, m)
	}
	sort.Strings(a.measures)
	a.total = newBaseline(a.measures, cfg.Detector)
	return a, nil
}

// KPIs returns the compiled KPIs in configuration order.
func (a *Analyzer) KPIs() []KPI { return a.kpis }

// Process analyses one closed window.
func (a *Analyzer) Process(w *stream.Window) BucketResult {
	res := BucketResult{Start: w.Start, End: w.End, Rows: w.Total.Count(),
		Points: make(map[string]Point, len(a.kpis)), Anomalies: []Anomaly{}}

	// 1. Score every KPI concurrently. Each goroutine owns one ensemble.
	verdicts := make([]detect.Result, len(a.kpis))
	var wg sync.WaitGroup
	for i := range a.kpis {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			verdicts[i] = a.ens[i].Observe(a.kpis[i].Formula.Eval(w.Total))
		}(i)
	}
	wg.Wait()

	totalExp := a.total.expected()
	for i, k := range a.kpis {
		v := verdicts[i]
		res.Points[k.Name] = Point{Time: w.Start, Value: num.Float(v.Value), Expected: num.Float(v.Expected),
			Lower: num.Float(v.Lower), Upper: num.Float(v.Upper), Anomaly: v.Anomaly}
		if !v.Anomaly {
			continue
		}
		a.seq++
		an := Anomaly{
			ID: fmt.Sprintf("A%05d", a.seq), KPI: k.Name, Time: w.Start,
			Value: num.Float(v.Value), Expected: num.Float(v.Expected),
			Score: num.Float(v.Score), RobustScore: num.Float(v.RobustScore),
			Severity: detect.Severity(v.Score, v.RobustScore, math.NaN()), Direction: "drop", Votes: v.Votes,
			ImpactMeasure: k.ImpactMeasure, Causes: []rootcause.Cause{},
		}
		if v.Score > 0 {
			an.Direction = "spike"
		}
		if k.ImpactMeasure != "" {
			an.Impact = num.Float(w.Total.Sum(k.ImpactMeasure) - totalExp.Sum(k.ImpactMeasure))
		}
		res.Anomalies = append(res.Anomalies, an)
	}

	// 2. Explain anomalies concurrently. The dimension snapshot is shared
	// read-only between goroutines.
	if len(res.Anomalies) > 0 {
		dims := a.dimensions(w)
		formula := map[string]*KPI{}
		for i := range a.kpis {
			formula[a.kpis[i].Name] = &a.kpis[i]
		}
		for i := range res.Anomalies {
			wg.Add(1)
			go func(an *Anomaly) {
				defer wg.Done()
				if c := rootcause.Analyze(formula[an.KPI].Formula, w.Total, dims); c != nil {
					an.Causes = c
				}
			}(&res.Anomalies[i])
		}
		wg.Wait()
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
}
