// Package sim generates realistic e-commerce traffic with scripted
// incidents, so KPI Pulse can be demonstrated and tested end to end
// without a real data source.
//
// Every simulated minute produces 36 pre-aggregated rows
// (4 regions × 3 devices × 3 channels) with sessions, orders, revenue and
// total checkout milliseconds.
// Traffic follows a daily sine wave (±30%) and a weekly pattern (busier
// weekends, blended smoothly across midnight) with Poisson noise.
// Conversion depends on device and channel; average order value depends on
// region. Three scripted incidents come with ground-truth labels, so
// detection accuracy can be measured.
package sim

import (
	"math"
	"math/rand"
	"time"

	"github.com/ritzjosh08-wq/kpipulse/internal/stream"
)

// share is a dimension value with its fraction of traffic.
type share struct {
	name string
	frac float64
}

var (
	regions = []share{{"us", 0.40}, {"eu", 0.30}, {"apac", 0.20}, {"latam", 0.10}}
	devices = []share{{"ios", 0.35}, {"android", 0.40}, {"web", 0.25}}
	// channels share of sessions
	channels = []share{{"organic", 0.50}, {"paid", 0.30}, {"email", 0.20}}

	deviceConversion  = map[string]float64{"ios": 0.035, "android": 0.030, "web": 0.025}
	channelConversion = map[string]float64{"organic": 1.0, "paid": 0.8, "email": 1.4}
	regionAOV         = map[string]float64{"us": 85, "eu": 70, "apac": 60, "latam": 45}
	// regionLatency is the mean checkout latency in milliseconds.
	regionLatency = map[string]float64{"us": 750, "eu": 820, "apac": 900, "latam": 980}
)

// Incident is a scripted problem injected into the traffic, with the
// ground truth a perfect detector would report.
type Incident struct {
	Name        string   `json:"name"`
	Description string   `json:"description"`
	StartMinute int      `json:"start_minute"`
	Minutes     int      `json:"minutes"`
	KPIs        []string `json:"kpis"`  // KPIs that truly move
	Cause       string   `json:"cause"` // expected top root cause, e.g. "device=android"
	Drill       string   `json:"drill,omitempty"`
}

// Active reports whether the incident affects the given minute.
func (i Incident) Active(minute int) bool {
	return minute >= i.StartMinute && minute < i.StartMinute+i.Minutes
}

// Affects reports whether the incident moves kpi.
func (i Incident) Affects(kpi string) bool {
	for _, k := range i.KPIs {
		if k == kpi {
			return true
		}
	}
	return false
}

// The scripted incidents.
var (
	// AndroidOutage breaks android payments: conversion × 0.1 for 25 minutes.
	AndroidOutage = Incident{
		Name:        "android_payment_outage",
		Description: "Android payment SDK outage: android conversion drops to 10% of normal",
		StartMinute: 300, Minutes: 25,
		KPIs:  []string{"orders", "revenue", "conversion_rate"},
		Cause: "device=android",
	}
	// BotTraffic triples paid sessions that never buy for 20 minutes.
	BotTraffic = Incident{
		Name:        "paid_bot_traffic",
		Description: "Bot traffic on paid channel: paid sessions x3, paid conversion /3",
		StartMinute: 450, Minutes: 20,
		KPIs:  []string{"sessions", "conversion_rate"},
		Cause: "channel=paid",
	}
	// EUCheckoutLatency slows checkout for EU mobile apps: EU ios and
	// android checkout latency × 4 for 15 minutes. Region alone explains
	// it; drilling into region=eu shows it is the mobile devices.
	EUCheckoutLatency = Incident{
		Name:        "eu_mobile_checkout_latency",
		Description: "EU checkout latency on mobile apps: EU ios+android checkout takes 4x longer",
		StartMinute: 520, Minutes: 15,
		KPIs:  []string{"checkout_latency_ms"},
		Cause: "region=eu",
		Drill: "device",
	}
)

// Incidents lists the scripted incidents in order.
func Incidents() []Incident { return []Incident{AndroidOutage, BotTraffic, EUCheckoutLatency} }

// Truth reports whether kpi is truly anomalous at minute (ground truth for
// precision/recall). Quiet generators have no incidents.
func (g *Generator) Truth(kpi string, minute int) bool {
	if g.cfg.Quiet {
		return false
	}
	for _, inc := range Incidents() {
		if inc.Active(minute) && inc.Affects(kpi) {
			return true
		}
	}
	return false
}

// weekday multipliers, Monday first: weekends are busier.
var weekly = [7]float64{1.00, 0.97, 0.96, 0.99, 1.04, 1.15, 1.12}

// Config controls the generator.
type Config struct {
	Start          time.Time // timestamp of minute 0 (default 2026-01-05 00:00 UTC)
	Seed           int64     // random seed, for reproducible runs
	SessionsPerMin float64   // average sessions per minute (default 10,000)
	Quiet          bool      // disable the scripted incidents
}

// Generator produces traffic minute by minute. It is not safe for
// concurrent use.
type Generator struct {
	cfg    Config
	rng    *rand.Rand
	minute int
}

// New creates a generator.
func New(cfg Config) *Generator {
	if cfg.Start.IsZero() {
		cfg.Start = time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC)
	}
	if cfg.SessionsPerMin <= 0 {
		cfg.SessionsPerMin = 10000
	}
	return &Generator{cfg: cfg, rng: rand.New(rand.NewSource(cfg.Seed))}
}

// Minute returns the index of the next minute Next will generate.
func (g *Generator) Minute() int { return g.minute }

// Time returns the timestamp of the given minute.
func (g *Generator) Time(minute int) time.Time {
	return g.cfg.Start.Add(time.Duration(minute) * time.Minute)
}

// Next generates the 36 rows of the next minute.
func (g *Generator) Next() []stream.Event {
	m := g.minute
	g.minute++
	base := g.Time(m)
	// Daily seasonality: lowest at midnight, highest at noon. The weekly
	// factor blends from today's to tomorrow's value over the day, so
	// there is no step at midnight.
	season := 1 + 0.3*math.Sin(2*math.Pi*float64(m%1440)/1440-math.Pi/2)
	day := (int(base.Weekday()) + 6) % 7 // Monday = 0
	frac := float64(base.Hour()*60+base.Minute()) / 1440
	season *= weekly[day]*(1-frac) + weekly[(day+1)%7]*frac
	android := !g.cfg.Quiet && AndroidOutage.Active(m)
	bots := !g.cfg.Quiet && BotTraffic.Active(m)
	euLatency := !g.cfg.Quiet && EUCheckoutLatency.Active(m)

	events := make([]stream.Event, 0, len(regions)*len(devices)*len(channels))
	row := 0
	for _, r := range regions {
		for _, d := range devices {
			for _, c := range channels {
				lambda := g.cfg.SessionsPerMin * season * r.frac * d.frac * c.frac
				conv := deviceConversion[d.name] * channelConversion[c.name]
				if android && d.name == "android" {
					conv *= 0.1
				}
				if bots && c.name == "paid" {
					lambda *= 3
					conv /= 3
				}
				sessions := g.poisson(lambda)
				orders := g.poisson(sessions * conv)
				revenue, checkout := 0.0, 0.0
				if orders > 0 {
					aov := regionAOV[r.name] * (1 + 0.15*g.rng.NormFloat64()/math.Sqrt(orders))
					revenue = math.Round(math.Max(0, orders*aov)*100) / 100
					// Latency rises a little with load.
					lat := regionLatency[r.name] * (1 + 0.2*(season-1))
					if euLatency && r.name == "eu" && d.name != "web" {
						lat *= 4
					}
					lat *= 1 + 0.25*g.rng.NormFloat64()/math.Sqrt(orders)
					checkout = math.Round(math.Max(0, orders*lat))
				}
				events = append(events, stream.Event{
					// Spread rows over the minute so they look like a live feed.
					Time:     base.Add(time.Duration(row) * time.Second),
					Dims:     map[string]string{"region": r.name, "device": d.name, "channel": c.name},
					Measures: map[string]float64{"sessions": sessions, "orders": orders, "revenue": revenue, "checkout_ms": checkout},
				})
				row++
			}
		}
	}
	return events
}

// poisson draws a Poisson variate: Knuth's method for small means, a
// rounded normal approximation for large ones.
func (g *Generator) poisson(lambda float64) float64 {
	if lambda <= 0 {
		return 0
	}
	if lambda > 30 {
		return math.Max(0, math.Round(lambda+math.Sqrt(lambda)*g.rng.NormFloat64()))
	}
	l, k, p := math.Exp(-lambda), 0.0, 1.0
	for {
		p *= g.rng.Float64()
		if p <= l {
			return k
		}
		k++
	}
}
