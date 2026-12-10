package engine

import (
	"fmt"
	"sort"
	"time"

	"github.com/ritzjosh08-wq/kpipulse/internal/expr"
	"github.com/ritzjosh08-wq/kpipulse/internal/num"
	"github.com/ritzjosh08-wq/kpipulse/internal/stream"
)

// maxBreakdownValues caps the values kept per dimension in a snapshot.
const maxBreakdownValues = 50

// Segment is one dimension value's KPI in the latest bucket.
type Segment struct {
	Value    string    `json:"value"`
	Actual   num.Float `json:"actual"`
	Expected num.Float `json:"expected"`
	Delta    num.Float `json:"delta"`  // relative change, (actual − expected) / |expected|
	Share    float64   `json:"share"`  // share of rows in the bucket
	Weight   num.Float `json:"weight"` // actual − expected of the first measure, for sorting
}

// Breakdown is a KPI split by one dimension for the latest bucket.
type Breakdown struct {
	KPI        string    `json:"kpi"`
	Dimension  string    `json:"dimension"`
	Start      time.Time `json:"start"`
	Dimensions []string  `json:"dimensions"` // all dimensions available
	Segments   []Segment `json:"segments"`   // largest absolute weight first
}

// breakdownSnap is an immutable copy of the last window's segments, so the
// API can read it while the pipeline moves on.
type breakdownSnap struct {
	start    time.Time
	formulas map[string]*expr.Expr
	actual   map[string]map[string]*stream.Agg
	expected map[string]map[string]*stream.Agg
}

// snapshotBreakdown copies the window's slices with their baselines'
// expectations. It runs on the pipeline goroutine before learning.
func (a *Analyzer) snapshotBreakdown(w *stream.Window) *breakdownSnap {
	s := &breakdownSnap{start: w.Start, formulas: make(map[string]*expr.Expr, len(a.kpis)),
		actual: map[string]map[string]*stream.Agg{}, expected: map[string]map[string]*stream.Agg{}}
	for _, k := range a.kpis {
		s.formulas[k.Name] = k.Formula
	}
	for dim, vals := range w.Slices {
		names := make([]string, 0, len(vals))
		for v := range vals {
			names = append(names, v)
		}
		sort.Slice(names, func(i, j int) bool { return vals[names[i]].N > vals[names[j]].N })
		if len(names) > maxBreakdownValues {
			names = names[:maxBreakdownValues]
		}
		act, exp := map[string]*stream.Agg{}, map[string]*stream.Agg{}
		for _, v := range names {
			act[v] = vals[v].Clone()
			if b, ok := a.segs[dim][v]; ok {
				exp[v] = b.expected()
			}
		}
		s.actual[dim], s.expected[dim] = act, exp
	}
	return s
}

// Breakdown returns kpi split by dim for the most recent bucket. An empty
// dim picks the first dimension alphabetically. Safe for concurrent use.
func (p *Pipeline) Breakdown(kpi, dim string) (Breakdown, error) {
	s := p.breakdown.Load()
	if s == nil {
		return Breakdown{}, fmt.Errorf("no buckets analysed yet: %w", ErrNotFound)
	}
	f, ok := s.formulas[kpi]
	if !ok {
		return Breakdown{}, fmt.Errorf("kpi %q: %w", kpi, ErrNotFound)
	}
	out := Breakdown{KPI: kpi, Start: s.start, Segments: []Segment{}}
	for d := range s.actual {
		out.Dimensions = append(out.Dimensions, d)
	}
	sort.Strings(out.Dimensions)
	if dim == "" && len(out.Dimensions) > 0 {
		dim = out.Dimensions[0]
	}
	act, ok := s.actual[dim]
	if !ok {
		return Breakdown{}, fmt.Errorf("dimension %q: %w", dim, ErrNotFound)
	}
	out.Dimension = dim
	var rows float64
	for _, a := range act {
		rows += a.N
	}
	measures := f.Measures()
	for v, a := range act {
		seg := Segment{Value: v, Actual: num.Float(f.Eval(a)), Expected: num.NaN(), Delta: num.NaN(), Weight: num.NaN()}
		if rows > 0 {
			seg.Share = a.N / rows
		}
		if e := s.expected[dim][v]; e != nil {
			seg.Expected = num.Float(f.Eval(e))
			if ev := float64(seg.Expected); seg.Actual.Valid() && seg.Expected.Valid() && ev != 0 {
				seg.Delta = num.Float((float64(seg.Actual) - ev) / abs(ev))
			}
			if len(measures) > 0 {
				seg.Weight = num.Float(a.Sum(measures[0]) - e.Sum(measures[0]))
			}
		}
		out.Segments = append(out.Segments, seg)
	}
	sort.Slice(out.Segments, func(i, j int) bool {
		wi, wj := abs(float64(out.Segments[i].Weight)), abs(float64(out.Segments[j].Weight))
		if !out.Segments[i].Weight.Valid() {
			wi = -1
		}
		if !out.Segments[j].Weight.Valid() {
			wj = -1
		}
		if wi != wj {
			return wi > wj
		}
		return out.Segments[i].Value < out.Segments[j].Value
	})
	return out, nil
}

func abs(x float64) float64 {
	if x < 0 {
		return -x
	}
	return x
}
