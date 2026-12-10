package detect

import (
	"math"
	"math/rand"
	"sort"
	"testing"
)

func noisy(rng *rand.Rand, mean, sd float64) float64 { return mean + rng.NormFloat64()*sd }

func TestDefaults(t *testing.T) {
	c := Config{Threshold: 4}.WithDefaults()
	want := Config{Threshold: 4, Warmup: 15, Alpha: 0.25, Beta: 0.02, Gamma: 0.1, MADWindow: 30,
		CUSUMK: 0.5, CUSUMH: 6, MinVotes: 2, MaxHold: 30, RelStdFloor: 0.002}
	if c != want {
		t.Fatalf("defaults = %+v\nwant       %+v", c, want)
	}
	if err := (Config{Alpha: 2}).WithDefaults().Validate(); err == nil {
		t.Fatal("alpha 2 validated")
	}
	if err := (Config{MinVotes: 4}).WithDefaults().Validate(); err == nil {
		t.Fatal("min_votes 4 validated")
	}
}

func TestStationaryNoiseFewFalseAlarms(t *testing.T) {
	for seed := int64(1); seed <= 5; seed++ {
		rng := rand.New(rand.NewSource(seed))
		e := NewEnsemble(Config{}, Both)
		alarms := 0
		for i := 0; i < 5000; i++ {
			if e.Observe(noisy(rng, 100, 5)).Anomaly {
				alarms++
			}
		}
		if alarms >= 10 {
			t.Errorf("seed %d: %d false alarms on 5000 points, want < 10", seed, alarms)
		}
	}
}

func TestFollowsLinearTrend(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	e := NewEnsemble(Config{}, Both)
	alarms := 0
	for i := 0; i < 1000; i++ {
		if r := e.Observe(noisy(rng, 100+0.5*float64(i), 2)); i > 100 && r.Anomaly {
			alarms++
		}
	}
	if alarms > 3 {
		t.Fatalf("%d alarms on a clean linear trend", alarms)
	}
	if f := e.Forecast(); math.Abs(f-600) > 5 {
		t.Fatalf("forecast %.2f, want ~600", f)
	}
}

// A daily-sine-shaped series must not alarm at its peaks and troughs once
// the seasonal profile is learned, while a plain Holt model lags behind
// the curve and alarms repeatedly.
func TestSeasonalSeriesDoesNotAlarm(t *testing.T) {
	const period, cycles = 60, 50
	series := func(rng *rand.Rand, i int) float64 {
		return 100 + 30*math.Sin(2*math.Pi*float64(i)/period) + rng.NormFloat64()
	}
	run := func(season int) (alarms int, maxErr float64) {
		rng := rand.New(rand.NewSource(11))
		e := NewEnsemble(Config{SeasonLength: season}, Both)
		for i := 0; i < period*cycles; i++ {
			x := series(rng, i)
			r := e.Observe(x)
			if i >= 10*period {
				if r.Anomaly {
					alarms++
				}
				truth := 100 + 30*math.Sin(2*math.Pi*float64(i)/period)
				maxErr = math.Max(maxErr, math.Abs(r.Expected-truth))
			}
		}
		return alarms, maxErr
	}
	seasonal, errS := run(period)
	plain, _ := run(0)
	t.Logf("alarms after burn-in: seasonal=%d plain Holt=%d (max forecast error %.2f)", seasonal, plain, errS)
	if seasonal > 2 {
		t.Fatalf("seasonal model raised %d alarms on a clean seasonal series", seasonal)
	}
	if errS > 6 {
		t.Fatalf("seasonal forecast off by up to %.2f", errS)
	}
}

func TestForecastH(t *testing.T) {
	h := NewHoltWinters(0.5, 0.5, 0.1, 0, 0)
	for i := 0; i < 200; i++ {
		h.Update(float64(2 * i))
	}
	if f := h.ForecastH(10); math.Abs(f-(2*209)) > 1 {
		t.Fatalf("ForecastH(10) = %v, want ~418", f)
	}
	if !math.IsNaN(NewHoltWinters(0.5, 0.5, 0.1, 4, 0).Forecast()) {
		t.Fatal("forecast before data must be NaN")
	}
}

func TestDetectsThirtyPercentDrop(t *testing.T) {
	rng := rand.New(rand.NewSource(3))
	e := NewEnsemble(Config{}, Down)
	for i := 0; i < 200; i++ {
		e.Observe(noisy(rng, 100, 1))
	}
	flagged := 0
	for i := 0; i < 20; i++ {
		r := e.Observe(noisy(rng, 70, 1))
		if r.Anomaly {
			flagged++
			if r.Confidence <= 0.5 || r.Confidence > 1 {
				t.Fatalf("confidence %v for a 30σ drop", r.Confidence)
			}
		}
		if r.Expected < 95 {
			t.Fatalf("point %d: expected %.2f fell below 95, baseline was polluted", i, r.Expected)
		}
	}
	if flagged < 18 {
		t.Fatalf("flagged %d/20 points of a 30%% drop, want >= 18", flagged)
	}
}

func TestDownOnlyIgnoresSpikes(t *testing.T) {
	rng := rand.New(rand.NewSource(4))
	e := NewEnsemble(Config{}, Down)
	for i := 0; i < 200; i++ {
		e.Observe(noisy(rng, 100, 1))
	}
	for i := 0; i < 10; i++ {
		if r := e.Observe(130); r.Anomaly {
			t.Fatalf("down-only ensemble flagged a spike: %+v", r)
		}
	}
	up := NewEnsemble(Config{}, Up)
	for i := 0; i < 200; i++ {
		up.Observe(noisy(rng, 100, 1))
	}
	if r := up.Observe(60); r.Anomaly {
		t.Fatalf("up-only ensemble flagged a drop: %+v", r)
	}
}

func TestRebaselinesAfterPermanentShift(t *testing.T) {
	rng := rand.New(rand.NewSource(5))
	e := NewEnsemble(Config{}, Both)
	for i := 0; i < 200; i++ {
		e.Observe(noisy(rng, 100, 1))
	}
	first, last := -1, -1
	for i := 0; i < 200; i++ {
		if e.Observe(noisy(rng, 150, 1)).Anomaly {
			if first < 0 {
				first = i
			}
			last = i
		}
	}
	if first != 0 || last > 80 {
		t.Fatalf("shift flagged from %d to %d; want from 0 and re-baselined well before 80", first, last)
	}
	if f := e.Forecast(); math.Abs(f-150) > 3 {
		t.Fatalf("forecast %.2f after re-baseline, want ~150", f)
	}
}

func TestNaNIsNoData(t *testing.T) {
	e := NewEnsemble(Config{}, Both)
	for i := 0; i < 50; i++ {
		e.Observe(100)
	}
	r := e.Observe(math.NaN())
	if r.Ready || r.Anomaly || r.Votes != 0 {
		t.Fatalf("NaN produced a verdict: %+v", r)
	}
	if e.Forecast() != 100 {
		t.Fatalf("NaN changed the forecast to %v", e.Forecast())
	}
}

func TestWarmupNeverAlarms(t *testing.T) {
	e := NewEnsemble(Config{}, Both)
	for i := 0; i < 15; i++ {
		if r := e.Observe(float64(i * i * 1000)); r.Ready || r.Anomaly {
			t.Fatalf("point %d during warmup: %+v", i, r)
		}
	}
}

// TestPrecisionRecallOnLabelledSet injects labelled shifts of 8–30% into a
// noisy series and scores point-level detection.
func TestPrecisionRecallOnLabelledSet(t *testing.T) {
	rng := rand.New(rand.NewSource(21))
	const n = 6000
	truth := make([]bool, n)
	shift := make([]float64, n)
	for k := 0; k < 30; k++ {
		start := 300 + k*190 + rng.Intn(60)
		mag := 0.08 + 0.22*rng.Float64()
		if rng.Intn(2) == 0 {
			mag = -mag
		}
		for i := start; i < start+5 && i < n; i++ {
			truth[i], shift[i] = true, mag
		}
	}
	e := NewEnsemble(Config{}, Both)
	var acc Accuracy
	for i := 0; i < n; i++ {
		r := e.Observe(noisy(rng, 100*(1+shift[i]), 2))
		if i >= 200 {
			acc.Add(r.Anomaly, truth[i])
		}
	}
	t.Logf("precision %.3f recall %.3f F1 %.3f (TP=%d FP=%d FN=%d)", acc.Precision(), acc.Recall(), acc.F1(), acc.TP, acc.FP, acc.FN)
	if acc.Precision() < 0.9 || acc.Recall() < 0.8 || acc.F1() < 0.85 {
		t.Fatalf("P=%.3f R=%.3f F1=%.3f below target", acc.Precision(), acc.Recall(), acc.F1())
	}
}

func TestAccuracyMath(t *testing.T) {
	var a Accuracy
	for _, c := range [][2]bool{{true, true}, {true, true}, {true, false}, {false, true}, {false, false}} {
		a.Add(c[0], c[1])
	}
	if a.Precision() != 2.0/3 || a.Recall() != 2.0/3 || math.Abs(a.F1()-2.0/3) > 1e-12 || a.TN != 1 {
		t.Fatalf("accuracy = %+v P=%v R=%v", a, a.Precision(), a.Recall())
	}
	if !math.IsNaN((Accuracy{}).Precision()) {
		t.Fatal("precision with no predictions must be NaN")
	}
}

func TestCalibratorRaisesThresholdOnFalsePositives(t *testing.T) {
	c := NewCalibrator()
	if c.Multiplier("orders") != 1 {
		t.Fatal("default multiplier must be 1")
	}
	for i := 0; i < 3; i++ {
		c.Record("orders", false)
	}
	if m := c.Multiplier("orders"); math.Abs(m-1.331) > 1e-9 {
		t.Fatalf("multiplier after 3 FPs = %v, want 1.331", m)
	}
	for i := 0; i < 100; i++ {
		c.Record("orders", false)
		c.Record("revenue", true)
	}
	if c.Multiplier("orders") != MaxMultiplier || c.Multiplier("revenue") != MinMultiplier {
		t.Fatalf("multipliers not clamped: %v %v", c.Multiplier("orders"), c.Multiplier("revenue"))
	}
	st := c.Stats()
	if len(st) != 2 || st[0].KPI != "orders" || st[0].FalsePositives != 103 || st[1].Precision != 1 {
		t.Fatalf("stats = %+v", st)
	}
	r := NewCalibrator()
	r.Restore(st)
	if r.Multiplier("orders") != MaxMultiplier {
		t.Fatal("Restore lost the multiplier")
	}

	// A higher multiplier means fewer alerts on the same marginal data.
	count := func(mult float64) int {
		rng := rand.New(rand.NewSource(8))
		e := NewEnsemble(Config{}, Both)
		e.SetThresholdMultiplier(mult)
		alarms := 0
		for i := 0; i < 3000; i++ {
			x := noisy(rng, 100, 2)
			if i%100 == 50 {
				x += 9 // ~4.5σ blips
			}
			if e.Observe(x).Anomaly {
				alarms++
			}
		}
		return alarms
	}
	if lo, hi := count(1), count(1.5); hi >= lo {
		t.Fatalf("multiplier 1.5 raised %d alarms vs %d at 1.0", hi, lo)
	}
}

func TestCUSUM(t *testing.T) {
	c := NewCUSUM(0.5, 6)
	for i := 0; i < 5; i++ {
		c.Update(1.5)
	}
	if c.Alarm() != 0 {
		t.Fatal("alarm after sum 5 < h")
	}
	if c.Update(2.5) != 1 {
		t.Fatal("no up alarm after sum 7 > h")
	}
	for i := 0; i < 100; i++ {
		c.Update(100)
	}
	if c.pos != 12 {
		t.Fatalf("pos = %v, want capped at 12", c.pos)
	}
	c.Reset()
	for i := 0; i < 3; i++ {
		c.Update(-4)
	}
	if c.Alarm() != -1 {
		t.Fatal("no down alarm")
	}
}

func TestMADScoreAndQuickselect(t *testing.T) {
	m := NewMAD(5, 0)
	if !math.IsNaN(m.Score(1)) {
		t.Fatal("MAD scored before it had data")
	}
	for _, v := range []float64{10, 11, 9, 10, 12, 8} {
		m.Update(v)
	}
	if med := m.Median(); med != 10 {
		t.Fatalf("median = %v", med)
	}
	if s := m.Score(10 + 1.4826*4); math.Abs(s-4) > 1e-9 {
		t.Fatalf("score = %v, want 4", s)
	}
	rng := rand.New(rand.NewSource(1))
	for trial := 0; trial < 500; trial++ {
		n := 1 + rng.Intn(40)
		v := make([]float64, n)
		for i := range v {
			v[i] = float64(rng.Intn(10)) // many duplicates
		}
		sorted := append([]float64(nil), v...)
		sort.Float64s(sorted)
		want := sorted[n/2]
		if n%2 == 0 {
			want = (sorted[n/2-1] + sorted[n/2]) / 2
		}
		if got := medianInPlace(v); got != want {
			t.Fatalf("median of %v = %v, want %v", sorted, got, want)
		}
	}
}

func TestHoltStdFloor(t *testing.T) {
	h := NewHoltWinters(0.25, 0.02, 0.1, 0, 0.01)
	for i := 0; i < 20; i++ {
		h.Update(1000)
	}
	if s := h.Std(); math.Abs(s-10) > 1e-9 {
		t.Fatalf("std = %v, want floor 10", s)
	}
}

func TestSeverity(t *testing.T) {
	tests := []struct {
		s, r, impact float64
		want         string
	}{
		{-12, -15, 0, SeverityCritical},
		{-12, -7, 0, SeverityMajor},
		{4, 50, 0, SeverityMinor},
		{-8, math.NaN(), math.NaN(), SeverityMajor},
		{-4, -4, -0.25, SeverityMajor},     // small z, big money
		{-4, -4, -0.6, SeverityCritical},   // business-critical loss
		{-12, -12, 0.01, SeverityCritical}, // impact never lowers severity
	}
	for _, tt := range tests {
		if got := Severity(tt.s, tt.r, tt.impact); got != tt.want {
			t.Errorf("Severity(%v, %v, %v) = %s, want %s", tt.s, tt.r, tt.impact, got, tt.want)
		}
	}
	if SeverityRank(SeverityCritical) <= SeverityRank(SeverityMajor) || SeverityRank("x") != 0 {
		t.Fatal("bad SeverityRank order")
	}
}

func TestParseDirection(t *testing.T) {
	for in, want := range map[string]Direction{"": Both, "Both": Both, "up": Up, " DOWN ": Down} {
		got, err := ParseDirection(in)
		if err != nil || got != want {
			t.Errorf("ParseDirection(%q) = %v, %v", in, got, err)
		}
	}
	if _, err := ParseDirection("sideways"); err == nil {
		t.Error("accepted invalid direction")
	}
}

func BenchmarkEnsembleObserve(b *testing.B) {
	rng := rand.New(rand.NewSource(1))
	xs := make([]float64, 4096)
	for i := range xs {
		xs[i] = noisy(rng, 100, 5)
	}
	e := NewEnsemble(Config{SeasonLength: 1440}, Both)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		e.Observe(xs[i&4095])
	}
}
