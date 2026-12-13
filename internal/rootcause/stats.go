package rootcause

import (
	"fmt"
	"math"
	"sort"

	"github.com/ritzjosh08-wq/kpipulse/internal/model"
	"github.com/ritzjosh08-wq/kpipulse/internal/window"
)

// jsDivergence computes the Jensen–Shannon divergence (base 2, so in
// [0, 1]) between the expected and the actual share distribution of the
// groups, and stores each group's term in g.surprise. Shares are of the
// sum (of the count for count metrics): for an average metric a segment
// whose values rise also takes a larger share of the total sum.
func (a *analyzer) jsDivergence(groups []*group) float64 {
	var pt, qt float64
	for _, g := range groups {
		p, q := a.mass(g)
		pt += p
		qt += q
	}
	if pt <= 0 || qt <= 0 {
		return 0
	}
	total := 0.0
	for _, g := range groups {
		p, q := a.mass(g)
		g.surprise = jsTerm(p/pt, q/qt)
		total += g.surprise
	}
	return total
}

// mass returns the expected and actual mass of a group used for shares.
func (a *analyzer) mass(g *group) (exp, act float64) {
	if a.in.Agg == window.AggCount {
		return math.Max(g.expCnt, 0), math.Max(g.actCnt, 0)
	}
	return math.Max(g.expSum, 0), math.Max(g.actSum, 0)
}

// jsTerm is one segment's term of the JS divergence:
// ½·p·log2(2p/(p+q)) + ½·q·log2(2q/(p+q)).
func jsTerm(p, q float64) float64 {
	m := (p + q) / 2
	t := 0.0
	if p > 0 {
		t += 0.5 * p * math.Log2(p/m)
	}
	if q > 0 {
		t += 0.5 * q * math.Log2(q/m)
	}
	return t
}

// diff returns first differences; NaN where either neighbour is NaN.
func diff(xs []float64) []float64 {
	if len(xs) < 2 {
		return nil
	}
	out := make([]float64, len(xs)-1)
	for i := 1; i < len(xs); i++ {
		out[i-1] = xs[i] - xs[i-1]
	}
	return out
}

// pearson returns the correlation of x[i] and y[i+lag] over the indices
// where both are finite, and how many pairs were used.
func pearson(x, y []float64, lag int) (r float64, n int) {
	var sx, sy, sxx, syy, sxy float64
	for i := range x {
		j := i + lag
		if j < 0 || j >= len(y) {
			continue
		}
		a, b := x[i], y[j]
		if math.IsNaN(a) || math.IsNaN(b) || math.IsInf(a, 0) || math.IsInf(b, 0) {
			continue
		}
		n++
		sx += a
		sy += b
		sxx += a * a
		syy += b * b
		sxy += a * b
	}
	if n < 2 {
		return math.NaN(), n
	}
	fn := float64(n)
	cov := sxy - sx*sy/fn
	vx := sxx - sx*sx/fn
	vy := syy - sy*sy/fn
	if vx <= 0 || vy <= 0 {
		return math.NaN(), n
	}
	return cov / math.Sqrt(vx*vy), n
}

// LagMargin is how much stronger a lagged correlation must be than the
// simultaneous one to be reported instead: with short windows a lag that
// is barely better is usually noise.
const LagMargin = 0.05

// crossCorrelate finds the lag in [−maxLag, maxLag] with the largest |r|
// between target and related (their first differences when differences
// is set). A positive lag means related moves first: related[t]
// correlates with target[t+lag]. A non-zero lag must beat lag 0 by
// LagMargin; other ties prefer the smaller |lag|.
func crossCorrelate(target, related []float64, maxLag, minOverlap int, differences bool) (best float64, lag int, r0 float64, ok bool) {
	dt, dr := target, related
	if differences {
		dt, dr = diff(target), diff(related)
	}
	best = math.NaN()
	r0, n0 := pearson(dr, dt, 0)
	for _, l := range lagOrder(maxLag) {
		r, n := pearson(dr, dt, l)
		if n < minOverlap || math.IsNaN(r) {
			continue
		}
		margin := 1e-9
		if l != 0 && n0 >= minOverlap && !math.IsNaN(r0) {
			margin = LagMargin
		}
		if math.IsNaN(best) || math.Abs(r) > math.Abs(best)+margin {
			best, lag = r, l
		}
	}
	return best, lag, r0, !math.IsNaN(best)
}

// lagOrder returns 0, 1, −1, 2, −2, ... so ties resolve to small lags.
func lagOrder(maxLag int) []int {
	out := []int{0}
	for l := 1; l <= maxLag; l++ {
		out = append(out, l, -l)
	}
	return out
}

func correlate(in Input, opt Options) []model.Correlation {
	var out []model.Correlation
	for _, h := range in.Related {
		if h.Metric == in.Metric || len(h.Values) != len(in.Target) {
			continue
		}
		r, lag, r0, ok := crossCorrelate(in.Target, h.Values, opt.MaxLag, opt.MinOverlap, !in.Residuals)
		if !ok || math.Abs(r) < opt.MinAbsR {
			continue
		}
		out = append(out, model.Correlation{Metric: h.Metric, R: r, Lag: lag, R0: r0, Text: corrText(h.Metric, in.Metric, r, lag, in.Step.Minutes())})
	}
	sort.SliceStable(out, func(i, j int) bool { return math.Abs(out[i].R) > math.Abs(out[j].R) })
	return out
}

func corrText(related, target string, r float64, lag int, stepMin float64) string {
	span := func(n int) string {
		m := float64(n) * stepMin
		switch {
		case m >= 60 && math.Mod(m, 60) == 0:
			return fmt.Sprintf("%g h", m/60)
		case m >= 1:
			return fmt.Sprintf("%g min", m)
		}
		return fmt.Sprintf("%g s", m*60)
	}
	switch {
	case lag > 0:
		return fmt.Sprintf("%s leads %s by %s, r = %.2f", related, target, span(lag), r)
	case lag < 0:
		return fmt.Sprintf("%s lags %s by %s, r = %.2f", related, target, span(-lag), r)
	}
	return fmt.Sprintf("%s moves with %s in the same bucket, r = %.2f", related, target, r)
}
