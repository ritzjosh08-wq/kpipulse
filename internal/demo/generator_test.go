package demo

import (
	"math"
	"testing"
	"time"

	"github.com/ritzjosh08-wq/kpipulse/internal/model"
)

var t0 = time.Date(2026, 3, 2, 0, 0, 0, 0, time.UTC)

func sum(pts []model.Point, metric string, match func(model.Point) bool) float64 {
	s := 0.0
	for _, p := range pts {
		if p.Metric == metric && (match == nil || match(p)) {
			s += p.Value
		}
	}
	return s
}

func avg(pts []model.Point, metric string, match func(model.Point) bool) float64 {
	s, n := 0.0, 0
	for _, p := range pts {
		if p.Metric == metric && (match == nil || match(p)) {
			s += p.Value
			n++
		}
	}
	return s / float64(n)
}

func euMobile(p model.Point) bool { return p.Dims["region"] == "EU" && p.Dims["channel"] == "mobile" }

func TestScenarios(t *testing.T) {
	at := t0.Add(12 * time.Hour)
	other := func(p model.Point) bool { return !euMobile(p) }
	tests := []struct {
		scenario string
		check    func(t *testing.T, n, i []model.Point)
	}{
		{"none", func(t *testing.T, n, i []model.Point) {
			if r := sum(i, Revenue, nil) / sum(n, Revenue, nil); math.Abs(r-1) > 0.1 {
				t.Fatalf("revenue ratio %.2f without an incident", r)
			}
		}},
		{"payment-outage", func(t *testing.T, n, i []model.Point) {
			if r := sum(i, Revenue, euMobile) / sum(n, Revenue, euMobile); r > 0.15 {
				t.Fatalf("EU/mobile revenue ratio %.2f, want < 0.15", r)
			}
			if r := sum(i, Revenue, other) / sum(n, Revenue, other); math.Abs(r-1) > 0.1 {
				t.Fatalf("other segments' revenue ratio %.2f, want ~1", r)
			}
			if e := sum(i, CheckoutErrors, nil); e < 3*sum(n, CheckoutErrors, nil) {
				t.Fatalf("checkout errors %v vs %v normal", e, sum(n, CheckoutErrors, nil))
			}
			if r := avg(i, P95LatencyMS, euMobile) / avg(n, P95LatencyMS, euMobile); r < 1.5 {
				t.Fatalf("EU/mobile latency ratio %.2f, want > 1.5", r)
			}
		}},
		{"traffic-drop", func(t *testing.T, n, i []model.Point) {
			if r := sum(i, Signups, nil) / sum(n, Signups, nil); math.Abs(r-0.65) > 0.07 {
				t.Fatalf("signups ratio %.2f, want ~0.65", r)
			}
			if r := avg(i, ConversionRate, nil) / avg(n, ConversionRate, nil); math.Abs(r-1) > 0.05 {
				t.Fatalf("conversion ratio %.2f, want ~1", r)
			}
		}},
		{"latency-regression", func(t *testing.T, n, i []model.Point) {
			us := func(p model.Point) bool { return p.Dims["region"] == "US" && p.Dims["device"] == "android" }
			if r := avg(i, P95LatencyMS, us) / avg(n, P95LatencyMS, us); r < 2 {
				t.Fatalf("US android latency ratio %.2f, want > 2", r)
			}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.scenario, func(t *testing.T) {
			normal := NewGenerator(1, 4).Points(at)
			g := NewGenerator(1, 4)
			g.Schedule(Scenarios[tt.scenario], at.Add(-10*time.Minute), at.Add(time.Hour))
			tt.check(t, normal, g.Points(at))
		})
	}
}

func TestGeneratorShape(t *testing.T) {
	g := NewGenerator(7, 3)
	pts := g.Points(t0)
	if want := 3 * len(Segments) * len(Metrics); len(pts) != want {
		t.Fatalf("%d points, want %d", len(pts), want)
	}
	for _, p := range pts {
		if err := p.Validate(); err != nil || p.TS.Before(t0) || !p.TS.Before(t0.Add(time.Minute)) || len(p.Dims) != 3 {
			t.Fatalf("point %+v: %v", p, err)
		}
	}
	again := NewGenerator(7, 3).Points(t0)
	for i := range pts {
		if pts[i].Value != again[i].Value {
			t.Fatal("same seed, different data")
		}
	}
	share := 0.0
	for _, s := range Segments {
		share += s.Share
	}
	if math.Abs(share-1) > 1e-9 {
		t.Fatalf("segment shares sum to %v", share)
	}
	// continuous across midnight: no step for the detectors to flag
	if before, after := Load(t0.Add(-time.Minute)), Load(t0); math.Abs(after/before-1) > 0.002 {
		t.Fatalf("step at midnight: %.4f -> %.4f", before, after)
	}
	// a busy evening beats the small hours
	night := sum(g.Points(t0.Add(4*time.Hour)), Revenue, nil)
	evening := sum(g.Points(t0.Add(20*time.Hour)), Revenue, nil)
	if evening < 1.5*night {
		t.Fatalf("no daily cycle: night %.0f evening %.0f", night, evening)
	}
}

func TestActiveRamp(t *testing.T) {
	g := NewGenerator(1, 1)
	g.Schedule(Scenarios["payment-outage"], t0, t0.Add(10*time.Minute))
	tests := []struct {
		at   time.Duration
		ramp float64 // 0: inactive
	}{{-time.Minute, 0}, {0, 1.0 / 3}, {2 * time.Minute, 1}, {10 * time.Minute, 0}}
	for _, tt := range tests {
		a := g.Active(t0.Add(tt.at))
		got := 0.0
		if len(a) == 1 {
			got = a[0].Ramp
		}
		if len(a) > 1 || math.Abs(got-tt.ramp) > 1e-9 {
			t.Fatalf("at %v: %+v, want ramp %v", tt.at, a, tt.ramp)
		}
	}
}
