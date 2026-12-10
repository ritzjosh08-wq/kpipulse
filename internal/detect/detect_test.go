package detect

import (
	"math"
	"math/rand"
	"testing"
)

func noisy(rng *rand.Rand, mean, sd float64) float64 { return mean + rng.NormFloat64()*sd }

func TestDefaults(t *testing.T) {
	c := Config{Threshold: 4}.WithDefaults()
	if c.Threshold != 4 || c.Warmup != 15 || c.HoltAlpha != 0.25 || c.HoltBeta != 0.02 ||
		c.MADWindow != 30 || c.CUSUMK != 0.5 || c.CUSUMH != 6 || c.MinVotes != 2 ||
		c.MaxHold != 30 || c.RelStdFloor != 0.002 {
		t.Fatalf("unexpected defaults: %+v", c)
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
	var last Result
	for i := 0; i < 1000; i++ {
		last = e.Observe(noisy(rng, 100+0.5*float64(i), 2))
		if i > 100 && last.Anomaly {
			alarms++
		}
	}
	if alarms > 3 {
		t.Fatalf("%d alarms on a clean linear trend", alarms)
	}
	// Next true value is 100 + 0.5*1000 = 600.
	if f := e.Forecast(); math.Abs(f-600) > 5 {
		t.Fatalf("forecast %.2f, want ~600", f)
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
	first := -1
	lastAnomaly := -1
	for i := 0; i < 200; i++ {
		if e.Observe(noisy(rng, 150, 1)).Anomaly {
			if first < 0 {
				first = i
			}
			lastAnomaly = i
		}
	}
	if first != 0 {
		t.Fatalf("shift first flagged at %d, want 0", first)
	}
	if lastAnomaly > 80 {
		t.Fatalf("still flagging at point %d of the new level; never re-baselined", lastAnomaly)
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
	if r.Ready || r.Anomaly {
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

func TestCUSUM(t *testing.T) {
	c := NewCUSUM(0.5, 6)
	for i := 0; i < 5; i++ {
		c.Update(1.5) // +1 per step
	}
	if c.Alarm() != 0 {
		t.Fatal("alarm after sum 5 < h")
	}
	if c.Update(2.5) != 1 {
		t.Fatal("no up alarm after sum 7 > h")
	}
	for i := 0; i < 100; i++ {
		c.Update(100) // clamped to 10, capped at 2h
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

func TestMADScore(t *testing.T) {
	m := NewMAD(5, 0)
	if !math.IsNaN(m.Score(1)) {
		t.Fatal("MAD scored before it had data")
	}
	for _, v := range []float64{10, 11, 9, 10, 12, 8} { // ring keeps the last 5
		m.Update(v)
	}
	// window = 8, 11, 9, 10, 12 -> median 10, deviations 2,1,1,0,2 -> MAD 1
	if med := m.Median(); med != 10 {
		t.Fatalf("median = %v", med)
	}
	if s := m.Score(10 + 1.4826*4); math.Abs(s-4) > 1e-9 {
		t.Fatalf("score = %v, want 4", s)
	}
}

func TestHoltStdFloor(t *testing.T) {
	h := NewHolt(0.25, 0.02, 0.01)
	for i := 0; i < 20; i++ {
		h.Update(1000)
	}
	if s := h.Std(); math.Abs(s-10) > 1e-9 {
		t.Fatalf("std = %v, want floor 10", s)
	}
}

func TestSeverity(t *testing.T) {
	tests := []struct {
		s, r float64
		want string
	}{
		{-12, -15, "critical"},
		{-12, -7, "major"},
		{4, 50, "minor"},
		{-8, math.NaN(), "major"},
	}
	for _, tt := range tests {
		if got := Severity(tt.s, tt.r); got != tt.want {
			t.Errorf("Severity(%v, %v) = %s, want %s", tt.s, tt.r, got, tt.want)
		}
	}
	if SeverityRank("critical") <= SeverityRank("major") || SeverityRank("x") != 0 {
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

func BenchmarkObserve(b *testing.B) {
	rng := rand.New(rand.NewSource(1))
	e := NewEnsemble(Config{}, Both)
	for i := 0; i < b.N; i++ {
		e.Observe(noisy(rng, 100, 5))
	}
}
