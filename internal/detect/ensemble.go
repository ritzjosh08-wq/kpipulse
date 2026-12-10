package detect

import (
	"math"
	"sync"
)

// CUSUM is a two-sided cumulative sum control chart on z-scores.
type CUSUM struct {
	k, h     float64
	pos, neg float64
}

// NewCUSUM creates a CUSUM with slack k and threshold h.
func NewCUSUM(k, h float64) *CUSUM { return &CUSUM{k: k, h: h} }

// Update adds a z-score (clamped to ±10 so a single spike cannot dominate;
// sums are capped at 2h so recovery is quick) and returns the alarm.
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
	Ready       bool    // past warmup and the value is a number
	Value       float64 // observed value
	Expected    float64 // Holt-Winters forecast
	Lower       float64 // expected − threshold × std
	Upper       float64 // expected + threshold × std
	Score       float64 // Holt-Winters z-score
	RobustScore float64 // MAD score
	Votes       int     // detectors that agreed on the direction
	Anomaly     bool
	// Confidence in [0, 1]: (votes / 3) × min(1, |z| / (2 × threshold)).
	// Three votes on a point twice past the threshold give 1.
	Confidence float64
}

// Ensemble combines Holt-Winters, MAD and CUSUM by voting, and protects
// its baseline from the anomalies it detects. It is not safe for
// concurrent use; the analyzer gives each KPI its own ensemble.
type Ensemble struct {
	cfg   Config
	dir   Direction
	hw    *HoltWinters
	mad   *MAD
	cusum *CUSUM
	hold  int     // consecutive anomalous points
	mult  float64 // threshold multiplier from the Calibrator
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
		hw:    NewHoltWinters(cfg.Alpha, cfg.Beta, cfg.Gamma, cfg.SeasonLength, cfg.RelStdFloor),
		mad:   NewMAD(cfg.MADWindow, cfg.RelStdFloor),
		cusum: NewCUSUM(cfg.CUSUMK, cfg.CUSUMH),
		mult:  1,
	}
}

// Config returns the effective configuration.
func (e *Ensemble) Config() Config { return e.cfg }

// Direction returns the direction filter.
func (e *Ensemble) Direction() Direction { return e.dir }

// SetThresholdMultiplier scales the vote threshold, clamped to
// [MinMultiplier, MaxMultiplier]. The Calibrator supplies the value.
func (e *Ensemble) SetThresholdMultiplier(m float64) {
	e.mult = math.Max(MinMultiplier, math.Min(MaxMultiplier, m))
}

// Threshold returns the effective |z| needed for a vote.
func (e *Ensemble) Threshold() float64 { return e.cfg.Threshold * e.mult }

// Forecast returns the current expected value for the next point.
func (e *Ensemble) Forecast() float64 { return e.hw.Forecast() }

// Holding reports how many consecutive anomalous points have been seen.
func (e *Ensemble) Holding() int { return e.hold }

// Observe scores x, then decides whether to learn it. NaN means "no data":
// it is neither scored nor learned, but the seasonal clock still advances.
func (e *Ensemble) Observe(x float64) Result {
	thr := e.Threshold()
	f, std := e.hw.Forecast(), e.hw.Std()
	res := Result{Value: x, Expected: f, Lower: f - thr*std, Upper: f + thr*std,
		Score: math.NaN(), RobustScore: math.NaN()}
	if !finite(x) {
		e.hw.Skip()
		return res
	}
	if !e.hw.Ready(e.cfg.Warmup) {
		e.learn(x)
		return res
	}
	res.Ready = true
	res.Score = e.hw.Score(x)
	res.RobustScore = e.mad.Score(x)
	alarm := e.cusum.Update(res.Score)

	sign := math.Copysign(1, res.Score)
	if res.Score == 0 {
		sign = 0
	}
	if e.dir.allows(sign) {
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
	res.Confidence = float64(res.Votes) / 3 * math.Min(1, math.Abs(res.Score)/(2*thr))

	if res.Anomaly {
		e.hold++
	} else {
		if e.hold > 0 {
			// The episode is over: drop the CUSUM sums it built up, or they
			// keep voting for several more points and a single noisy
			// z-score would be enough to raise a false alarm.
			e.cusum.Reset()
		}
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
	default:
		e.hw.Skip() // keep the baseline clean, but keep the clock aligned
	}
	return res
}

func (e *Ensemble) learn(x float64) {
	e.hw.Update(x)
	e.mad.Update(x)
}

// ------------------------------------------------------------- calibrator

// Bounds for the threshold multiplier the Calibrator may set.
const (
	MinMultiplier = 0.8
	MaxMultiplier = 2.0
)

// CalibrationStats summarises feedback for one KPI.
type CalibrationStats struct {
	KPI            string  `json:"kpi"`
	TruePositives  int     `json:"true_positives"`
	FalsePositives int     `json:"false_positives"`
	Multiplier     float64 `json:"multiplier"`
	// Precision of reviewed alerts: TP / (TP + FP), NaN when none reviewed.
	Precision float64 `json:"-"`
}

type calState struct {
	tp, fp int
	mult   float64
}

// Calibrator turns analyst feedback into a per-KPI threshold multiplier.
// A false positive raises the threshold by 10% (fewer, more precise
// alerts); a true positive lowers it by 3% (more sensitive, better
// recall). The asymmetry and the [0.8, 2.0] bounds keep one noisy
// reviewer from silencing or flooding a KPI. Safe for concurrent use.
type Calibrator struct {
	mu  sync.Mutex
	kpi map[string]*calState
}

// NewCalibrator returns a calibrator with every multiplier at 1.
func NewCalibrator() *Calibrator { return &Calibrator{kpi: map[string]*calState{}} }

// Record stores one piece of feedback about an alert on kpi.
func (c *Calibrator) Record(kpi string, truePositive bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.state(kpi)
	if truePositive {
		s.tp++
		s.mult *= 0.97
	} else {
		s.fp++
		s.mult *= 1.10
	}
	s.mult = math.Max(MinMultiplier, math.Min(MaxMultiplier, s.mult))
}

// Restore loads previously saved statistics (e.g. from a snapshot).
func (c *Calibrator) Restore(stats []CalibrationStats) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, st := range stats {
		c.kpi[st.KPI] = &calState{tp: st.TruePositives, fp: st.FalsePositives,
			mult: math.Max(MinMultiplier, math.Min(MaxMultiplier, st.Multiplier))}
	}
}

// Multiplier returns the threshold multiplier for kpi (1 if no feedback).
func (c *Calibrator) Multiplier(kpi string) float64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	if s, ok := c.kpi[kpi]; ok {
		return s.mult
	}
	return 1
}

// Stats returns feedback statistics for every KPI with feedback.
func (c *Calibrator) Stats() []CalibrationStats {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]CalibrationStats, 0, len(c.kpi))
	for k, s := range c.kpi {
		p := math.NaN()
		if s.tp+s.fp > 0 {
			p = float64(s.tp) / float64(s.tp+s.fp)
		}
		out = append(out, CalibrationStats{KPI: k, TruePositives: s.tp, FalsePositives: s.fp, Multiplier: s.mult, Precision: p})
	}
	sortStats(out)
	return out
}

func (c *Calibrator) state(kpi string) *calState {
	s, ok := c.kpi[kpi]
	if !ok {
		s = &calState{mult: 1}
		c.kpi[kpi] = s
	}
	return s
}

func sortStats(s []CalibrationStats) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j].KPI < s[j-1].KPI; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}
