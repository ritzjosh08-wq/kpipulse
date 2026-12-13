package main

import (
	"fmt"
	"math"
	"math/rand/v2"
	"strings"
	"time"

	"github.com/ritzjosh08-wq/kpipulse/internal/model"
)

// Segment is one region × channel slice of the business.
type Segment struct {
	Region, Channel string
	Share           float64 // of revenue and orders
}

// Segments of the synthetic shop; shares sum to 1.
var Segments = []Segment{
	{"EU", "web", 0.20}, {"EU", "mobile", 0.18},
	{"US", "web", 0.26}, {"US", "mobile", 0.22},
	{"APAC", "web", 0.08}, {"APAC", "mobile", 0.06},
}

// Scenario injects an incident into the generated data.
type Scenario struct {
	Name        string
	Description string
	// Effect adjusts one minute's values while the incident is active.
	// ramp goes 0 → 1 over the first minutes of the incident.
	Effect func(v *Minute, ramp float64)
}

// Minute is one minute of the shop's KPIs before they are split into
// points.
type Minute struct {
	Revenue, Orders map[Segment]float64
	Sessions        float64
	CheckoutErrors  float64
	LatencyMS       float64
}

// Scenarios by name.
var Scenarios = map[string]Scenario{
	"none": {Name: "none", Description: "normal traffic only", Effect: func(*Minute, float64) {}},
	"payment-outage": {
		Name:        "payment-outage",
		Description: "the payment gateway fails for mobile checkouts in region=EU: EU/mobile revenue and orders collapse, checkout errors spike and checkout latency rises",
		Effect: func(m *Minute, ramp float64) {
			for seg := range m.Revenue {
				if seg.Region == "EU" && seg.Channel == "mobile" {
					keep := 1 - 0.94*ramp
					m.Revenue[seg] *= keep
					m.Orders[seg] *= keep
				}
			}
			m.CheckoutErrors += 110 * ramp
			m.LatencyMS *= 1 + 0.6*ramp
		},
	},
	"traffic-drop": {
		Name:        "traffic-drop",
		Description: "a marketing campaign ends abruptly: sessions, orders and revenue fall 35% in every segment",
		Effect: func(m *Minute, ramp float64) {
			k := 1 - 0.35*ramp
			m.Sessions *= k
			for seg := range m.Revenue {
				m.Revenue[seg] *= k
				m.Orders[seg] *= k
			}
		},
	},
}

// ScenarioNames lists the scenarios for help text.
func ScenarioNames() string {
	return "none, payment-outage, traffic-drop"
}

// Generator produces realistic e-commerce KPIs with daily and weekly
// seasonality, a slow trend and noise. The same seed gives the same data.
type Generator struct {
	rng       *rand.Rand
	Scenario  Scenario
	IncFrom   time.Time // incident window [IncFrom, IncTo)
	IncTo     time.Time
	PerBucket int // points per metric and segment per minute (>= 1)
}

// NewGenerator returns a generator. A zero incident window disables the
// scenario.
func NewGenerator(seed uint64, sc Scenario, from, to time.Time, perBucket int) *Generator {
	return &Generator{rng: rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15)), Scenario: sc, IncFrom: from, IncTo: to, PerBucket: max(perBucket, 1)}
}

// daily is the shape of a day: low at night, peaks at lunch and in the
// evening. Distances wrap around midnight so the curve is continuous.
func daily(t time.Time) float64 {
	h := float64(t.Hour()) + float64(t.Minute())/60
	peak := func(center, width float64) float64 {
		d := math.Abs(h - center)
		d = math.Min(d, 24-d)
		return math.Exp(-d * d / width)
	}
	return 0.55 + 0.30*peak(12.5, 8) + 0.45*peak(20, 6) - 0.25*peak(4, 6)
}

// weekly is a gentle, continuous weekly cycle (weekends ~5% busier).
func weekly(t time.Time) float64 {
	week := float64(t.Weekday())*24 + float64(t.Hour()) + float64(t.Minute())/60 // hours since Sunday 00:00
	return 1 + 0.05*math.Cos(2*math.Pi*(week-12)/168)
}

// noise returns a multiplicative factor around 1.
func (g *Generator) noise(sd float64) float64 { return 1 + sd*g.rng.NormFloat64() }

// Active reports whether the incident is active at t, and how far it has
// ramped up (full after 3 minutes).
func (g *Generator) Active(t time.Time) (bool, float64) {
	if g.IncFrom.IsZero() || t.Before(g.IncFrom) || !t.Before(g.IncTo) {
		return false, 0
	}
	return true, math.Min(1, (t.Sub(g.IncFrom).Minutes()+1)/3)
}

// Minute computes the KPIs of the minute starting at t.
func (g *Generator) Minute(t time.Time) Minute {
	load := daily(t) * weekly(t)
	m := Minute{Revenue: map[Segment]float64{}, Orders: map[Segment]float64{}}
	for _, s := range Segments {
		orders := 220 * load * s.Share * g.noise(0.04)
		m.Orders[s] = orders
		m.Revenue[s] = orders * 58 * g.noise(0.03)
	}
	m.Sessions = 5200 * load * g.noise(0.03)
	m.CheckoutErrors = math.Max(0, 14*load+3*g.rng.NormFloat64())
	m.LatencyMS = 210 * (0.9 + 0.15*load) * g.noise(0.05)
	if on, ramp := g.Active(t); on {
		g.Scenario.Effect(&m, ramp)
	}
	return m
}

// Points returns the minute as points: additive metrics are split into
// PerBucket parts spread over the minute, averages sampled PerBucket times.
func (g *Generator) Points(t time.Time) []model.Point {
	m := g.Minute(t)
	k := g.PerBucket
	out := make([]model.Point, 0, k*(2*len(Segments)+3))
	at := func(i int) time.Time { return t.Add(time.Duration(i) * time.Minute / time.Duration(k)) }
	for i := 0; i < k; i++ {
		ts := at(i)
		for _, s := range Segments {
			dims := map[string]string{"region": s.Region, "channel": s.Channel}
			out = append(out,
				model.Point{Metric: "revenue", TS: ts, Value: round2(m.Revenue[s] / float64(k)), Dims: dims},
				model.Point{Metric: "orders", TS: ts, Value: round2(m.Orders[s] / float64(k)), Dims: dims})
		}
		out = append(out,
			model.Point{Metric: "sessions", TS: ts, Value: math.Round(m.Sessions / float64(k))},
			model.Point{Metric: "checkout_errors", TS: ts, Value: math.Round(m.CheckoutErrors / float64(k))},
			model.Point{Metric: "latency_ms", TS: ts, Value: math.Round(m.LatencyMS * g.noise(0.02))})
	}
	return out
}

func round2(v float64) float64 { return math.Round(v*100) / 100 }

// CSVHeader is the header of the replay format read by kpipulse -replay.
const CSVHeader = "ts,metric,value,region,channel"

// CSVLine formats a point for the replay CSV.
func CSVLine(p model.Point) string {
	return fmt.Sprintf("%s,%s,%s,%s,%s", p.TS.UTC().Format(time.RFC3339Nano), p.Metric,
		strings.TrimRight(strings.TrimRight(fmt.Sprintf("%.4f", p.Value), "0"), "."), p.Dims["region"], p.Dims["channel"])
}
