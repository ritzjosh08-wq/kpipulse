// Package detect contains streaming anomaly detectors for a single time
// series and an Ensemble that combines them by voting.
//
// Three detectors look at each new point from different angles:
//
//   - Holt: double exponential smoothing (level + trend). Good at following
//     trends and seasonality-like drift; gives a forecast and a z-score.
//   - MAD: median and median absolute deviation over a sliding window.
//     Robust to outliers already in the window.
//   - CUSUM: cumulative sum of Holt z-scores. Catches small but persistent
//     shifts that no single point would reveal.
//
// A point is anomalous when at least MinVotes detectors agree on the
// direction. Requiring agreement keeps false alarms rare.
package detect

import (
	"fmt"
	"math"
	"sort"
	"strings"
)

// gammaResidual is the smoothing factor for the EWMA of squared residuals.
const gammaResidual = 0.1

// minStd prevents division by zero on perfectly flat series.
const minStd = 1e-9

// Config tunes the detectors. Zero fields are replaced by WithDefaults.
type Config struct {
	Threshold   float64 `json:"threshold"`     // |z| needed for a vote
	Warmup      int     `json:"warmup"`        // points learned before scoring
	HoltAlpha   float64 `json:"holt_alpha"`    // level smoothing
	HoltBeta    float64 `json:"holt_beta"`     // trend smoothing
	MADWindow   int     `json:"mad_window"`    // points in the MAD ring buffer
	CUSUMK      float64 `json:"cusum_k"`       // CUSUM slack per step, in std units
	CUSUMH      float64 `json:"cusum_h"`       // CUSUM decision threshold
	MinVotes    int     `json:"min_votes"`     // detectors that must agree
	MaxHold     int     `json:"max_hold"`      // anomalies before re-baselining
	RelStdFloor float64 `json:"rel_std_floor"` // std >= RelStdFloor * |forecast|
}

// WithDefaults returns a copy of c with every zero field set to its default.
func (c Config) WithDefaults() Config {
	def := func(v *float64, d float64) {
		if *v <= 0 {
			*v = d
		}
	}
	defInt := func(v *int, d int) {
		if *v <= 0 {
			*v = d
		}
	}
	def(&c.Threshold, 3.5)
	defInt(&c.Warmup, 15)
	def(&c.HoltAlpha, 0.25)
	def(&c.HoltBeta, 0.02)
	defInt(&c.MADWindow, 30)
	def(&c.CUSUMK, 0.5)
	def(&c.CUSUMH, 6)
	defInt(&c.MinVotes, 2)
	defInt(&c.MaxHold, 30)
	def(&c.RelStdFloor, 0.002)
	return c
}

// Direction restricts which deviations count as anomalies.
type Direction string

// Allowed directions. Revenue dropping is bad; revenue spiking usually isn't.
const (
	// Both flags spikes and drops.
	Both Direction = "both"
	// Up flags only values above expectation.
	Up Direction = "up"
	// Down flags only values below expectation.
	Down Direction = "down"
)

// ParseDirection converts a config string ("" means both).
func ParseDirection(s string) (Direction, error) {
	switch Direction(strings.ToLower(strings.TrimSpace(s))) {
	case "", Both:
		return Both, nil
	case Up:
		return Up, nil
	case Down:
		return Down, nil
	}
	return "", fmt.Errorf("invalid direction %q (want both, up or down)", s)
}

// allows reports whether a deviation with the given sign (+1/-1) may vote.
func (d Direction) allows(sign float64) bool {
	switch d {
	case Up:
		return sign > 0
	case Down:
		return sign < 0
	default:
		return sign != 0
	}
}

// Holt is double exponential smoothing with a running estimate of the
// forecast error, so it can turn a residual into a z-score.
type Holt struct {
	alpha, beta, relFloor float64
	level, trend, sq      float64
	n                     int
}

// NewHolt creates a Holt forecaster.
func NewHolt(alpha, beta, relFloor float64) *Holt {
	return &Holt{alpha: alpha, beta: beta, relFloor: relFloor}
}

// N returns how many points the model has learned.
func (h *Holt) N() int { return h.n }

// Forecast returns the one-step-ahead prediction (level + trend), or NaN
// before any data.
func (h *Holt) Forecast() float64 {
	if h.n == 0 {
		return math.NaN()
	}
	return h.level + h.trend
}

// Std returns the estimated forecast error, floored at relFloor × |forecast|
// so a very smooth series does not produce absurd z-scores.
func (h *Holt) Std() float64 {
	s := math.Sqrt(h.sq)
	if f := h.relFloor * math.Abs(h.Forecast()); s < f {
		s = f
	}
	if !(s >= minStd) { // also catches NaN
		s = minStd
	}
	return s
}

// Score returns (x − forecast) / std.
func (h *Holt) Score(x float64) float64 {
	if h.n == 0 {
		return math.NaN()
	}
	return (x - h.Forecast()) / h.Std()
}

// Update learns x. NaN is ignored. While few points are known the residual
// EWMA uses 1/n (a plain average) and the trend uses max(beta, 1/(n+1)) so
// early estimates converge quickly instead of being stuck at their seed.
func (h *Holt) Update(x float64) {
	if math.IsNaN(x) || math.IsInf(x, 0) {
		return
	}
	if h.n == 0 {
		h.level, h.trend, h.sq, h.n = x, 0, 0, 1
		return
	}
	f := h.level + h.trend
	r := x - f
	g := math.Max(gammaResidual, 1/float64(h.n))
	h.sq = (1-g)*h.sq + g*r*r
	prev := h.level
	h.level = h.alpha*x + (1-h.alpha)*f
	b := math.Max(h.beta, 1/float64(h.n+1))
	h.trend = b*(h.level-prev) + (1-b)*h.trend
	h.n++
}

// MAD scores points against the median of a sliding window, using the
// median absolute deviation (scaled by 1.4826 to match a normal std).
type MAD struct {
	buf      []float64
	next     int
	full     bool
	relFloor float64
	scratch  []float64
}

// madMinPoints is the fewest points MAD needs before it will score.
const madMinPoints = 5

// NewMAD creates a MAD detector with the given window size.
func NewMAD(window int, relFloor float64) *MAD {
	if window < madMinPoints {
		window = madMinPoints
	}
	return &MAD{buf: make([]float64, 0, window), relFloor: relFloor}
}

// Update pushes x into the ring buffer.
func (m *MAD) Update(x float64) {
	if math.IsNaN(x) || math.IsInf(x, 0) {
		return
	}
	if len(m.buf) < cap(m.buf) {
		m.buf = append(m.buf, x)
		return
	}
	m.buf[m.next] = x
	m.next = (m.next + 1) % len(m.buf)
}

// Median returns the window median (NaN when empty).
func (m *MAD) Median() float64 {
	med, _ := m.stats()
	return med
}

func (m *MAD) stats() (median, mad float64) {
	if len(m.buf) == 0 {
		return math.NaN(), math.NaN()
	}
	m.scratch = append(m.scratch[:0], m.buf...)
	median = medianInPlace(m.scratch)
	for i, v := range m.buf {
		m.scratch[i] = math.Abs(v - median)
	}
	return median, medianInPlace(m.scratch)
}

// Score returns (x − median) / (1.4826 × MAD), with the scale floored at
// relFloor × |median|. It is NaN until the window holds madMinPoints values.
func (m *MAD) Score(x float64) float64 {
	if len(m.buf) < madMinPoints {
		return math.NaN()
	}
	med, mad := m.stats()
	scale := 1.4826 * mad
	if f := m.relFloor * math.Abs(med); scale < f {
		scale = f
	}
	if scale < minStd {
		scale = minStd
	}
	return (x - med) / scale
}

func medianInPlace(v []float64) float64 {
	sort.Float64s(v)
	n := len(v)
	if n%2 == 1 {
		return v[n/2]
	}
	return (v[n/2-1] + v[n/2]) / 2
}

// CUSUM is a two-sided cumulative sum control chart on z-scores.
type CUSUM struct {
	k, h     float64
	pos, neg float64
}

// NewCUSUM creates a CUSUM with slack k and threshold h.
func NewCUSUM(k, h float64) *CUSUM { return &CUSUM{k: k, h: h} }

// Update adds a z-score (clamped to ±10 so a single spike cannot dominate)
// and returns the current alarm.
func (c *CUSUM) Update(z float64) int {
	if math.IsNaN(z) {
		return c.Alarm()
	}
	z = math.Max(-10, math.Min(10, z))
	c.pos = math.Min(2*c.h, math.Max(0, c.pos+z-c.k))
	c.neg = math.Min(2*c.h, math.Max(0, c.neg-z-c.k))
	return c.Alarm()
}

// Alarm returns +1 for a sustained upward shift, −1 for downward, else 0.
func (c *CUSUM) Alarm() int {
	switch {
	case c.pos > c.h && c.pos >= c.neg:
		return 1
	case c.neg > c.h:
		return -1
	}
	return 0
}

// Reset clears both sums, e.g. after re-baselining.
func (c *CUSUM) Reset() { c.pos, c.neg = 0, 0 }

// Result is the ensemble's verdict on one point.
type Result struct {
	Ready       bool    `json:"ready"`        // past warmup and value is not NaN
	Value       float64 `json:"value"`        // observed value
	Expected    float64 `json:"expected"`     // Holt forecast
	Lower       float64 `json:"lower"`        // expected − threshold × std
	Upper       float64 `json:"upper"`        // expected + threshold × std
	Score       float64 `json:"score"`        // Holt z-score
	RobustScore float64 `json:"robust_score"` // MAD score
	Votes       int     `json:"votes"`        // detectors that agreed
	Anomaly     bool    `json:"anomaly"`
}

// Ensemble combines Holt, MAD and CUSUM by voting, and protects its
// baseline from being polluted by the anomalies it detects.
type Ensemble struct {
	cfg   Config
	dir   Direction
	holt  *Holt
	mad   *MAD
	cusum *CUSUM
	hold  int // consecutive anomalous points
}

// NewEnsemble creates an ensemble. cfg is passed through WithDefaults.
func NewEnsemble(cfg Config, dir Direction) *Ensemble {
	cfg = cfg.WithDefaults()
	if dir == "" {
		dir = Both
	}
	return &Ensemble{
		cfg:   cfg,
		dir:   dir,
		holt:  NewHolt(cfg.HoltAlpha, cfg.HoltBeta, cfg.RelStdFloor),
		mad:   NewMAD(cfg.MADWindow, cfg.RelStdFloor),
		cusum: NewCUSUM(cfg.CUSUMK, cfg.CUSUMH),
	}
}

// Forecast returns the current expected value for the next point.
func (e *Ensemble) Forecast() float64 { return e.holt.Forecast() }

// Observe scores x, then decides whether to learn it. NaN means "no data":
// it is neither scored nor learned.
func (e *Ensemble) Observe(x float64) Result {
	f, std := e.holt.Forecast(), e.holt.Std()
	band := e.cfg.Threshold * std
	res := Result{Value: x, Expected: f, Lower: f - band, Upper: f + band,
		Score: math.NaN(), RobustScore: math.NaN()}
	if math.IsNaN(x) || math.IsInf(x, 0) {
		return res
	}
	if e.holt.N() < e.cfg.Warmup {
		e.learn(x)
		return res
	}
	res.Ready = true
	res.Score = e.holt.Score(x)
	res.RobustScore = e.mad.Score(x)
	alarm := e.cusum.Update(res.Score)

	sign := math.Copysign(1, res.Score)
	if res.Score == 0 {
		sign = 0
	}
	if e.dir.allows(sign) {
		thr := e.cfg.Threshold
		if res.Score*sign >= thr {
			res.Votes++
		}
		if res.RobustScore*sign >= thr {
			res.Votes++
		}
		if float64(alarm) == sign {
			res.Votes++
		}
	}
	res.Anomaly = res.Votes >= e.cfg.MinVotes

	if res.Anomaly {
		e.hold++
	} else {
		e.hold = 0
	}
	switch {
	case !res.Anomaly:
		e.learn(x)
	case e.hold > e.cfg.MaxHold:
		// The "anomaly" has lasted too long: it is the new normal.
		if e.hold == e.cfg.MaxHold+1 {
			e.cusum.Reset()
		}
		e.learn(x)
	}
	return res
}

// Holding reports how many consecutive anomalous points have been seen.
func (e *Ensemble) Holding() int { return e.hold }

func (e *Ensemble) learn(x float64) {
	e.holt.Update(x)
	e.mad.Update(x)
}

// Severity buckets an anomaly by the smaller of its two score magnitudes,
// so both the parametric and the robust detector must agree it is large.
func Severity(score, robust float64) string {
	a, b := math.Abs(score), math.Abs(robust)
	m := math.Min(a, b)
	if math.IsNaN(a) {
		m = b
	} else if math.IsNaN(b) {
		m = a
	}
	switch {
	case m >= 10:
		return "critical"
	case m >= 6:
		return "major"
	default:
		return "minor"
	}
}

// SeverityRank orders severities: minor=1, major=2, critical=3, unknown=0.
func SeverityRank(s string) int {
	switch s {
	case "minor":
		return 1
	case "major":
		return 2
	case "critical":
		return 3
	}
	return 0
}
