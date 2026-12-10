package main

import (
	"encoding/json"
	"fmt"
	"io"
	"math"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/ritzjosh08-wq/kpipulse/internal/detect"
	"github.com/ritzjosh08-wq/kpipulse/internal/engine"
	"github.com/ritzjosh08-wq/kpipulse/internal/model"
	"github.com/ritzjosh08-wq/kpipulse/internal/store"
)

// Summary describes a replay run.
type Summary struct {
	From         time.Time `json:"from"`
	To           time.Time `json:"to"`
	Events       int64     `json:"events"`
	Late         int64     `json:"late"`
	Rejected     int64     `json:"rejected"`
	Windows      int64     `json:"windows"`
	Anomalies    int64     `json:"anomalies"`
	Incidents    int       `json:"incidents"`
	Dismissed    int       `json:"dismissed"`
	Elapsed      string    `json:"elapsed"`
	EventsPerSec float64   `json:"events_per_sec"`
}

// Episode groups incidents of different KPIs that overlap in time, so a
// stakeholder sees "one problem" instead of three correlated alerts.
type Episode struct {
	Start     time.Time         `json:"start"`
	End       time.Time         `json:"end"`
	KPIs      []string          `json:"kpis"`
	Severity  string            `json:"severity"`
	Cause     string            `json:"cause"`
	Impact    float64           `json:"impact"`
	Measure   string            `json:"impact_measure,omitempty"`
	Incidents []engine.Incident `json:"incidents"`
}

// Report is everything a replay produces.
type Report struct {
	Summary   Summary           `json:"summary"`
	Episodes  []Episode         `json:"episodes"`
	Incidents []engine.Incident `json:"incidents"`
	Anomalies []engine.Anomaly  `json:"anomalies"`
	Series    []model.KPISeries `json:"-"` // full history, for the HTML charts
}

var reportWriters = map[string]func(io.Writer, Report) error{
	"text":     writeText,
	"markdown": writeMarkdown,
	"json":     writeJSONReport,
	"html":     writeHTML,
}

func buildReport(p *engine.Pipeline, from, to time.Time, elapsed time.Duration) Report {
	m := p.Metrics
	r := Report{Summary: Summary{
		From: from, To: to,
		Events: m.EventsIngested.Load(), Late: m.EventsLate.Load(), Rejected: m.EventsRejected.Load(),
		Windows: m.Windows.Load(), Anomalies: m.Anomalies.Load(),
		Elapsed: elapsed.Round(time.Millisecond).String(),
	}, Anomalies: p.Store.Anomalies(store.AnomalyQuery{}),
		Series: p.Store.KPIs(p.Config().History, time.Time{}, time.Time{})}
	if s := elapsed.Seconds(); s > 0 {
		r.Summary.EventsPerSec = math.Round(float64(r.Summary.Events) / s)
	}
	for _, inc := range p.Store.Incidents("") {
		if inc.Status == engine.StatusDismissed {
			r.Summary.Dismissed++
			continue
		}
		r.Incidents = append(r.Incidents, inc)
	}
	sort.Slice(r.Incidents, func(i, j int) bool {
		if !r.Incidents[i].Start.Equal(r.Incidents[j].Start) {
			return r.Incidents[i].Start.Before(r.Incidents[j].Start)
		}
		return r.Incidents[i].ID < r.Incidents[j].ID
	})
	r.Summary.Incidents = len(r.Incidents)
	r.Episodes = episodes(r.Incidents)
	if r.Incidents == nil {
		r.Incidents = []engine.Incident{}
	}
	return r
}

// episodes merges time-overlapping incidents (sorted by start). The
// episode's cause and severity come from its most severe incident; its
// impact is the largest single impact, because correlated KPIs (orders,
// revenue, conversion) describe the same lost money and must not be summed.
func episodes(incs []engine.Incident) []Episode {
	var out []Episode
	for _, inc := range incs {
		if n := len(out); n > 0 && !inc.Start.After(out[n-1].End) {
			e := &out[n-1]
			if inc.End.After(e.End) {
				e.End = inc.End
			}
			e.Incidents = append(e.Incidents, inc)
			continue
		}
		out = append(out, Episode{Start: inc.Start, End: inc.End, Incidents: []engine.Incident{inc}})
	}
	for i := range out {
		e := &out[i]
		best := e.Incidents[0]
		for _, inc := range e.Incidents {
			e.KPIs = append(e.KPIs, inc.KPI+" "+inc.Direction)
			if r := detect.SeverityRank(inc.Severity); r > detect.SeverityRank(best.Severity) ||
				(r == detect.SeverityRank(best.Severity) && math.Abs(float64(inc.PeakScore)) > math.Abs(float64(best.PeakScore))) {
				best = inc
			}
			if inc.ImpactMeasure != "" && inc.Impact.Valid() && math.Abs(float64(inc.Impact)) > math.Abs(e.Impact) {
				e.Impact, e.Measure = float64(inc.Impact), inc.ImpactMeasure
			}
		}
		e.Severity, e.Cause = best.Severity, best.TopCause
	}
	return out
}

func writeJSONReport(w io.Writer, r Report) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(r)
}

func writeText(w io.Writer, r Report) error {
	s := r.Summary
	fmt.Fprintf(w, "KPI Pulse replay  %s → %s UTC\n", fmtTime(s.From), fmtTime(s.To))
	fmt.Fprintf(w, "events %d (late %d, rejected %d) · windows %d · anomalies %d · incidents %d (+%d dismissed blips)\n",
		s.Events, s.Late, s.Rejected, s.Windows, s.Anomalies, s.Incidents, s.Dismissed)
	fmt.Fprintf(w, "processed in %s (%s events/s)\n\n", s.Elapsed, thousands(s.EventsPerSec))
	if len(r.Incidents) == 0 {
		fmt.Fprintln(w, "No incidents detected.")
		return nil
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tKPI\tWINDOW (UTC)\tMIN\tDIR\tSEVERITY\tIMPACT\tTOP CAUSE")
	for _, inc := range r.Incidents {
		fmt.Fprintf(tw, "%s\t%s\t%s–%s\t%d\t%s\t%s\t%s\t%s\n", inc.ID, inc.KPI, inc.Start.Format("15:04"),
			inc.End.Format("15:04"), inc.Buckets, inc.Direction, inc.Severity, impact(inc), inc.TopCause)
	}
	return tw.Flush()
}

func writeMarkdown(w io.Writer, r Report) error {
	s := r.Summary
	var b strings.Builder
	fmt.Fprintf(&b, "# KPI Pulse incident report\n\n")
	fmt.Fprintf(&b, "**Period:** %s – %s UTC · **Events analysed:** %s · **Buckets:** %d\n\n",
		fmtTime(s.From), fmtTime(s.To), thousands(float64(s.Events)), s.Windows)

	fmt.Fprintf(&b, "## Executive summary\n\n")
	if len(r.Episodes) == 0 {
		fmt.Fprintf(&b, "No incidents were detected. All KPIs stayed within their expected ranges.\n")
		_, err := io.WriteString(w, b.String())
		return err
	}
	fmt.Fprintf(&b, "%d separate problem%s caused %d KPI incident%s.", len(r.Episodes), plural(len(r.Episodes)),
		len(r.Incidents), plural(len(r.Incidents)))
	if s.Dismissed == 1 {
		b.WriteString(" 1 short blip was dismissed as noise.")
	} else if s.Dismissed > 1 {
		fmt.Fprintf(&b, " %d short blips were dismissed as noise.", s.Dismissed)
	}
	b.WriteString("\n\n")
	for i, e := range r.Episodes {
		fmt.Fprintf(&b, "%d. **%s–%s UTC (%s, %s):** %s. Likely cause: **%s**.", i+1,
			e.Start.Format("15:04"), e.End.Format("15:04"), minutes(e.End.Sub(e.Start)), e.Severity,
			strings.Join(e.KPIs, ", "), e.Cause)
		if e.Measure != "" {
			fmt.Fprintf(&b, " Estimated %s impact: **%s**.", e.Measure, money(e.Impact))
		}
		b.WriteString("\n")
	}

	fmt.Fprintf(&b, "\n## Incidents\n\n| ID | KPI | When (UTC) | Duration | Severity | Impact | Likely cause |\n|---|---|---|---|---|---|---|\n")
	for _, inc := range r.Incidents {
		fmt.Fprintf(&b, "| %s | %s %s | %s–%s | %s | %s | %s | %s |\n", inc.ID, inc.KPI, inc.Direction,
			inc.Start.Format("15:04"), inc.End.Format("15:04"), minutes(inc.End.Sub(inc.Start)), inc.Severity, impact(inc), inc.TopCause)
	}

	fmt.Fprintf(&b, "\n## Root cause details\n")
	for _, inc := range r.Incidents {
		fmt.Fprintf(&b, "\n### %s: %s %s\n\n", inc.ID, inc.KPI, inc.Direction)
		if len(inc.Causes) == 0 {
			b.WriteString("No single segment explains this change; it was spread across the business.\n")
			continue
		}
		for _, c := range inc.Causes {
			fmt.Fprintf(&b, "**%s** explains %.0f%% of the change.\n\n| %s | Actual | Expected | Explains |\n|---|---|---|---|\n",
				c.Dimension, 100*c.ExplanatoryPower, c.Dimension)
			for _, v := range c.Contributors {
				fmt.Fprintf(&b, "| %s | %s | %s | %.0f%% |\n", v.Value, fnum(float64(v.Actual)), fnum(float64(v.Expected)), 100*v.ExplanatoryPower)
			}
			b.WriteString("\n")
		}
	}
	b.WriteString("\n_Method: Holt + MAD + CUSUM voting ensemble; root cause by counterfactual Adtributor (explanatory power = share of the deviation removed if that segment had behaved as expected)._\n")
	_, err := io.WriteString(w, b.String())
	return err
}

func impact(inc engine.Incident) string {
	if inc.ImpactMeasure == "" || !inc.Impact.Valid() {
		return "–"
	}
	if inc.ImpactMeasure == "revenue" {
		return money(float64(inc.Impact))
	}
	return fmt.Sprintf("%s %s", fnum(float64(inc.Impact)), inc.ImpactMeasure)
}

func money(v float64) string {
	sign := "+"
	if v < 0 {
		sign = "−"
	}
	return sign + "$" + thousands(math.Abs(v))
}

func thousands(v float64) string {
	s := fmt.Sprintf("%.0f", math.Round(v))
	neg := strings.HasPrefix(s, "-")
	s = strings.TrimPrefix(s, "-")
	var out []byte
	for i := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			out = append(out, ',')
		}
		out = append(out, s[i])
	}
	if neg {
		return "-" + string(out)
	}
	return string(out)
}

func fnum(v float64) string {
	switch {
	case math.IsNaN(v) || math.IsInf(v, 0):
		return "–"
	case math.Abs(v) >= 1000:
		return thousands(v)
	case math.Abs(v) >= 10:
		return fmt.Sprintf("%.1f", v)
	default:
		return fmt.Sprintf("%.2f", v)
	}
}

func minutes(d time.Duration) string { return fmt.Sprintf("%d min", int(d.Minutes())) }

func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

func fmtTime(t time.Time) string {
	if t.IsZero() {
		return "–"
	}
	return t.UTC().Format("2006-01-02 15:04")
}
