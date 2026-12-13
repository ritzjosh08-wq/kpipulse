package detect

import (
	"math"
	"time"

	"github.com/ritzjosh08-wq/kpipulse/internal/config"
	"github.com/ritzjosh08-wq/kpipulse/internal/model"
	"github.com/ritzjosh08-wq/kpipulse/internal/window"
)

// Profile is a small online STL-style decomposition:
//
//	x(t) = trend(t) + seasonal(t) + residual(t)
//
// The seasonal part has two profiles, hour of day (24 slots) and hour of
// week (168 slots, i.e. hour of day × day of week). Values are
// interpolated linearly between slot centres, so the profile is a smooth
// curve rather than a staircase. The trend is a moving average of the
// deseasonalized series x − seasonal over the last trendLen points.
//
// Like Holt-Winters, the profile is initialised from the first full day:
// each hour slot starts at that hour's mean minus the day's mean. (Learning
// slots from x − trend from the start does not work: a trend window shorter
// than the period follows the daily cycle and leaves the profile almost
// flat.) After that every point updates its two neighbouring slots towards
// x − trend, with a running mean for the first visits and then an
// exponential average whose rate is alpha per visit (one hour of data),
// independent of the bucket width. The weekly slots learn the same way and
// replace the daily ones once visited twice, so weekday/weekend
// differences are picked up from the second week.
type Profile struct {
	State   ProfileState
	alpha   float64
	step    int64
	perHour float64 // points per hour (one slot visit)
	trend   *window.Rolling
}

// ProfileState is the learned seasonal state (exported for snapshots).
type ProfileState struct {
	Day    [24]float64
	DayN   [24]float64
	Week   [168]float64
	WeekN  [168]float64
	Init   bool    // the first day has been folded into Day
	First  int64   // unix nanoseconds of the first point
	Last   int64   // unix nanoseconds of the latest point
	Sum    float64 // first-day accumulators
	N      float64
	Trend  []float64 // trend window, oldest first (filled by Snapshot)
	ResVar float64   // exponentially weighted residual variance
	ResN   int
}

// NewProfile returns a profile with per-visit learning rate alpha and a
// moving-average trend over trendLen points of width step.
func NewProfile(alpha float64, trendLen int, step time.Duration) *Profile {
	per := float64(time.Hour) / float64(step)
	return &Profile{alpha: alpha, step: int64(step), perHour: math.Max(per, 1), trend: window.NewRolling(trendLen)}
}

// slots returns the two slot indices and the weight of the second for
// position pos within a cycle of n one-hour slots.
func slots(pos float64, n int) (i0, i1 int, w1 float64) {
	u := pos - 0.5
	f := math.Floor(u)
	w1 = u - f
	i0 = ((int(f) % n) + n) % n
	return i0, (i0 + 1) % n, w1
}

func positions(ts int64) (day, week float64) {
	t := time.Unix(0, ts).UTC()
	h := float64(t.Hour()) + float64(t.Minute())/60 + float64(t.Second())/3600
	return h, float64(int(t.Weekday())*24) + h
}

// Seasonal returns the seasonal component at ts (0 before initialisation).
func (p *Profile) Seasonal(ts int64) float64 {
	s := &p.State
	if !s.Init {
		return 0
	}
	dpos, wpos := positions(ts)
	w0, w1, ww := slots(wpos, 168)
	if s.WeekN[w0] >= 2*p.perHour && s.WeekN[w1] >= 2*p.perHour {
		return s.Week[w0]*(1-ww) + s.Week[w1]*ww
	}
	d0, d1, dw := slots(dpos, 24)
	return s.Day[d0]*(1-dw) + s.Day[d1]*dw
}

// Expected returns trend + seasonal at ts, NaN before any data.
func (p *Profile) Expected(ts int64) float64 {
	if p.trend.Len() == 0 {
		return math.NaN()
	}
	return p.trend.Mean() + p.Seasonal(ts)
}

// ResidualSD returns the residual standard deviation, NaN before data.
func (p *Profile) ResidualSD() float64 {
	if p.State.ResN < 2 {
		return math.NaN()
	}
	return math.Sqrt(p.State.ResVar)
}

// Ready reports whether the profile has been initialised from a full day
// and the trend window is full of deseasonalized values.
func (p *Profile) Ready() bool { return p.State.Init && p.trend.Full() }

// Learn folds x at ts into the decomposition. Call it after scoring.
func (p *Profile) Learn(ts int64, x float64) {
	s := &p.State
	if s.First == 0 {
		s.First = ts
	}
	s.Last = ts
	if !s.Init && ts-s.First >= int64(24*time.Hour) {
		p.initialise()
	}
	if !s.Init { // first day: hourly means of the raw series
		s.Sum += x
		s.N++
		h := int(time.Unix(0, ts).UTC().Hour())
		s.DayN[h]++
		s.Day[h] += (x - s.Day[h]) / s.DayN[h]
		p.trend.Add(x)
		return
	}
	if exp := p.Expected(ts); !math.IsNaN(exp) {
		r := x - exp
		const resAlpha = 0.02
		if s.ResN == 0 {
			s.ResVar = r * r
		} else {
			s.ResVar = (1 - resAlpha) * (s.ResVar + resAlpha*r*r)
		}
		s.ResN++
	}
	detrended := x - p.trend.Mean()
	dpos, wpos := positions(ts)
	p.learnSlots(s.Day[:], s.DayN[:], dpos, 24, detrended)
	p.learnSlots(s.Week[:], s.WeekN[:], wpos, 168, detrended)
	p.trend.Add(x - p.Seasonal(ts))
}

// initialise turns the first day's hourly means into the daily profile and
// re-expresses the trend window in deseasonalized terms.
func (p *Profile) initialise() {
	s := &p.State
	mean := s.Sum / math.Max(s.N, 1)
	for h := range s.Day {
		if s.DayN[h] == 0 {
			s.Day[h] = 0
			continue
		}
		s.Day[h] -= mean
		s.DayN[h] = math.Min(s.DayN[h], p.perHour)
	}
	s.Init = true
	raw := p.trend.Values(nil)
	p.trend = window.NewRolling(p.trend.Cap())
	for i, x := range raw {
		ts := s.Last - int64(len(raw)-i)*p.step
		p.trend.Add(x - p.Seasonal(ts))
	}
}

func (p *Profile) learnSlots(v, n []float64, pos float64, size int, target float64) {
	i0, i1, w1 := slots(pos, size)
	cur := v[i0]*(1-w1) + v[i1]*w1
	for _, sw := range [2]struct {
		i int
		w float64
	}{{i0, 1 - w1}, {i1, w1}} {
		if sw.w == 0 {
			continue
		}
		n[sw.i] += sw.w
		rate := math.Max(1/n[sw.i], p.alpha/p.perHour) * sw.w
		v[sw.i] += math.Min(rate, 1) * (target - cur)
	}
}

// Snapshot copies the trend window into State.
func (p *Profile) Snapshot() { p.State.Trend = p.trend.Values(p.State.Trend[:0]) }

// Restore rebuilds the trend window from State.
func (p *Profile) Restore() {
	p.trend = window.NewRolling(p.trend.Cap())
	for _, v := range p.State.Trend {
		p.trend.Add(v)
	}
}

// Seasonal detects on the residual after removing trend and the
// hour-of-day × day-of-week profile, so a daily peak is normal but the same
// value at 3 a.m. is not. It stays silent until it has seen a full day.
type Seasonal struct {
	prof *Profile
	p    Params
	g    guard
}

// NewSeasonal returns a seasonal detector. The bucket width is set by the
// processor through SetStep (default one minute).
func NewSeasonal(alpha float64, trendLen int, p Params) *Seasonal {
	return &Seasonal{prof: NewProfile(alpha, trendLen, time.Minute), p: p}
}

// SetStep tells the detector the bucket width (for per-hour learning).
func (s *Seasonal) SetStep(step time.Duration) {
	s.prof = NewProfile(s.prof.alpha, s.prof.trend.Cap(), step)
}

// Name implements Detector.
func (s *Seasonal) Name() string { return config.DetectorSeasonal }

// Warm implements Detector.
func (s *Seasonal) Warm() bool { return s.prof.Ready() && s.prof.State.ResN >= s.p.Warmup }

// Profile exposes the decomposition (for snapshots and charts).
func (s *Seasonal) Profile() *Profile { return s.prof }

// Update implements Detector.
func (s *Seasonal) Update(p model.Point) (model.Anomaly, bool) {
	ts := p.TS.UnixNano()
	a := eval(s.Name(), p, s.prof.Expected(ts), s.prof.ResidualSD(), s.p.Threshold)
	fired := s.Warm() && math.Abs(a.Score) >= s.p.Threshold
	if s.g.learn(fired, s.p.Hold) {
		s.prof.Learn(ts, p.Value)
	}
	return a, fired
}
