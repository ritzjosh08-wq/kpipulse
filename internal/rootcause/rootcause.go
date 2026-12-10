// Package rootcause explains a KPI anomaly by finding the dimension values
// (segments) that caused it, using a counterfactual version of Adtributor
// (Bhagwan et al., "Adtributor: Revenue Debugging in Advertising Systems",
// NSDI 2014).
//
// The original Adtributor works on additive metrics. KPI Pulse asks a
// counterfactual question instead, which works for any formula, including
// ratios such as conversion rate:
//
//	"If only segment v had behaved as expected, what would the KPI be?"
//
// For a dimension (say device) with actual total A and expected E:
//
//	CF_v = KPI(total − actual_v + expected_v)
//	EP_v = (A − CF_v) / (A − E)        explanatory power: share of the
//	                                   deviation that fixing v removes
//	Surprise_v = JS divergence between v's expected share and actual share
//
// Within a dimension the most surprising values are taken until they
// explain ≥ 67% of the change; a dimension is kept if its values explain
// ≥ 50%. Dimensions are ranked by total surprise: a concentrated, unexpected
// shift in one segment beats a change spread evenly across all of them.
package rootcause

import (
	"math"
	"sort"

	"github.com/ritzjosh08-wq/kpipulse/internal/expr"
	"github.com/ritzjosh08-wq/kpipulse/internal/num"
)

// Thresholds from the Adtributor paper.
const (
	// MinEP is the smallest explanatory power a single value needs to count.
	MinEP = 0.10
	// TargetEP stops adding values once they jointly explain this much.
	TargetEP = 0.67
	// KeepEP is the explanatory power a dimension needs to be reported.
	KeepEP = 0.50
	// TopDimensions is how many dimensions are returned.
	TopDimensions = 3
)

// Slice is one dimension value with its actual and expected aggregates.
type Slice struct {
	Value    string
	Actual   expr.Env
	Expected expr.Env
}

// Dimension is a named breakdown, e.g. device → [ios, android, web].
type Dimension struct {
	Name   string
	Slices []Slice
}

// Contributor is one value that helps explain an anomaly. Actual and
// Expected are the KPI evaluated on that segment alone.
type Contributor struct {
	Value            string    `json:"value"`
	Actual           num.Float `json:"actual"`
	Expected         num.Float `json:"expected"`
	ExplanatoryPower float64   `json:"explanatory_power"`
	Surprise         float64   `json:"surprise"`
}

// Cause is a dimension that explains an anomaly, with its contributors.
type Cause struct {
	Dimension        string        `json:"dimension"`
	Contributors     []Contributor `json:"contributors"`
	ExplanatoryPower float64       `json:"explanatory_power"`
	Surprise         float64       `json:"surprise"`
}

// Analyze ranks the dimensions that best explain why kpi(total) deviates
// from expectation. It returns at most TopDimensions causes, best first,
// and nil when nothing explains the change.
func Analyze(kpi *expr.Expr, total expr.Env, dims []Dimension) []Cause {
	actualKPI := kpi.Eval(total)
	if !finite(actualKPI) {
		return nil
	}
	var causes []Cause
	for _, d := range dims {
		if c, ok := analyzeDimension(kpi, total, actualKPI, d); ok {
			causes = append(causes, c)
		}
	}
	sort.SliceStable(causes, func(i, j int) bool {
		if causes[i].Surprise != causes[j].Surprise {
			return causes[i].Surprise > causes[j].Surprise
		}
		return causes[i].ExplanatoryPower > causes[j].ExplanatoryPower
	})
	if len(causes) > TopDimensions {
		causes = causes[:TopDimensions]
	}
	return causes
}

func analyzeDimension(kpi *expr.Expr, total expr.Env, a float64, d Dimension) (Cause, bool) {
	if len(d.Slices) == 0 {
		return Cause{}, false
	}
	// E: the KPI if every value in this dimension had matched expectation.
	terms := []term{{1, total}}
	for _, s := range d.Slices {
		terms = append(terms, term{-1, s.Actual}, term{1, s.Expected})
	}
	e := kpi.Eval(linEnv(terms))
	deviation := a - e
	if !finite(e) || math.Abs(deviation) <= 1e-12*math.Max(1, math.Abs(a)) {
		return Cause{}, false
	}

	measures := kpi.Measures()
	actTot, expTot := shareTotals(d.Slices, measures)

	cands := make([]Contributor, 0, len(d.Slices))
	for _, s := range d.Slices {
		cf := kpi.Eval(linEnv{{1, total}, {-1, s.Actual}, {1, s.Expected}})
		if !finite(cf) {
			continue
		}
		cands = append(cands, Contributor{
			Value:            s.Value,
			Actual:           num.Float(kpi.Eval(s.Actual)),
			Expected:         num.Float(kpi.Eval(s.Expected)),
			ExplanatoryPower: (a - cf) / deviation,
			Surprise:         surprise(s, measures, actTot, expTot),
		})
	}
	sort.SliceStable(cands, func(i, j int) bool { return cands[i].Surprise > cands[j].Surprise })

	var picked []Contributor
	var cumEP, cumSurprise float64
	for _, c := range cands {
		if c.ExplanatoryPower < MinEP {
			continue
		}
		picked = append(picked, c)
		cumEP += c.ExplanatoryPower
		cumSurprise += c.Surprise
		if cumEP >= TargetEP {
			break
		}
	}
	if cumEP < KeepEP {
		return Cause{}, false
	}
	sort.SliceStable(picked, func(i, j int) bool {
		return picked[i].ExplanatoryPower > picked[j].ExplanatoryPower
	})
	return Cause{Dimension: d.Name, Contributors: picked, ExplanatoryPower: cumEP, Surprise: cumSurprise}, true
}

// shareTotals sums actual and expected values of each measure across all
// slices, the denominators of the share distributions. An empty measure
// list means the KPI only uses count(), so the row count is used.
func shareTotals(slices []Slice, measures []string) (act, exp []float64) {
	n := len(measures)
	if n == 0 {
		n = 1
	}
	act, exp = make([]float64, n), make([]float64, n)
	for _, s := range slices {
		for i := 0; i < n; i++ {
			act[i] += value(s.Actual, measures, i)
			exp[i] += value(s.Expected, measures, i)
		}
	}
	return act, exp
}

func value(env expr.Env, measures []string, i int) float64 {
	if len(measures) == 0 {
		return env.Count()
	}
	return env.Sum(measures[i])
}

// surprise is the mean, over the KPI's measures, of the Jensen-Shannon
// divergence contribution of this value's expected share p vs actual share q.
func surprise(s Slice, measures []string, actTot, expTot []float64) float64 {
	var total float64
	for i := range actTot {
		p := share(value(s.Expected, measures, i), expTot[i])
		q := share(value(s.Actual, measures, i), actTot[i])
		total += js(p, q)
	}
	return total / float64(len(actTot))
}

func share(v, tot float64) float64 {
	if tot <= 0 || v <= 0 {
		return 0
	}
	return v / tot
}

// js is one element's term of the Jensen-Shannon divergence:
// ½·[p·log(2p/(p+q)) + q·log(2q/(p+q))], with 0·log(0) = 0.
func js(p, q float64) float64 {
	m := (p + q) / 2
	var d float64
	if p > 0 {
		d += p * math.Log(p/m)
	}
	if q > 0 {
		d += q * math.Log(q/m)
	}
	return d / 2
}

func finite(x float64) bool { return !math.IsNaN(x) && !math.IsInf(x, 0) }

// term is one weighted environment in a linear combination.
type term struct {
	coef float64
	env  expr.Env
}

// linEnv evaluates Σ coef·env lazily, so counterfactuals need no copying.
type linEnv []term

// Sum implements expr.Env.
func (l linEnv) Sum(m string) float64 {
	var s float64
	for _, t := range l {
		s += t.coef * t.env.Sum(m)
	}
	return s
}

// Count implements expr.Env.
func (l linEnv) Count() float64 {
	var s float64
	for _, t := range l {
		s += t.coef * t.env.Count()
	}
	return s
}
