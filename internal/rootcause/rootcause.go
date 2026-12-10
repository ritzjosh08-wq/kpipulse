// Package rootcause explains a KPI anomaly by finding the dimension values
// (segments) that caused it, using a counterfactual version of Adtributor
// (Bhagwan et al., "Adtributor: Revenue Debugging in Advertising Systems",
// NSDI 2014), plus a one-level drill-down for two-dimensional causes.
//
// The original Adtributor works on additive metrics. KPI Pulse asks a
// counterfactual question instead, which works for any formula, including
// ratios such as conversion rate:
//
//	"If only segment v had behaved as expected, what would the KPI be?"
//
// For a dimension (say device) with actual KPI A:
//
//	E    = KPI(total − Σ actual + Σ expected)   all values as expected
//	CF_v = KPI(total − actual_v + expected_v)    only v fixed
//	EP_v = (A − CF_v) / (A − E)                  explanatory power
//	Surprise_v = mean JS divergence of v's expected vs actual share
//
// Within a dimension the most surprising values are taken until they
// explain ≥ 67%; a dimension is kept if its values explain ≥ 50%.
// Dimensions are ranked by total surprise.
package rootcause

import (
	"math"
	"sort"

	"github.com/ritzjosh08-wq/kpipulse/internal/expr"
	"github.com/ritzjosh08-wq/kpipulse/internal/num"
)

// Thresholds from the Adtributor paper, plus the drill-down gate.
const (
	// MinEP is the smallest explanatory power a single value needs to count.
	MinEP = 0.10
	// TargetEP stops adding values once they jointly explain this much.
	TargetEP = 0.67
	// KeepEP is the explanatory power a dimension needs to be reported.
	KeepEP = 0.50
	// TopDimensions is how many dimensions Analyze returns.
	TopDimensions = 3
	// MinDrillLift is the concentration a drill-down cause needs:
	// lift = (EP − expected share) / (1 − expected share) of the chosen
	// values. It is ~0 when the segment failed uniformly (every region of
	// android equally, so each explains just its share) and 1 when the
	// chosen values explain everything; below MinDrillLift there is no
	// deeper root cause to report.
	MinDrillLift = 0.5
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
// Expected are the KPI evaluated on that segment alone; the shares are of
// the KPI's first measure (or of rows for count-only KPIs).
type Contributor struct {
	Value            string    `json:"value"`
	Actual           num.Float `json:"actual"`
	Expected         num.Float `json:"expected"`
	ExplanatoryPower float64   `json:"explanatory_power"`
	Surprise         float64   `json:"surprise"`
	ExpectedShare    float64   `json:"expected_share"`
	ActualShare      float64   `json:"actual_share"`
}

// Cause is a dimension that explains an anomaly, with its contributors.
// Drill, when set, is the best cause found *inside* the top contributor,
// e.g. region=eu within device=android.
type Cause struct {
	Dimension        string        `json:"dimension"`
	Contributors     []Contributor `json:"contributors"`
	ExplanatoryPower float64       `json:"explanatory_power"`
	Surprise         float64       `json:"surprise"`
	Drill            *Cause        `json:"drill,omitempty"`
}

// Path returns the drill-down path of a cause, e.g.
// ["device=android", "region=eu"].
func (c Cause) Path() []string {
	var out []string
	for cur := &c; cur != nil && len(cur.Contributors) > 0; cur = cur.Drill {
		out = append(out, cur.Dimension+"="+cur.Contributors[0].Value)
	}
	return out
}

// Analyze ranks the dimensions that best explain why kpi(total) deviates
// from expectation. It returns at most TopDimensions causes, best first,
// and nil when nothing explains the change. Formulas using min() or max()
// cannot be evaluated on counterfactual aggregates and return nil.
func Analyze(kpi *expr.Expr, total expr.Env, dims []Dimension) []Cause {
	if kpi.UsesExtremes() {
		return nil
	}
	a := kpi.Eval(total)
	if !finite(a) {
		return nil
	}
	var causes []Cause
	for _, d := range dims {
		if c, ok := analyzeDimension(kpi, total, a, d); ok {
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

// Drill repeats the analysis inside one segment: segment is that segment's
// actual aggregate and dims its breakdown by the other dimensions. It
// returns the most concentrated inner cause, or nil when the segment
// failed uniformly (lift below MinDrillLift).
func Drill(kpi *expr.Expr, segment expr.Env, dims []Dimension) *Cause {
	var best *Cause
	bestLift := MinDrillLift
	for _, c := range Analyze(kpi, segment, dims) {
		if lift := Lift(c); lift >= bestLift {
			c := c
			best, bestLift = &c, lift
		}
	}
	return best
}

// Lift measures how concentrated a cause is: (EP − s) / (1 − s), where s
// is the chosen values' combined expected share. 0 means they explain no
// more than their size; 1 means they explain everything.
func Lift(c Cause) float64 {
	var share float64
	for _, ct := range c.Contributors {
		share += ct.ExpectedShare
	}
	if share >= 1 {
		return 0
	}
	return (math.Min(c.ExplanatoryPower, 1) - share) / (1 - share)
}

func analyzeDimension(kpi *expr.Expr, total expr.Env, a float64, d Dimension) (Cause, bool) {
	if len(d.Slices) == 0 {
		return Cause{}, false
	}
	// E: the KPI if every value in this dimension had matched expectation.
	terms := make(linEnv, 0, 1+2*len(d.Slices))
	terms = append(terms, term{1, total})
	for _, s := range d.Slices {
		terms = append(terms, term{-1, s.Actual}, term{1, s.Expected})
	}
	e := kpi.Eval(terms)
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
			ExpectedShare:    share(value(s.Expected, measures, 0), expTot[0]),
			ActualShare:      share(value(s.Actual, measures, 0), actTot[0]),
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
// slices: the denominators of the share distributions. An empty measure
// list means the KPI only uses count(), so the row count is used.
func shareTotals(slices []Slice, measures []string) (act, exp []float64) {
	n := max(len(measures), 1)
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
// divergence term of this value's expected share p vs actual share q.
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
