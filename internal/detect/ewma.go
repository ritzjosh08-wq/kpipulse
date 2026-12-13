package detect

import (
	"math"

	"github.com/ritzjosh08-wq/kpipulse/internal/config"
	"github.com/ritzjosh08-wq/kpipulse/internal/model"
)

// EWMA tracks an exponentially weighted mean and variance:
//
//	d = x - mean;  mean += α·d;  var = (1-β)·(var + β·d²),  β = α/4
//
// The band is mean ± k·σ. The variance uses a slower factor than the mean:
// with α = 0.1 a variance estimate averages only about 19 points and is
// often 30% low, which turns ordinary 3σ noise into 4σ "anomalies". Until
// enough points are seen both factors fall back to a running mean, so the
// first estimates are not dominated by the first value.
type EWMA struct {
	State EWMAState
	alpha float64
	p     Params
}

// EWMAState is the learned state (exported for snapshots).
type EWMAState struct {
	N    int
	Mean float64
	Var  float64
	Run  int
}

// NewEWMA returns an EWMA detector with smoothing factor alpha.
func NewEWMA(alpha float64, p Params) *EWMA { return &EWMA{alpha: alpha, p: p} }

// Name implements Detector.
func (e *EWMA) Name() string { return config.DetectorEWMA }

// Warm implements Detector.
func (e *EWMA) Warm() bool { return e.State.N >= e.p.Warmup }

// Update implements Detector.
func (e *EWMA) Update(p model.Point) (model.Anomaly, bool) {
	s := &e.State
	if s.N == 0 {
		s.Mean, s.N = p.Value, 1
		return eval(e.Name(), p, math.NaN(), math.NaN(), e.p.Threshold), false
	}
	a := eval(e.Name(), p, s.Mean, math.Sqrt(s.Var), e.p.Threshold)
	fired := e.Warm() && math.Abs(a.Score) >= e.p.Threshold
	g := guard{Run: s.Run}
	learn := g.learn(fired, e.p.Hold)
	s.Run = g.Run
	if !learn {
		return a, fired
	}
	if g.Run > 0 { // re-baselining after a sustained shift: jump to the new level
		s.Mean, s.Run = p.Value, 0
	}
	s.N++
	a1 := math.Max(e.alpha, 1/float64(s.N))
	a2 := math.Max(e.alpha/4, 1/float64(s.N))
	d := p.Value - s.Mean
	s.Mean += a1 * d
	s.Var = (1 - a2) * (s.Var + a2*d*d)
	return a, fired
}
