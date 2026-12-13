package detect

import (
	"math"
	"time"

	"github.com/ritzjosh08-wq/kpipulse/internal/config"
	"github.com/ritzjosh08-wq/kpipulse/internal/model"
)

// CUSUM accumulates small deviations that point detectors miss:
//
//	z  = (x − expected) / σ
//	S⁺ = max(0, S⁺ + z − k)     S⁻ = max(0, S⁻ − z − k)
//
// and alarms when either sum exceeds h. A shift of 1σ is invisible to a
// 4σ point threshold, but with k = 0.5 it adds 0.5 per point and crosses
// h = 8 after about 16 points. The expected value comes from its own
// seasonal profile, so a daily ramp is not mistaken for a level shift.
// After an alarm the sums restart, so a persistent shift alarms again
// only after another h of evidence.
type CUSUM struct {
	State CUSUMState
	k, h  float64
	prof  *Profile
	p     Params
	g     guard
}

// CUSUMState is the learned state (exported for snapshots).
type CUSUMState struct {
	Pos, Neg float64
}

// NewCUSUM returns a CUSUM detector with slack k and decision interval h
// (both in standard deviations) over a seasonal profile.
func NewCUSUM(k, h, alpha float64, trendLen int, p Params) *CUSUM {
	return &CUSUM{k: k, h: h, prof: NewProfile(alpha, trendLen, time.Minute), p: p}
}

// SetStep tells the detector the bucket width.
func (c *CUSUM) SetStep(step time.Duration) {
	c.prof = NewProfile(c.prof.alpha, c.prof.trend.Cap(), step)
}

// Name implements Detector.
func (c *CUSUM) Name() string { return config.DetectorCUSUM }

// Warm implements Detector.
func (c *CUSUM) Warm() bool { return c.prof.Ready() && c.prof.State.ResN >= c.p.Warmup }

// Profile exposes the decomposition (for snapshots).
func (c *CUSUM) Profile() *Profile { return c.prof }

// Update implements Detector. The returned score is scaled so that
// |score| >= threshold exactly when a sum exceeds h.
func (c *CUSUM) Update(p model.Point) (model.Anomaly, bool) {
	ts := p.TS.UnixNano()
	exp, sd := c.prof.Expected(ts), c.prof.ResidualSD()
	a := eval(c.Name(), p, exp, sd, c.p.Threshold)
	if math.IsNaN(a.Score) {
		c.prof.Learn(ts, p.Value)
		return a, false
	}
	z := a.Score
	s := &c.State
	s.Pos = math.Max(0, s.Pos+z-c.k)
	s.Neg = math.Max(0, s.Neg-z-c.k)
	sum, sign := s.Pos, 1.0
	if s.Neg > s.Pos {
		sum, sign = s.Neg, -1.0
	}
	a.Score = sign * sum / c.h * c.p.Threshold
	fired := c.Warm() && sum >= c.h
	if !c.Warm() {
		s.Pos, s.Neg = 0, 0
	}
	if fired {
		s.Pos, s.Neg = 0, 0
	}
	// protect the baseline from points that are far out on their own
	if c.g.learn(math.Abs(z) >= c.p.Threshold, c.p.Hold) {
		c.prof.Learn(ts, p.Value)
	}
	return a, fired
}
