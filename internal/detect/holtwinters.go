package detect

import "math"

// gammaResidual is the smoothing factor for the EWMA of squared residuals.
const gammaResidual = 0.1

// HoltWinters is triple exponential smoothing (level + trend + additive
// season) with a running estimate of the forecast error, so it can turn a
// residual into a z-score. With season length 0 it is plain Holt.
//
// The model keeps its own step counter so the seasonal index stays aligned
// even when points are skipped (no data, or anomalies it refuses to learn).
type HoltWinters struct {
	alpha, beta, gamma, relFloor float64
	season                       int

	level, trend, sq float64
	seasonal         []float64
	initBuf          []float64 // first season's raw values (NaN when skipped)
	seasonReady      bool
	n                int // points learned
	resN             int // residuals in the current variance estimate
	t                int // steps consumed (learned + skipped)
}

// NewHoltWinters creates a forecaster. season <= 0 disables seasonality.
func NewHoltWinters(alpha, beta, gamma float64, season int, relFloor float64) *HoltWinters {
	h := &HoltWinters{alpha: alpha, beta: beta, gamma: gamma, relFloor: relFloor, season: max(season, 0)}
	if h.season > 0 {
		h.seasonal = make([]float64, h.season)
		h.initBuf = make([]float64, h.season)
	}
	return h
}

// N returns how many points the model has learned.
func (h *HoltWinters) N() int { return h.n }

// Ready reports whether at least warmup residuals have been observed since
// the model became complete (after the first season when seasonal).
func (h *HoltWinters) Ready(warmup int) bool {
	return (h.season == 0 || h.seasonReady) && h.resN >= warmup
}

// Forecast returns the one-step-ahead prediction, or NaN before any data.
func (h *HoltWinters) Forecast() float64 { return h.ForecastH(1) }

// ForecastH returns the prediction h steps ahead (h >= 1).
func (h *HoltWinters) ForecastH(steps int) float64 {
	if h.n == 0 {
		return math.NaN()
	}
	steps = max(steps, 1)
	f := h.level + float64(steps)*h.trend
	if h.seasonReady {
		f += h.seasonal[(h.t+steps-1)%h.season]
	}
	return f
}

// Std returns the estimated one-step forecast error, floored at
// relFloor × |forecast| so very smooth series do not give absurd z-scores.
func (h *HoltWinters) Std() float64 {
	s := math.Sqrt(h.sq)
	if f := h.relFloor * math.Abs(h.Forecast()); s < f {
		s = f
	}
	if !(s >= minStd) { // also catches NaN
		s = minStd
	}
	return s
}

// Score returns (x − forecast) / std, or NaN before any data.
func (h *HoltWinters) Score(x float64) float64 {
	if h.n == 0 {
		return math.NaN()
	}
	return (x - h.Forecast()) / h.Std()
}

// Update learns x and advances one step. Non-finite x is treated as Skip.
// Early on the residual EWMA uses 1/n (a plain mean) and the trend uses
// max(beta, 1/(n+1)) so estimates converge instead of sticking to seeds.
func (h *HoltWinters) Update(x float64) {
	if !finite(x) {
		h.Skip()
		return
	}
	if h.n == 0 {
		h.level, h.trend, h.n = x, 0, 1
		h.record(x)
		h.t++
		h.maybeInitSeason()
		return
	}
	r := x - h.Forecast()
	h.resN++
	g := math.Max(gammaResidual, 1/float64(h.resN))
	h.sq = (1-g)*h.sq + g*r*r

	s := 0.0
	if h.seasonReady {
		s = h.seasonal[h.t%h.season]
	}
	prev := h.level
	h.level = h.alpha*(x-s) + (1-h.alpha)*(h.level+h.trend)
	b := math.Max(h.beta, 1/float64(h.n+1))
	h.trend = b*(h.level-prev) + (1-b)*h.trend
	if h.seasonReady {
		h.seasonal[h.t%h.season] = h.gamma*(x-h.level) + (1-h.gamma)*s
	}
	h.record(x)
	h.n++
	h.t++
	h.maybeInitSeason()
}

// Skip advances one step without learning: the level moves along the
// trend so forecasts keep their shape through gaps and anomalies.
func (h *HoltWinters) Skip() {
	if h.n > 0 {
		h.level += h.trend
	}
	h.record(math.NaN())
	h.t++
	h.maybeInitSeason()
}

func (h *HoltWinters) record(x float64) {
	if h.season > 0 && !h.seasonReady && h.t < h.season {
		h.initBuf[h.t] = x
	}
}

// maybeInitSeason seeds the seasonal profile from the first full cycle:
// s[i] = x[i] − mean. The level restarts at the mean with zero trend, and
// the variance estimate restarts because Holt's residuals during the
// first cycle were inflated by the unmodelled season.
func (h *HoltWinters) maybeInitSeason() {
	if h.season == 0 || h.seasonReady || h.t < h.season {
		return
	}
	var sum float64
	var k int
	for _, v := range h.initBuf {
		if finite(v) {
			sum += v
			k++
		}
	}
	if k == 0 {
		return // no data yet; keep waiting for a cycle with data
	}
	mean := sum / float64(k)
	for i, v := range h.initBuf {
		if finite(v) {
			h.seasonal[i] = v - mean
		}
	}
	h.level, h.trend, h.sq, h.resN = mean, 0, 0, 0
	h.seasonReady = true
	h.initBuf = nil
}
