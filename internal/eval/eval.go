// Package eval measures KPI Pulse against the simulator's ground truth:
// point-level precision/recall/F1, whether each scripted incident was
// detected and correctly explained, false incidents and throughput. It
// backs both the end-to-end tests and the `kpipulse bench` command.
package eval

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/ritzjosh08-wq/kpipulse/internal/detect"
	"github.com/ritzjosh08-wq/kpipulse/internal/engine"
	"github.com/ritzjosh08-wq/kpipulse/internal/model"
	"github.com/ritzjosh08-wq/kpipulse/internal/sim"
)

// Warmup is how many minutes are excluded from point-level scoring while
// detectors learn.
const Warmup = 60

// IncidentResult is how one scripted incident was handled.
type IncidentResult struct {
	Name       string   `json:"name"`
	Detected   bool     `json:"detected"`   // at least one affected KPI raised a real incident
	KPIs       []string `json:"kpis"`       // affected KPIs with a real incident
	CauseOK    bool     `json:"cause_ok"`   // top cause matched on every detected KPI
	DrillOK    bool     `json:"drill_ok"`   // drill-down dimension matched (true if none expected)
	DelayMin   int      `json:"delay_min"`  // minutes from start to first detection
	TopCauses  []string `json:"top_causes"` // what the engine blamed, per KPI
	IncidentID []string `json:"incident_ids"`
}

// Result summarises one evaluation run.
type Result struct {
	Seed           int64            `json:"seed"`
	Minutes        int              `json:"minutes"`
	Events         int              `json:"events"`
	Elapsed        time.Duration    `json:"elapsed_ns"`
	Points         detect.Accuracy  `json:"points"`
	Incidents      []IncidentResult `json:"incidents"`
	FalseIncidents []string         `json:"false_incidents"`
	Pipeline       *engine.Pipeline `json:"-"`
}

// EventsPerSecond is ingest throughput including analysis.
func (r Result) EventsPerSecond() float64 { return float64(r.Events) / r.Elapsed.Seconds() }

// Run replays minutes of simulated traffic through a fresh pipeline.
func Run(cfg engine.Config, sc sim.Config, minutes int) (Result, error) {
	p, err := engine.NewPipeline(cfg)
	if err != nil {
		return Result{}, err
	}
	g := sim.New(sc)
	res := Result{Seed: sc.Seed, Minutes: minutes, Pipeline: p}
	start := g.Time(0)
	p.OnBucket = func(br engine.BucketResult) {
		m := int(br.Start.Sub(start) / time.Minute)
		if m < Warmup || br.Start.IsZero() {
			return
		}
		for kpi, pt := range br.Points {
			res.Points.Add(pt.Anomaly, g.Truth(kpi, m))
		}
	}
	began := time.Now()
	for g.Minute() < minutes {
		for _, e := range g.Next() {
			if err := p.Ingest(e); err != nil {
				return res, fmt.Errorf("ingest minute %d: %w", g.Minute(), err)
			}
			res.Events++
		}
	}
	p.Flush()
	res.Elapsed = time.Since(began)

	incs := p.Store.Incidents("")
	explained := map[string]bool{}
	if !sc.Quiet {
		for _, si := range sim.Incidents() {
			if si.StartMinute >= minutes {
				continue
			}
			ir := judge(si, incs, g, p.Config().IncidentGap)
			for _, id := range ir.IncidentID {
				explained[id] = true
			}
			res.Incidents = append(res.Incidents, ir)
		}
	}
	for _, inc := range incs {
		if inc.Status != model.StatusDismissed && !explained[inc.ID] {
			res.FalseIncidents = append(res.FalseIncidents, fmt.Sprintf("%s %s@%s", inc.ID, inc.KPI, inc.Start.Format("15:04")))
		}
	}
	sort.Strings(res.FalseIncidents)
	return res, nil
}

func judge(si sim.Incident, incs []model.Incident, g *sim.Generator, gap int) IncidentResult {
	from := g.Time(si.StartMinute)
	to := g.Time(si.StartMinute + si.Minutes + gap)
	ir := IncidentResult{Name: si.Name, CauseOK: true, DrillOK: si.Drill == "", DelayMin: -1}
	for _, inc := range incs {
		if inc.Status == model.StatusDismissed || !si.Affects(inc.KPI) || !inc.Start.Before(to) || !inc.End.After(from) {
			continue
		}
		ir.Detected = true
		ir.KPIs = append(ir.KPIs, inc.KPI)
		ir.IncidentID = append(ir.IncidentID, inc.ID)
		ir.TopCauses = append(ir.TopCauses, inc.KPI+": "+inc.TopCause)
		top := ""
		if len(inc.Causes) > 0 && len(inc.Causes[0].Contributors) > 0 {
			top = inc.Causes[0].Dimension + "=" + inc.Causes[0].Contributors[0].Value
			if d := inc.Causes[0].Drill; d != nil && d.Dimension == si.Drill {
				ir.DrillOK = true
			}
		}
		ir.CauseOK = ir.CauseOK && top == si.Cause
		if delay := int(inc.Start.Sub(from) / time.Minute); ir.DelayMin < 0 || delay < ir.DelayMin {
			ir.DelayMin = delay
		}
	}
	ir.CauseOK = ir.CauseOK && ir.Detected
	sort.Strings(ir.KPIs)
	return ir
}

// Summary aggregates several runs.
type Summary struct {
	Runs            int             `json:"runs"`
	Points          detect.Accuracy `json:"points"`
	Incidents       int             `json:"incidents"`
	Detected        int             `json:"detected"`
	CauseOK         int             `json:"cause_ok"`
	DrillOK         int             `json:"drill_ok"`
	FalseIncidents  int             `json:"false_incidents"`
	KPIHours        float64         `json:"kpi_hours"`
	MeanDelayMin    float64         `json:"mean_delay_min"`
	EventsPerSecond float64         `json:"events_per_second"`
}

// Summarize aggregates results.
func Summarize(rs []Result) Summary {
	var s Summary
	var delays, delayN, events int
	var elapsed time.Duration
	for _, r := range rs {
		s.Runs++
		s.Points.TP += r.Points.TP
		s.Points.FP += r.Points.FP
		s.Points.FN += r.Points.FN
		s.Points.TN += r.Points.TN
		s.FalseIncidents += len(r.FalseIncidents)
		s.KPIHours += float64(len(r.Pipeline.Config().KPIs)*r.Minutes) / 60
		events += r.Events
		elapsed += r.Elapsed
		for _, ir := range r.Incidents {
			s.Incidents++
			if ir.Detected {
				s.Detected++
				delays += ir.DelayMin
				delayN++
			}
			if ir.CauseOK {
				s.CauseOK++
			}
			if ir.DrillOK {
				s.DrillOK++
			}
		}
	}
	if delayN > 0 {
		s.MeanDelayMin = float64(delays) / float64(delayN)
	}
	if elapsed > 0 {
		s.EventsPerSecond = float64(events) / elapsed.Seconds()
	}
	return s
}

// String renders the summary as a short report.
func (s Summary) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "runs                 %d\n", s.Runs)
	fmt.Fprintf(&b, "point precision      %.3f\n", s.Points.Precision())
	fmt.Fprintf(&b, "point recall         %.3f\n", s.Points.Recall())
	fmt.Fprintf(&b, "point F1             %.3f\n", s.Points.F1())
	fmt.Fprintf(&b, "incidents detected   %d/%d (mean delay %.1f min)\n", s.Detected, s.Incidents, s.MeanDelayMin)
	fmt.Fprintf(&b, "root cause correct   %d/%d\n", s.CauseOK, s.Incidents)
	fmt.Fprintf(&b, "drill-down correct   %d/%d\n", s.DrillOK, s.Incidents)
	fmt.Fprintf(&b, "false incidents      %d in %.0f KPI-hours\n", s.FalseIncidents, s.KPIHours)
	fmt.Fprintf(&b, "throughput           %.0f events/s (with analysis)\n", s.EventsPerSecond)
	return b.String()
}
