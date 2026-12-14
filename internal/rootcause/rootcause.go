// Package rootcause explains an anomaly on a top-level KPI in three ways:
//
//  1. Contribution: for each dimension, how much of the total delta each
//     segment accounts for,
//     contribution = (actual_seg − expected_seg) / (actual_total − expected_total).
//  2. Surprise: the Jensen–Shannon divergence between the expected and the
//     actual share distribution of a dimension, so a small segment with a
//     big relative shift still surfaces. Dimensions are ranked by it.
//  3. Correlation: Pearson correlation between the anomalous metric and
//     related metrics at lags −N..N, reporting the best lag
//     ("checkout_errors moves with revenue in the same bucket, r = −0.96").
//     Residuals (actual − expected) are correlated when the caller has
//     them; raw values are differenced first.
//
// It then drills into the top segment of the top dimension and repeats
// the analysis inside it, up to MaxDepth levels, as long as the child
// segment concentrates the problem (lift >= MinLift).
package rootcause

import (
	"math"
	"sort"
	"time"

	"github.com/ritzjosh08-wq/kpipulse/internal/model"
	"github.com/ritzjosh08-wq/kpipulse/internal/window"
)

// MinLift is the normalised lift a child segment needs before the
// drill-down path extends into it:
//
//	lift = (contribution_child/contribution_parent − share_child) / (1 − share_child)
//
// where share_child is the child's expected share of its parent. A child
// that fails in proportion to its size (a uniform failure across the
// parent) has lift ≈ 0; one that holds the whole problem has lift 1.
const MinLift = 0.5

// Options tune Analyze.
type Options struct {
	MaxDepth    int // drill-down levels (>= 1)
	MaxSegments int // segments listed per dimension
	MaxLag      int // cross-correlation lags, in buckets
	MinOverlap  int // minimum aligned points for a correlation (default 10)
	MinAbsR     float64
}

// History is one metric's recent values, aligned to the same bucket times
// as the target's history. NaN marks a missing bucket.
type History struct {
	Metric string
	Values []float64
}

// Input is everything Analyze needs about one anomalous bucket.
type Input struct {
	Metric   string
	Unit     string
	TS       time.Time
	Step     time.Duration
	Agg      window.AggKind
	Actual   float64
	Expected float64
	Segments map[string]*window.Agg // actual, by canonical segment key
	Baseline map[string]window.Stat // expected, by canonical segment key
	Target   []float64              // the metric's history ending at TS
	Related  []History              // related metrics over the same buckets
	// Residuals says Target and Related hold residuals (actual − expected)
	// rather than raw values. Residuals are correlated directly: they are
	// already free of trend and seasonality, and an incident is a run of
	// residuals, which differencing would reduce to two spikes. Raw values
	// are differenced first so a shared daily cycle does not correlate.
	Residuals bool
}

// cell is one fully specified segment (all dimensions fixed).
type cell struct {
	dims   map[string]string
	actSum float64
	actCnt float64
	expSum float64
	expCnt float64
}

// Analyze builds the root-cause report.
func Analyze(in Input, opt Options) model.RootCauseReport {
	if opt.MaxDepth < 1 {
		opt.MaxDepth = 1
	}
	if opt.MaxSegments < 1 {
		opt.MaxSegments = 5
	}
	if opt.MinOverlap < 3 {
		opt.MinOverlap = 10
	}
	if opt.MinAbsR == 0 {
		opt.MinAbsR = 0.3
	}
	rep := model.RootCauseReport{Metric: in.Metric, TS: in.TS, Actual: in.Actual, Expected: in.Expected, Delta: in.Actual - in.Expected}
	cells := buildCells(in)
	a := analyzer{in: in, opt: opt, delta: in.Actual - in.Expected}
	for _, c := range cells {
		a.totalCnt += c.actCnt
	}
	if a.decomposable() && len(cells) > 0 && a.delta != 0 && !math.IsNaN(a.delta) {
		rep.Dimensions, rep.TopPath = a.drill(cells, nil, 1)
	}
	rep.Correlations = correlate(in, opt)
	rep.Summary, rep.Explanations = explain(in, &rep)
	sanitize(&rep)
	return rep
}

// sanitize replaces non-finite numbers (an average segment with no data)
// with 0 so the report always encodes as JSON. The text was written first
// and says "n/a" for them.
func sanitize(r *model.RootCauseReport) {
	fix := func(f *float64) {
		if math.IsNaN(*f) || math.IsInf(*f, 0) {
			*f = 0
		}
	}
	var seg func(s *model.Segment)
	seg = func(s *model.Segment) {
		fix(&s.Actual)
		fix(&s.Expected)
		fix(&s.Delta)
		fix(&s.Contribution)
		fix(&s.Surprise)
		for i := range s.Children {
			seg(&s.Children[i])
		}
	}
	fix(&r.Actual)
	fix(&r.Expected)
	fix(&r.Delta)
	for i := range r.Dimensions {
		fix(&r.Dimensions[i].Surprise)
		for j := range r.Dimensions[i].Segments {
			seg(&r.Dimensions[i].Segments[j])
		}
	}
	for i := range r.Correlations {
		fix(&r.Correlations[i].R)
		fix(&r.Correlations[i].R0)
	}
}

func buildCells(in Input) []*cell {
	byKey := map[string]*cell{}
	get := func(k string) *cell {
		c := byKey[k]
		if c == nil {
			c = &cell{dims: map[string]string{}}
			for _, d := range model.ParseSegmentKey(k) {
				c.dims[d.Name] = d.Value
			}
			byKey[k] = c
		}
		return c
	}
	for k, a := range in.Segments {
		if k == "" || k == window.OtherSegment || a == nil {
			continue
		}
		c := get(k)
		c.actSum, c.actCnt = a.Sum, float64(a.Count)
	}
	for k, e := range in.Baseline {
		if k == "" || k == window.OtherSegment {
			continue
		}
		c := get(k)
		c.expSum, c.expCnt = e.Sum, e.Count
	}
	out := make([]*cell, 0, len(byKey))
	keys := make([]string, 0, len(byKey))
	for k := range byKey {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		out = append(out, byKey[k])
	}
	return out
}

type analyzer struct {
	in       Input
	opt      Options
	delta    float64 // actual_total − expected_total
	totalCnt float64 // actual count over all cells (weights for averages)
}

// decomposable reports whether segment values combine into the total
// (sum, count) or can be weighted into it (avg). Min and max cannot.
func (a *analyzer) decomposable() bool {
	return a.in.Agg == window.AggSum || a.in.Agg == window.AggCount || a.in.Agg == window.AggAvg
}

// group is the aggregate of the cells that share one dimension value.
type group struct {
	value          string
	actSum, actCnt float64
	expSum, expCnt float64
	cells          []*cell
	surprise       float64 // this group's JS-divergence term
}

// actual and expected return the segment's value in the metric's terms.
func (a *analyzer) actual(g *group) float64 {
	switch a.in.Agg {
	case window.AggCount:
		return g.actCnt
	case window.AggAvg:
		if g.actCnt == 0 {
			return math.NaN()
		}
		return g.actSum / g.actCnt
	}
	return g.actSum
}

func (a *analyzer) expected(g *group) float64 {
	switch a.in.Agg {
	case window.AggCount:
		return g.expCnt
	case window.AggAvg:
		if g.expCnt == 0 {
			return math.NaN()
		}
		return g.expSum / g.expCnt
	}
	return g.expSum
}

// contribution of a segment to the total delta. For an average metric a
// segment moves the total by its weight (share of the actual count) times
// its own change.
func (a *analyzer) contribution(g *group, totalCnt float64) float64 {
	var d float64
	if a.in.Agg == window.AggAvg {
		act, exp := a.actual(g), a.expected(g)
		if math.IsNaN(act) || math.IsNaN(exp) || totalCnt == 0 {
			return 0
		}
		d = g.actCnt / totalCnt * (act - exp)
	} else {
		d = a.actual(g) - a.expected(g)
	}
	return d / a.delta
}

// drill analyses cells (all within path) by every dimension not yet in the
// path, ranks dimensions by surprise and recurses into the top segment.
func (a *analyzer) drill(cells []*cell, path []model.Dimension, depth int) ([]model.DimensionBreakdown, []model.Dimension) {
	dims := dimensionsOf(cells, path)
	var out []model.DimensionBreakdown
	groupsBy := map[string][]*group{}
	for _, dim := range dims {
		groups := groupBy(cells, dim)
		groupsBy[dim] = groups
		bd := model.DimensionBreakdown{Dimension: dim, Surprise: a.jsDivergence(groups)}
		for _, g := range groups {
			seg := model.Segment{
				Path:         append(append([]model.Dimension(nil), path...), model.Dimension{Name: dim, Value: g.value}),
				Actual:       a.actual(g),
				Expected:     a.expected(g),
				Contribution: a.contribution(g, a.totalCnt),
				Surprise:     g.surprise,
			}
			seg.Delta = seg.Actual - seg.Expected
			bd.Segments = append(bd.Segments, seg)
		}
		sort.SliceStable(bd.Segments, func(i, j int) bool {
			return math.Abs(bd.Segments[i].Contribution) > math.Abs(bd.Segments[j].Contribution)
		})
		if len(bd.Segments) > a.opt.MaxSegments {
			bd.Segments = bd.Segments[:a.opt.MaxSegments]
		}
		out = append(out, bd)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Surprise > out[j].Surprise })
	if len(out) == 0 {
		return nil, path
	}
	// the top segment: largest contribution in the direction of the delta
	top := &out[0]
	best := -1
	for i, s := range top.Segments {
		if s.Contribution > 0 && (best < 0 || s.Contribution > top.Segments[best].Contribution) {
			best = i
		}
	}
	if best < 0 {
		return out, path
	}
	topSeg := &top.Segments[best]
	newPath := topSeg.Path
	if depth >= a.opt.MaxDepth {
		return out, newPath
	}
	var inner []*cell
	for _, g := range groupsBy[top.Dimension] {
		if g.value == topSeg.Path[len(topSeg.Path)-1].Value {
			inner = g.cells
		}
	}
	childDims, childPath := a.drill(inner, newPath, depth+1)
	if len(childDims) == 0 {
		return out, newPath
	}
	// Of the child dimensions, keep the one that concentrates the change
	// most (the highest lift of its best segment): within region=EU a
	// mobile-only failure splits evenly over ios and android but sits
	// wholly in channel=mobile. Ties keep the surprise order.
	pick, pickLift := 0, math.Inf(-1)
	var pickSeg model.Dimension
	for i, cd := range childDims {
		if len(cd.Segments) < 2 {
			// one value under this parent (channel=mobile inside
			// device=android): implied by the parent, it explains nothing
			continue
		}
		if seg, ok := bestSegment(cd); ok {
			if l := a.lift(topSeg, cd, seg); l > pickLift+1e-9 {
				pick, pickLift, pickSeg = i, l, seg
			}
		}
	}
	// keep the children for display, but only extend the path on real lift
	topSeg.Children = childDims[pick].Segments
	if pickLift < MinLift {
		return out, newPath
	}
	if pick == 0 && len(childPath) > len(newPath) {
		return out, childPath // may run deeper than one level
	}
	return out, append(append([]model.Dimension(nil), newPath...), pickSeg)
}

// bestSegment returns the last path element of the segment with the
// largest positive contribution.
func bestSegment(d model.DimensionBreakdown) (model.Dimension, bool) {
	best := -1
	for i, s := range d.Segments {
		if s.Contribution > 0 && (best < 0 || s.Contribution > d.Segments[best].Contribution) {
			best = i
		}
	}
	if best < 0 {
		return model.Dimension{}, false
	}
	p := d.Segments[best].Path
	return p[len(p)-1], true
}

// lift measures how much the chosen child concentrates its parent's
// contribution beyond its expected share of the parent.
func (a *analyzer) lift(parent *model.Segment, children model.DimensionBreakdown, child model.Dimension) float64 {
	var c model.Segment
	var expTotal float64
	for _, s := range children.Segments {
		if s.Path[len(s.Path)-1] == child {
			c = s
		}
	}
	// expected share of the child within its parent
	for _, s := range children.Segments {
		expTotal += math.Abs(s.Expected)
	}
	if parent.Contribution == 0 || expTotal == 0 || c.Path == nil {
		return 0
	}
	share := math.Abs(c.Expected) / expTotal
	if a.in.Agg == window.AggAvg {
		share = 1 / float64(len(children.Segments)) // averages: compare against an even split
	}
	if share >= 1 {
		return 1
	}
	return (c.Contribution/parent.Contribution - share) / (1 - share)
}

// dimensionsOf lists the dimension names present in cells, excluding those
// already fixed by path.
func dimensionsOf(cells []*cell, path []model.Dimension) []string {
	fixed := map[string]bool{}
	for _, d := range path {
		fixed[d.Name] = true
	}
	seen := map[string]bool{}
	var out []string
	for _, c := range cells {
		for k := range c.dims {
			if !fixed[k] && !seen[k] {
				seen[k] = true
				out = append(out, k)
			}
		}
	}
	sort.Strings(out)
	return out
}

func groupBy(cells []*cell, dim string) []*group {
	idx := map[string]*group{}
	var out []*group
	for _, c := range cells {
		v, ok := c.dims[dim]
		if !ok {
			v = "(none)"
		}
		g := idx[v]
		if g == nil {
			g = &group{value: v}
			idx[v] = g
			out = append(out, g)
		}
		g.actSum += c.actSum
		g.actCnt += c.actCnt
		g.expSum += c.expSum
		g.expCnt += c.expCnt
		g.cells = append(g.cells, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].value < out[j].value })
	return out
}
