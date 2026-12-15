package summarize

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/ritzjosh08-wq/kpipulse/internal/model"
)

// IncidentFacts is the compact, deterministic view of an incident that a
// summarizer may use. It holds no raw series. Numbers are rounded to the
// precision a person would quote, so summaries can be checked against them.
type IncidentFacts struct {
	IncidentID      string            `json:"incident_id"`
	Metric          string            `json:"metric"`
	OtherMetrics    []string          `json:"other_metrics,omitempty"`
	WindowStart     time.Time         `json:"window_start"`
	WindowEnd       time.Time         `json:"window_end"`
	DurationMinutes float64           `json:"duration_minutes"`
	Status          string            `json:"status"`
	Severity        string            `json:"severity"`
	Direction       string            `json:"direction"` // "drop" or "spike"
	Actual          float64           `json:"actual"`
	Expected        float64           `json:"expected"`
	DeviationPct    float64           `json:"deviation_pct"` // signed
	AnomalyCount    int               `json:"anomaly_count"`
	Detectors       []DetectorFact    `json:"detectors"`
	TopSegments     []SegmentFact     `json:"top_segments,omitempty"`
	DrillDown       []string          `json:"drill_down,omitempty"` // e.g. ["region=eu", "channel=mobile"]
	Correlated      []CorrelationFact `json:"correlated,omitempty"`
}

// DetectorFact says how often a detector voted and how strongly.
type DetectorFact struct {
	Name      string  `json:"name"`
	Votes     int     `json:"votes"`      // anomalous buckets it took part in
	PeakScore float64 `json:"peak_score"` // largest |score| of those buckets
}

// SegmentFact is one segment that explains the change.
type SegmentFact struct {
	Segment         string  `json:"segment"` // "region=eu / channel=mobile"
	Actual          float64 `json:"actual"`
	Expected        float64 `json:"expected"`
	ContributionPct float64 `json:"contribution_pct"` // share of the total change
	Surprise        float64 `json:"surprise"`
}

// CorrelationFact is a metric that moved with the anomalous one.
type CorrelationFact struct {
	Metric     string  `json:"metric"`
	R          float64 `json:"r"`
	LagMinutes float64 `json:"lag_minutes"` // positive: Metric moved first
	Relation   string  `json:"relation"`    // "leads", "lags" or "moves with"
}

// Limits on how much of an incident goes into the facts.
const (
	maxSegments     = 3
	maxCorrelations = 3
)

// FactsFrom builds the facts of an incident. step is the bucket width,
// used to turn correlation lags into minutes.
func FactsFrom(in *model.Incident, step time.Duration) IncidentFacts {
	f := IncidentFacts{
		IncidentID:   in.ID,
		WindowStart:  in.Start.UTC(),
		WindowEnd:    in.End.UTC(),
		Status:       string(in.State),
		Severity:     in.Severity.String(),
		AnomalyCount: len(in.Anomalies),
	}
	// The primary metric is the one the root-cause report explains, so its
	// segments and correlations describe it; otherwise the first metric.
	switch {
	case in.RootCause != nil && in.RootCause.Metric != "" && in.HasMetric(in.RootCause.Metric):
		f.Metric = in.RootCause.Metric
	case len(in.Metrics) > 0:
		f.Metric = in.Metrics[0]
	}
	if d := in.End.Sub(in.Start) + step; d > 0 {
		f.DurationMinutes = round(d.Minutes(), 0)
	}

	// The peak: the anomaly of the primary metric with the largest |score|.
	var peak *model.Anomaly
	votes := map[string]*DetectorFact{}
	for i := range in.Anomalies {
		a := &in.Anomalies[i]
		if f.Metric == "" {
			f.Metric = a.Metric
		}
		if a.Metric == f.Metric && (peak == nil || math.Abs(a.Score) > math.Abs(peak.Score)) {
			peak = a
		}
		for _, name := range strings.Split(a.Detector, "+") {
			if name = strings.TrimSpace(name); name == "" {
				continue
			}
			d := votes[name]
			if d == nil {
				d = &DetectorFact{Name: name}
				votes[name] = d
			}
			d.Votes++
			d.PeakScore = math.Max(d.PeakScore, round(math.Abs(a.Score), 1))
		}
	}
	for _, m := range in.Metrics {
		if m != f.Metric {
			f.OtherMetrics = append(f.OtherMetrics, m)
		}
	}
	for _, d := range votes {
		f.Detectors = append(f.Detectors, *d)
	}
	sort.Slice(f.Detectors, func(i, j int) bool {
		if f.Detectors[i].Votes != f.Detectors[j].Votes {
			return f.Detectors[i].Votes > f.Detectors[j].Votes
		}
		return f.Detectors[i].Name < f.Detectors[j].Name
	})

	actual, expected := 0.0, 0.0
	if peak != nil {
		actual, expected = peak.Value, peak.Expected
		f.Direction = peak.Direction()
	}
	rc := in.RootCause
	// the root-cause bucket is the one explained; a report without values
	// (no breakdown possible) keeps the peak anomaly's numbers
	if rc != nil && rc.Metric == f.Metric && (rc.Actual != 0 || rc.Expected != 0) {
		actual, expected = rc.Actual, rc.Expected
		if rc.Delta < 0 {
			f.Direction = "drop"
		} else if rc.Delta > 0 {
			f.Direction = "spike"
		}
	}
	f.Actual, f.Expected = round(actual, sig(actual)), round(expected, sig(expected))
	if expected != 0 {
		f.DeviationPct = round((actual-expected)/math.Abs(expected)*100, 1)
	}

	if rc != nil && rc.Metric == f.Metric {
		f.TopSegments = topSegments(rc)
		for _, d := range rc.TopPath {
			f.DrillDown = append(f.DrillDown, d.String())
		}
		for i, c := range rc.Correlations {
			if i == maxCorrelations {
				break
			}
			cf := CorrelationFact{Metric: c.Metric, R: round(c.R, 2), LagMinutes: round(float64(c.Lag)*step.Minutes(), 0)}
			switch {
			case c.Lag > 0:
				cf.Relation = "leads"
			case c.Lag < 0:
				cf.Relation = "lags"
			default:
				cf.Relation = "moves with"
			}
			f.Correlated = append(f.Correlated, cf)
		}
	}
	return f
}

// topSegments puts the segment at the end of the engine's drill-down path
// first (that is the root-cause answer the UI shows and the evaluation
// scores), then the segments with the largest |contribution| across all
// dimensions, deepest drill-down first when tied. Ranking purely by
// contribution let a single-dimension slice such as channel=mobile (96%)
// outrank the drill-down answer region=EU / channel=mobile (92%).
func topSegments(rc *model.RootCauseReport) []SegmentFact {
	var all []model.Segment
	var walk func(s model.Segment)
	walk = func(s model.Segment) {
		all = append(all, s)
		for _, c := range s.Children {
			walk(c)
		}
	}
	for _, d := range rc.Dimensions {
		for _, s := range d.Segments {
			walk(s)
		}
	}
	sort.SliceStable(all, func(i, j int) bool {
		ci, cj := round(math.Abs(all[i].Contribution), 3), round(math.Abs(all[j].Contribution), 3)
		if ci != cj {
			return ci > cj
		}
		if len(all[i].Path) != len(all[j].Path) {
			return len(all[i].Path) > len(all[j].Path)
		}
		return all[i].Label() < all[j].Label()
	})
	if len(rc.TopPath) > 0 {
		want := model.Segment{Path: rc.TopPath}.Label()
		for i, s := range all {
			if s.Label() == want {
				all = append([]model.Segment{s}, append(all[:i:i], all[i+1:]...)...)
				break
			}
		}
	}
	var out []SegmentFact
	seen := map[string]bool{}
	for _, s := range all {
		label := s.Label()
		if len(out) == maxSegments {
			break
		}
		if seen[label] || label == "" {
			continue
		}
		seen[label] = true
		out = append(out, SegmentFact{
			Segment:         label,
			Actual:          round(s.Actual, sig(s.Actual)),
			Expected:        round(s.Expected, sig(s.Expected)),
			ContributionPct: round(s.Contribution*100, 1),
			Surprise:        round(s.Surprise, 3),
		})
	}
	return out
}

// JSON renders the facts as compact JSON with a stable field order.
func (f IncidentFacts) JSON() []byte {
	b, _ := json.Marshal(f)
	return b
}

// Hash identifies the facts: a summary written from facts with the same
// hash is still current.
func (f IncidentFacts) Hash() string {
	sum := sha256.Sum256(f.JSON())
	return hex.EncodeToString(sum[:8])
}

// round rounds x to n decimals.
func round(x float64, n int) float64 {
	p := math.Pow(10, float64(n))
	r := math.Round(x*p) / p
	if r == 0 {
		return 0 // no -0
	}
	return r
}

// sig picks the decimals that keep three significant figures (at least
// none): 0.02194 -> 0.0219, 238.6 -> 239.
func sig(x float64) int {
	if x == 0 || math.IsNaN(x) || math.IsInf(x, 0) {
		return 0
	}
	d := 2 - int(math.Floor(math.Log10(math.Abs(x))))
	if d < 0 {
		return 0
	}
	return d
}
