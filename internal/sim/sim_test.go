package sim

import (
	"math"
	"reflect"
	"testing"
)

func totals(g *Generator) (sessions, orders float64, byDevice map[string][2]float64) {
	byDevice = map[string][2]float64{}
	for _, e := range g.Next() {
		sessions += e.Measures["sessions"]
		orders += e.Measures["orders"]
		d := byDevice[e.Dims["device"]]
		d[0] += e.Measures["sessions"]
		d[1] += e.Measures["orders"]
		byDevice[e.Dims["device"]] = d
	}
	return
}

func TestShapeAndVolume(t *testing.T) {
	g := New(Config{Seed: 1})
	rows := g.Next()
	if len(rows) != 36 {
		t.Fatalf("rows per minute = %d, want 36", len(rows))
	}
	g = New(Config{Seed: 1})
	for i := 0; i < 360; i++ { // advance to 06:00 where season ≈ 1
		g.Next()
	}
	s, o, _ := totals(g)
	if math.Abs(s-10000) > 600 {
		t.Fatalf("sessions at 06:00 = %v, want ~10000", s)
	}
	if conv := o / s; conv < 0.02 || conv > 0.045 {
		t.Fatalf("conversion = %v", conv)
	}
}

func TestReproducible(t *testing.T) {
	a, b := New(Config{Seed: 42}), New(Config{Seed: 42})
	for i := 0; i < 5; i++ {
		if !reflect.DeepEqual(a.Next(), b.Next()) {
			t.Fatal("same seed produced different data")
		}
	}
}

func TestScriptedIncidents(t *testing.T) {
	g := New(Config{Seed: 7})
	for g.Minute() < AndroidOutage.StartMinute {
		g.Next()
	}
	_, _, dev := totals(g)
	if conv := dev["android"][1] / dev["android"][0]; conv > 0.01 {
		t.Fatalf("android conversion during outage = %v", conv)
	}
	quiet := New(Config{Seed: 7, Quiet: true})
	for quiet.Minute() < AndroidOutage.StartMinute {
		quiet.Next()
	}
	_, _, dev = totals(quiet)
	if conv := dev["android"][1] / dev["android"][0]; conv < 0.02 {
		t.Fatalf("quiet android conversion = %v", conv)
	}
	if !BotTraffic.Active(450) || BotTraffic.Active(470) || len(Incidents()) != 3 {
		t.Fatal("bot traffic window wrong")
	}
	if !g.Truth("orders", 310) || g.Truth("sessions", 310) || !g.Truth("sessions", 455) || !g.Truth("checkout_latency_ms", 530) || g.Truth("conversion_rate", 530) {
		t.Fatal("ground truth labels wrong")
	}
	if quiet.Truth("orders", 310) {
		t.Fatal("quiet generator has labels")
	}
}

func TestEUCheckoutLatency(t *testing.T) {
	g := New(Config{Seed: 3})
	for g.Minute() < EUCheckoutLatency.StartMinute {
		g.Next()
	}
	lat := map[string][2]float64{}
	for _, e := range g.Next() {
		k := e.Dims["region"] + "/" + e.Dims["device"]
		v := lat[k]
		v[0] += e.Measures["checkout_ms"]
		v[1] += e.Measures["orders"]
		lat[k] = v
	}
	avg := func(k string) float64 { return lat[k][0] / lat[k][1] }
	if avg("eu/android") < 2500 || avg("eu/ios") < 2500 {
		t.Fatalf("EU mobile latency = %.0f / %.0f ms", avg("eu/android"), avg("eu/ios"))
	}
	if avg("eu/web") > 1200 || avg("us/android") > 1200 {
		t.Fatalf("unaffected latency = %.0f / %.0f ms", avg("eu/web"), avg("us/android"))
	}
}

func TestWeeklyPatternIsSmooth(t *testing.T) {
	g := New(Config{Seed: 5, Quiet: true, SessionsPerMin: 1e7}) // huge volume: negligible noise
	var prev float64
	for m := 0; m < 7*1440; m += 30 {
		for g.Minute() < m {
			g.Next()
		}
		s, _, _ := totals(g)
		if prev > 0 && math.Abs(s/prev-1) > 0.05 {
			t.Fatalf("minute %d: traffic jumped %.1f%%", m, 100*(s/prev-1))
		}
		prev = s
	}
}
