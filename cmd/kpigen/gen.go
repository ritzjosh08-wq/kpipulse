package main

import (
	"fmt"
	"strings"
	"time"

	"github.com/ritzjosh08-wq/kpipulse/internal/demo"
	"github.com/ritzjosh08-wq/kpipulse/internal/model"
)

// The data model lives in internal/demo so that kpipulse -demo and kpigen
// produce the same shop.
type (
	// Scenario is a scripted incident.
	Scenario = demo.Scenario
	// Segment is one region × channel × device slice of traffic.
	Segment = demo.Segment
)

var (
	// Scenarios by name.
	Scenarios = demo.Scenarios
	// Segments of the synthetic shop.
	Segments = demo.Segments
	// ScenarioNames lists the scenarios, comma separated.
	ScenarioNames = demo.ScenarioNames
)

// Generator wraps demo.Generator with one optional incident window.
type Generator struct {
	*demo.Generator
	Scenario       Scenario
	IncFrom, IncTo time.Time
}

// NewGenerator returns a generator. A zero incident window disables the
// incident.
func NewGenerator(seed uint64, sc Scenario, from, to time.Time, perBucket int) *Generator {
	g := &Generator{Generator: demo.NewGenerator(seed, perBucket), Scenario: sc, IncFrom: from, IncTo: to}
	if !from.IsZero() && to.After(from) {
		g.Schedule(sc, from, to)
	}
	return g
}

// CSVHeader is the header of the replay format read by kpipulse -replay.
const CSVHeader = "ts,metric,value,region,channel,device"

// CSVLine formats a point for the replay CSV.
func CSVLine(p model.Point) string {
	return fmt.Sprintf("%s,%s,%s,%s,%s,%s", p.TS.UTC().Format(time.RFC3339Nano), p.Metric,
		strings.TrimRight(strings.TrimRight(fmt.Sprintf("%.4f", p.Value), "0"), "."), p.Dims["region"], p.Dims["channel"], p.Dims["device"])
}
