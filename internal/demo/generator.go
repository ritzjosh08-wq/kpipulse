// Package demo generates realistic synthetic KPI data for demos, tests
// and load generation: six e-commerce KPIs (revenue, orders,
// conversion_rate, signups, checkout_errors, p95_latency_ms) split by
// region, channel and device, with daily and weekly seasonality, noise and
// scripted incidents. Runner streams it into a live pipeline with time
// compressed, so an injected incident is detected within seconds.
package demo

import (
	"math"
	"math/rand/v2"
	"sort"
	"strings"
	"time"

	"github.com/ritzjosh08-wq/kpipulse/internal/model"
)

// Metric names produced by the generator.
const (
	Revenue        = "revenue"
	Orders         = "orders"
	ConversionRate = "conversion_rate"
	Signups        = "signups"
	CheckoutErrors = "checkout_errors"
	P95LatencyMS   = "p95_latency_ms"
)

// Metrics lists the generated metrics in display order.
var Metrics = []string{Revenue, Orders, ConversionRate, Signups, CheckoutErrors, P95LatencyMS}

// Segment is one region × channel × device slice of traffic.
type Segment struct {
	Region, Channel, Device string
	Share                   float64 // of sessions
	Conversion              float64 // baseline conversion rate, percent
	AOV                     float64 // average order value, $
	Latency                 float64 // baseline p95 checkout latency, ms
}

// Dims returns the segment as point dimensions.
func (s Segment) Dims() map[string]string {
	return map[string]string{"region": s.Region, "channel": s.Channel, "device": s.Device}
}

// Segments of the synthetic shop; shares sum to 1.
var Segments = func() []Segment {
	regions := []struct {
		name         string
		share, aov   float64
		latencyScale float64
	}{{"EU", 0.38, 61, 1.0}, {"US", 0.42, 72, 0.92}, {"APAC", 0.20, 49, 1.18}}
	devices := []struct {
		channel, device      string
		share, conv, latency float64
	}{
		{"web", "desktop", 0.40, 3.6, 420},
		{"web", "tablet", 0.07, 2.6, 470},
		{"mobile", "ios", 0.30, 2.9, 520},
		{"mobile", "android", 0.23, 2.3, 610},
	}
	var out []Segment
	for _, r := range regions {
		for _, d := range devices {
			out = append(out, Segment{Region: r.name, Channel: d.channel, Device: d.device,
				Share: r.share * d.share, Conversion: d.conv, AOV: r.aov, Latency: d.latency * r.latencyScale})
		}
	}
	return out
}()

// Values are one segment's KPIs for one minute.
type Values struct {
	Sessions   float64
	Conversion float64 // percent
	Orders     float64
	Revenue    float64
	Signups    float64
	Errors     float64
	Latency    float64 // p95, ms
}

// Scenario is a scripted incident.
type Scenario struct {
	Name        string
	Title       string
	Description string
	// Effect changes one segment's values while the incident is active;
	// ramp rises from 0 to 1 over the first three minutes.
	Effect func(s Segment, v *Values, ramp float64)
}

// Scenarios by name.
var Scenarios = map[string]Scenario{
	"none": {Name: "none", Title: "No incident", Description: "normal traffic only", Effect: func(Segment, *Values, float64) {}},
	"payment-outage": {
		Name:        "payment-outage",
		Title:       "EU mobile payment failure",
		Description: "the payment gateway fails for mobile checkouts in region=EU: EU mobile orders, revenue and conversion collapse, checkout errors spike and p95 latency rises",
		Effect: func(s Segment, v *Values, ramp float64) {
			if s.Region != "EU" || s.Channel != "mobile" {
				return
			}
			keep := 1 - 0.92*ramp
			v.Orders *= keep
			v.Revenue *= keep
			v.Conversion *= keep
			v.Errors += 24 * ramp
			v.Latency *= 1 + 0.9*ramp
		},
	},
	"traffic-drop": {
		Name:        "traffic-drop",
		Title:       "Traffic drop",
		Description: "a campaign link breaks: sessions fall 35% everywhere, so orders, revenue and signups drop while conversion holds",
		Effect: func(_ Segment, v *Values, ramp float64) {
			keep := 1 - 0.35*ramp
			v.Sessions *= keep
			v.Orders *= keep
			v.Revenue *= keep
			v.Signups *= keep
		},
	},
	"latency-regression": {
		Name:        "latency-regression",
		Title:       "Android latency regression",
		Description: "a bad Android release in region=US doubles p95 checkout latency and costs some conversions",
		Effect: func(s Segment, v *Values, ramp float64) {
			if s.Region != "US" || s.Device != "android" {
				return
			}
			v.Latency *= 1 + 1.3*ramp
			v.Conversion *= 1 - 0.18*ramp
			v.Orders *= 1 - 0.18*ramp
			v.Revenue *= 1 - 0.18*ramp
		},
	},
}

// ScenarioNames lists the scenarios, comma separated.
func ScenarioNames() string {
	names := make([]string, 0, len(Scenarios))
	for n := range Scenarios {
		names = append(names, n)
	}
	sort.Strings(names)
	return strings.Join(names, ", ")
}

// Window schedules a scenario between From (inclusive) and To (exclusive).
type Window struct {
	Scenario Scenario
	From, To time.Time
}

// Generator produces one minute of points at a time. It is deterministic
// for a seed and the same sequence of calls. It is not safe for
// concurrent use.
type Generator struct {
	PerBucket int // points per metric and segment per minute
	rng       *rand.Rand
	windows   []Window
}

// NewGenerator returns a generator; perBucket splits each minute into
// that many points (at least 1).
func NewGenerator(seed uint64, perBucket int) *Generator {
	return &Generator{PerBucket: max(1, perBucket), rng: rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))}
}

// Schedule adds an incident window.
func (g *Generator) Schedule(sc Scenario, from, to time.Time) {
	g.windows = append(g.windows, Window{Scenario: sc, From: from, To: to})
}

// Windows returns the scheduled incident windows.
func (g *Generator) Windows() []Window { return append([]Window(nil), g.windows...) }

// Active reports the scenarios active at t with their ramps.
func (g *Generator) Active(t time.Time) []Active {
	var out []Active
	for _, w := range g.windows {
		if !t.Before(w.From) && t.Before(w.To) {
			out = append(out, Active{Scenario: w.Scenario, Ramp: math.Min(1, (t.Sub(w.From).Minutes()+1)/3)})
		}
	}
	return out
}

// Active is a scenario in effect, with its ramp in (0, 1].
type Active struct {
	Scenario Scenario
	Ramp     float64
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
	week := float64(t.Weekday())*24 + float64(t.Hour()) + float64(t.Minute())/60
	return 1 + 0.05*math.Cos(2*math.Pi*(week-12)/168)
}

// Load is the traffic multiplier at t (about 0.3 at night, 1.3 at peak).
func Load(t time.Time) float64 { return daily(t) * weekly(t) }

func (g *Generator) noise(sd float64) float64 { return 1 + sd*g.rng.NormFloat64() }

// Minute computes every segment's values for the minute starting at t.
func (g *Generator) Minute(t time.Time) []Values {
	load := Load(t)
	active := g.Active(t)
	out := make([]Values, len(Segments))
	for i, s := range Segments {
		v := Values{Sessions: 2400 * load * s.Share * g.noise(0.03)}
		v.Conversion = s.Conversion * (1 + 0.08*(load-1)) * g.noise(0.04)
		v.Orders = v.Sessions * v.Conversion / 100
		v.Revenue = v.Orders * s.AOV * g.noise(0.03)
		v.Signups = v.Sessions * 0.011 * g.noise(0.06)
		mean := 0.8 + v.Orders*0.05
		v.Errors = math.Max(0, mean+0.6*math.Sqrt(mean)*g.rng.NormFloat64())
		v.Latency = s.Latency * (0.92 + 0.12*load) * g.noise(0.04)
		for _, a := range active {
			a.Scenario.Effect(s, &v, a.Ramp)
		}
		out[i] = v
	}
	return out
}

// Points returns the minute starting at t as points: additive metrics are
// split into PerBucket parts spread over the minute; rates and latencies
// are sampled PerBucket times.
func (g *Generator) Points(t time.Time) []model.Point {
	vals := g.Minute(t)
	k := g.PerBucket
	out := make([]model.Point, 0, k*len(Segments)*len(Metrics))
	for i := 0; i < k; i++ {
		ts := t.Add(time.Duration(i) * time.Minute / time.Duration(k))
		for j, s := range Segments {
			v := vals[j]
			dims := s.Dims()
			part := float64(k)
			out = append(out,
				model.Point{Metric: Revenue, TS: ts, Value: round(v.Revenue/part, 2), Dims: dims},
				model.Point{Metric: Orders, TS: ts, Value: round(v.Orders/part, 3), Dims: dims},
				model.Point{Metric: ConversionRate, TS: ts, Value: round(v.Conversion*g.noise(0.01), 3), Dims: dims},
				model.Point{Metric: Signups, TS: ts, Value: round(v.Signups/part, 3), Dims: dims},
				model.Point{Metric: CheckoutErrors, TS: ts, Value: round(v.Errors/part, 3), Dims: dims},
				model.Point{Metric: P95LatencyMS, TS: ts, Value: math.Round(v.Latency * g.noise(0.015)), Dims: dims},
			)
		}
	}
	return out
}

func round(v float64, digits int) float64 {
	p := math.Pow(10, float64(digits))
	return math.Round(v*p) / p
}
