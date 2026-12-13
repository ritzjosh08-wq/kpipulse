// Package detect scores regular series for anomalies. Every detector
// implements Detector; Ensemble combines them by weighted vote; Processor
// runs bucketing and detection for the metrics of one pipeline shard.
//
// Common conventions:
//   - A score is a signed number of standard deviations (or the
//     detector's equivalent); negative means a drop.
//   - A detector votes when |score| >= threshold and it is warm.
//   - Baseline protection: detectors do not learn from points they judge
//     anomalous, so an outage does not become the new normal. If the
//     anomaly persists longer than hold buckets they learn again (a genuine
//     level change).
package detect

import (
	"fmt"
	"math"

	"github.com/ritzjosh08-wq/kpipulse/internal/config"
	"github.com/ritzjosh08-wq/kpipulse/internal/model"
)

// Detector scores one point at a time. Update always returns the
// detector's view of p (Expected, Lower, Upper and Score are NaN until it
// has enough data); ok reports whether the detector judges p anomalous.
// A detector is silent (ok = false) until Warm.
type Detector interface {
	Name() string
	Update(p model.Point) (a model.Anomaly, ok bool)
	Warm() bool
}

// Params are the numeric settings shared by the detectors.
type Params struct {
	Threshold float64 // |score| that counts as anomalous
	Warmup    int     // points before Warm
	Hold      int     // consecutive anomalous points before re-baselining
}

// ParamsFrom extracts Params from the configuration.
func ParamsFrom(c config.DetectorConfig) Params {
	return Params{Threshold: c.Threshold, Warmup: c.Warmup, Hold: max(c.Seasonal.Trend, c.Warmup)}
}

// New builds a detector by its config name.
func New(name string, c config.DetectorConfig) (Detector, error) {
	p := ParamsFrom(c)
	switch name {
	case config.DetectorEWMA:
		return NewEWMA(c.EWMA.Alpha, p), nil
	case config.DetectorRobustZ:
		return NewRobustZ(c.RobustZ.Window, p), nil
	case config.DetectorSeasonal:
		return NewSeasonal(c.Seasonal.Alpha, c.Seasonal.Trend, p), nil
	case config.DetectorCUSUM:
		return NewCUSUM(c.CUSUM.K, c.CUSUM.H, c.Seasonal.Alpha, c.Seasonal.Trend, p), nil
	}
	return nil, fmt.Errorf("unknown detector %q", name)
}

// sdFloor keeps scores finite on flat series: one part in a thousand of
// the level, or 1e-9 for series around zero.
func sdFloor(level float64) float64 { return 1e-3*math.Abs(level) + 1e-9 }

// eval fills the common anomaly fields.
func eval(name string, p model.Point, expected, sd, threshold float64) model.Anomaly {
	nan := math.NaN()
	a := model.Anomaly{Metric: p.Metric, TS: p.TS, Value: p.Value, Expected: nan, Lower: nan, Upper: nan, Score: nan, Detector: name}
	if math.IsNaN(expected) || math.IsNaN(sd) {
		return a
	}
	sd = math.Max(sd, sdFloor(expected))
	a.Expected = expected
	a.Lower = expected - threshold*sd
	a.Upper = expected + threshold*sd
	a.Score = (p.Value - expected) / sd
	return a
}

// guard implements baseline protection: while points are anomalous the
// detector does not learn from them, so an outage cannot drag the
// baseline down (learning from a value clamped to the band is not enough:
// every clamped point sits k·σ away and inflates the variance, which
// widens the band, which lets the next point in). If the anomaly persists
// for more than hold points it is accepted as a genuine level change and
// learning resumes.
type guard struct {
	Run int // consecutive anomalous points
}

// learn reports whether the detector should learn from the current point.
func (g *guard) learn(fired bool, hold int) bool {
	if !fired {
		g.Run = 0
		return true
	}
	g.Run++
	return g.Run > hold
}
