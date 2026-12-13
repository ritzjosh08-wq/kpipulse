package detect

import (
	"math"
	"math/rand"
	"testing"
	"time"

	"github.com/ritzjosh08-wq/kpipulse/internal/config"
	"github.com/ritzjosh08-wq/kpipulse/internal/model"
)

// start is a Monday at midnight UTC.
var start = time.Date(2026, 3, 2, 0, 0, 0, 0, time.UTC)

const day = 1440 // one-minute buckets per day

// series describes a deterministic synthetic series.
type series struct {
	level, amp, noise float64 // amp: daily sinusoid amplitude
	n                 int
	at                int     // index where the injected change starts
	delta             float64 // added from at
	length            int     // points the change lasts (1 = spike/dip)
}

func (s series) values(seed int64) []float64 {
	r := rand.New(rand.NewSource(seed))
	out := make([]float64, s.n)
	for i := range out {
		phase := 2 * math.Pi * float64(i%day) / day
		v := s.level + s.amp*math.Sin(phase-math.Pi/2) + s.noise*r.NormFloat64()
		if s.length > 0 && i >= s.at && i < s.at+s.length {
			v += s.delta
		}
		out[i] = v
	}
	return out
}

func run(d Detector, vals []float64) (fired []int) {
	for i, v := range vals {
		if _, ok := d.Update(model.Point{Metric: "m", TS: start.Add(time.Duration(i) * time.Minute), Value: v}); ok {
			fired = append(fired, i)
		}
	}
	return fired
}

func defaults() config.DetectorConfig { return config.Default().Detectors }

func newDet(t *testing.T, name string) Detector {
	t.Helper()
	d, err := New(name, defaults())
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// within reports whether some index in fired is in [lo, hi].
func within(fired []int, lo, hi int) bool {
	for _, f := range fired {
		if f >= lo && f <= hi {
			return true
		}
	}
	return false
}

// outside counts indexes not in [lo, hi].
func outside(fired []int, lo, hi int) int {
	n := 0
	for _, f := range fired {
		if f < lo || f > hi {
			n++
		}
	}
	return n
}

func TestDetectors(t *testing.T) {
	const n = 3 * day
	at := 2*day + 600 // day 3, 10:00
	flat := series{level: 1000, noise: 10, n: n}
	seasonal := series{level: 1000, amp: 300, noise: 10, n: n}
	with := func(s series, delta float64, length int) series {
		s.at, s.delta, s.length = at, delta, length
		return s
	}
	tests := []struct {
		name     string
		detector string
		s        series
		detect   bool // must fire within [at, at+lag]
		lag      int
		maxFP    int // allowed firings outside the injected window (after warm-up)
	}{
		{"ewma spike", config.DetectorEWMA, with(flat, 150, 1), true, 0, 2},
		{"ewma dip", config.DetectorEWMA, with(flat, -150, 1), true, 0, 2},
		{"robust spike", config.DetectorRobustZ, with(flat, 150, 1), true, 0, 2},
		{"robust dip", config.DetectorRobustZ, with(flat, -150, 1), true, 0, 2},
		{"seasonal spike at peak", config.DetectorSeasonal, with(seasonal, 150, 1), true, 0, 2},
		{"seasonal dip", config.DetectorSeasonal, with(seasonal, -150, 1), true, 0, 2},
		{"seasonal quiet on daily cycle", config.DetectorSeasonal, seasonal, false, 0, 2},
		{"cusum slow level shift", config.DetectorCUSUM, with(flat, 25, 240), true, 40, 2},
		{"cusum quiet on daily cycle", config.DetectorCUSUM, seasonal, false, 0, 2},
		{"cusum level shift on daily cycle", config.DetectorCUSUM, with(seasonal, 25, 240), true, 40, 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fired := run(newDet(t, tt.detector), tt.s.values(42))
			end := tt.s.at + max(tt.s.length, 1) + tt.lag
			if tt.detect && !within(fired, tt.s.at, tt.s.at+tt.lag) {
				t.Fatalf("not detected within %d points of %d (fired at %v)", tt.lag, tt.s.at, head(fired))
			}
			lo, hi := tt.s.at, end
			if !tt.detect {
				lo, hi = -1, -1
			}
			if fp := outside(fired, lo, hi); fp > tt.maxFP {
				t.Fatalf("%d false positives (> %d): %v", fp, tt.maxFP, head(fired))
			}
		})
	}
}

// A small persistent shift is the case CUSUM exists for: point detectors at
// a 4σ threshold never see a 2.5σ shift.
func TestPointDetectorsMissSmallShift(t *testing.T) {
	s := series{level: 1000, noise: 10, n: 3 * day, at: 2 * day, delta: 25, length: 240}
	for _, name := range []string{config.DetectorEWMA, config.DetectorRobustZ} {
		fired := run(newDet(t, name), s.values(7))
		if within(fired, s.at+5, s.at+40) {
			t.Errorf("%s fired on a 2.5σ shift; CUSUM is supposed to be the one that catches it", name)
		}
	}
}

func TestFalsePositiveRateOnNoise(t *testing.T) {
	const maxRate = 0.005 // at most 0.5% of points
	for _, name := range config.KnownDetectors {
		for seed := int64(1); seed <= 3; seed++ {
			s := series{level: 500, noise: 25, n: 3 * day}
			fired := run(newDet(t, name), s.values(seed))
			if rate := float64(len(fired)) / float64(s.n); rate > maxRate {
				t.Errorf("%s seed %d: false-positive rate %.3f%% > %.1f%%", name, seed, rate*100, maxRate*100)
			}
		}
	}
}

func TestWarmup(t *testing.T) {
	warm := defaults().Warmup
	tests := []struct {
		name   string
		points int
		warm   bool
	}{
		{config.DetectorEWMA, warm - 1, false},
		{config.DetectorEWMA, warm, true},
		{config.DetectorRobustZ, warm, false},
		{config.DetectorRobustZ, warm + 1, true},
		{config.DetectorSeasonal, day, false}, // needs a full day
		{config.DetectorSeasonal, day + 61, true},
		{config.DetectorCUSUM, day + 61, true},
	}
	for _, tt := range tests {
		d := newDet(t, tt.name)
		vals := series{level: 100, noise: 1, n: tt.points}.values(1)
		vals[0] = 100 + 1000 // a huge first value must never fire while cold
		fired := run(d, vals)
		if d.Warm() != tt.warm {
			t.Errorf("%s after %d points: warm=%v, want %v", tt.name, tt.points, d.Warm(), tt.warm)
		}
		if within(fired, 0, 0) {
			t.Errorf("%s fired while cold", tt.name)
		}
	}
	if _, err := New("prophet", defaults()); err == nil {
		t.Error("unknown detector accepted")
	}
}

func TestBaselineProtection(t *testing.T) {
	// A 25-minute outage to zero must not drag EWMA's expected value down.
	s := series{level: 1000, noise: 10, n: 400, at: 300, delta: -1000, length: 25}
	d := newDet(t, config.DetectorEWMA)
	vals := s.values(3)
	var expAfter float64
	for i, v := range vals {
		a, _ := d.Update(model.Point{Metric: "m", TS: start.Add(time.Duration(i) * time.Minute), Value: v})
		if i == s.at+s.length {
			expAfter = a.Expected
		}
	}
	if expAfter < 900 {
		t.Fatalf("expected value fell to %.0f during an outage; baseline was poisoned", expAfter)
	}
	// ...but a level change that persists past the hold time is accepted.
	s = series{level: 1000, noise: 10, n: 600, at: 200, delta: 500, length: 400}
	d = newDet(t, config.DetectorEWMA)
	fired := run(d, s.values(3))
	if within(fired, 450, 599) {
		t.Fatalf("still firing long after a permanent level change: %v", head(fired))
	}
}

func TestEnsemble(t *testing.T) {
	const n = 3 * day
	at := 2*day + 600
	tests := []struct {
		name     string
		s        series
		weights  map[string]float64
		votes    int
		detect   bool
		severity model.Severity
		maxFP    int
	}{
		{"spike", series{level: 1000, amp: 300, noise: 10, n: n, at: at, delta: 300, length: 1}, nil, 2, true, model.SeverityCritical, 0},
		// 10σ: seasonal and EWMA agree. (A 6σ dip on a seasonal series is
		// seen by the seasonal detector alone, one vote; see TestDetectors.)
		{"dip", series{level: 1000, amp: 300, noise: 10, n: n, at: at, delta: -100, length: 1}, nil, 2, true, 0, 0},
		// Quiet series may show at most one 4σ-ish noise point in 3 days
		// (< 0.025% of points); TestEnsembleFalsePositiveRate checks the rate.
		{"quiet seasonal", series{level: 1000, amp: 300, noise: 10, n: n}, nil, 2, false, 0, 1},
		{"quiet noise", series{level: 300, noise: 30, n: n}, nil, 2, false, 0, 1},
		{"small shift ignored by default", series{level: 1000, noise: 10, n: n, at: at, delta: 25, length: 240}, nil, 2, false, 0, 1},
		// A metric that cares about slow shifts gives CUSUM the deciding weight.
		{"small shift with cusum-led config", series{level: 1000, noise: 10, n: n, at: at, delta: 25, length: 240},
			map[string]float64{"ewma": 1, "robust_z": 1, "seasonal": 1, "cusum": 5}, 1, true, 0, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := defaults()
			if tt.weights != nil {
				c.Weights = tt.weights
			}
			c.MinVotes = tt.votes
			if tt.votes == 1 {
				c.Quorum = 0.6 // CUSUM alone (5/8) passes; a lone point detector does not
			}
			e, err := NewEnsemble(config.KnownDetectors, c, time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			var fired []int
			var sev model.Severity
			for i, v := range tt.s.values(11) {
				a, ok := e.Update(model.Point{Metric: "m", TS: start.Add(time.Duration(i) * time.Minute), Value: v})
				if ok {
					fired = append(fired, i)
					if i == tt.s.at {
						sev = a.Severity
						if a.Detector == "" || math.IsNaN(a.Expected) || a.Lower >= a.Upper {
							t.Fatalf("anomaly fields: %+v", a)
						}
					}
				}
			}
			if tt.detect && !within(fired, at, at+40) {
				t.Fatalf("not detected; fired %v", head(fired))
			}
			if !tt.detect && within(fired, at, at+tt.s.length) {
				t.Fatalf("fired at %v", head(fired))
			}
			lo, hi := at, at+tt.s.length+40
			if fp := outside(fired, lo, hi); fp > tt.maxFP {
				t.Fatalf("%d false positives: %v", fp, head(fired))
			}
			if tt.severity != 0 && sev != tt.severity {
				t.Fatalf("severity %v, want %v", sev, tt.severity)
			}
			if !e.Warm() || len(e.Detectors()) != 4 || e.Name() != "ensemble" {
				t.Fatal("ensemble accessors")
			}
		})
	}
	if _, err := NewEnsemble(nil, defaults(), time.Minute); err == nil {
		t.Error("empty ensemble accepted")
	}
}

func TestEnsembleFalsePositiveRate(t *testing.T) {
	const maxRate = 0.0005 // 0.05% of points
	points, fired := 0, 0
	for seed := int64(1); seed <= 10; seed++ {
		for _, s := range []series{{level: 300, noise: 30, n: 3 * day}, {level: 5000, amp: 1500, noise: 100, n: 3 * day}} {
			e, _ := NewEnsemble(config.KnownDetectors, defaults(), time.Minute)
			for i, v := range s.values(seed) {
				points++
				if _, ok := e.Update(model.Point{Metric: "m", TS: start.Add(time.Duration(i) * time.Minute), Value: v}); ok {
					fired++
				}
			}
		}
	}
	if rate := float64(fired) / float64(points); rate > maxRate {
		t.Fatalf("ensemble false-positive rate %.4f%% (%d of %d) > %.2f%%", rate*100, fired, points, maxRate*100)
	} else {
		t.Logf("ensemble false-positive rate %.4f%% (%d of %d points)", rate*100, fired, points)
	}
}

func TestSeverity(t *testing.T) {
	tests := []struct {
		score, agree float64
		want         model.Severity
	}{
		{4, 0.5, model.SeverityInfo},
		{-6, 0.5, model.SeverityWarning},
		{4.5, 0.8, model.SeverityWarning},
		{6, 0.95, model.SeverityCritical},
		{-10, 0.5, model.SeverityCritical},
	}
	for _, tt := range tests {
		if got := severity(tt.score, tt.agree, 4); got != tt.want {
			t.Errorf("severity(%v, %v) = %v, want %v", tt.score, tt.agree, got, tt.want)
		}
	}
}

func head(xs []int) []int {
	if len(xs) > 10 {
		return xs[:10]
	}
	return xs
}

func benchDetector(b *testing.B, d Detector) {
	vals := series{level: 1000, amp: 300, noise: 10, n: 4 * day}.values(1)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		d.Update(model.Point{Metric: "m", TS: start.Add(time.Duration(i) * time.Minute), Value: vals[i%len(vals)]})
	}
}

func BenchmarkEWMA(b *testing.B)     { benchDetector(b, NewEWMA(0.1, ParamsFrom(defaults()))) }
func BenchmarkRobustZ(b *testing.B)  { benchDetector(b, NewRobustZ(60, ParamsFrom(defaults()))) }
func BenchmarkSeasonal(b *testing.B) { benchDetector(b, NewSeasonal(0.2, 60, ParamsFrom(defaults()))) }
func BenchmarkCUSUM(b *testing.B) {
	benchDetector(b, NewCUSUM(0.5, 8, 0.2, 60, ParamsFrom(defaults())))
}
func BenchmarkEnsemble(b *testing.B) {
	e, _ := NewEnsemble(config.KnownDetectors, defaults(), time.Minute)
	benchDetector(b, e)
}
