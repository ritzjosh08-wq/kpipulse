package detect

import (
	"math"

	"github.com/ritzjosh08-wq/kpipulse/internal/config"
	"github.com/ritzjosh08-wq/kpipulse/internal/model"
	"github.com/ritzjosh08-wq/kpipulse/internal/window"
)

// madScale makes MAD a consistent estimator of σ for normal data.
const madScale = 1.4826

// meanADScale is the equivalent constant for the mean absolute deviation,
// used when more than half the window is identical and MAD is 0 (the
// modified z-score fallback of Iglewicz and Hoaglin).
const meanADScale = 1.253314

// RobustZ scores x as (x − median) / (1.4826·MAD) over a sliding window.
// Median and MAD have a 50% breakdown point: up to half the window can be
// outliers before the baseline moves, so a spike cannot poison it the way
// it inflates a standard deviation.
type RobustZ struct {
	win *window.Sorted
	n   int
	p   Params
}

// NewRobustZ returns a robust z-score detector over the last size points.
func NewRobustZ(size int, p Params) *RobustZ { return &RobustZ{win: window.NewSorted(size), p: p} }

// Name implements Detector.
func (r *RobustZ) Name() string { return config.DetectorRobustZ }

// Warm implements Detector.
func (r *RobustZ) Warm() bool { return r.win.Len() >= 5 && r.n > r.p.Warmup }

// Update implements Detector.
func (r *RobustZ) Update(p model.Point) (model.Anomaly, bool) {
	med := r.win.Median()
	scale := madScale * r.win.MAD()
	if scale == 0 && r.win.Len() > 0 {
		scale = meanADScale * r.meanAD(med)
	}
	a := eval(r.Name(), p, med, scale, r.p.Threshold)
	fired := r.Warm() && math.Abs(a.Score) >= r.p.Threshold
	r.win.Add(p.Value) // robust: no clamping needed
	r.n++
	return a, fired
}

func (r *RobustZ) meanAD(med float64) float64 {
	vals := r.win.Values()
	sum := 0.0
	for _, v := range vals {
		sum += math.Abs(v - med)
	}
	return sum / float64(len(vals))
}
