package engine

import (
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/ritzjosh08-wq/kpipulse/internal/detect"
	"github.com/ritzjosh08-wq/kpipulse/internal/num"
	"github.com/ritzjosh08-wq/kpipulse/internal/rootcause"
)

// Incident statuses.
const (
	// StatusOpen means the incident is ongoing.
	StatusOpen = "open"
	// StatusResolved means the KPI has been normal for incident_gap buckets.
	StatusResolved = "resolved"
	// StatusDismissed means the incident was too short to matter (a blip).
	StatusDismissed = "dismissed"
)

// escalateAfter is how many buckets an incident may last before it is
// escalated to at least "major", however small each anomaly is.
const escalateAfter = 10

// Incident groups consecutive anomalies of one KPI into a single event
// that a human can act on.
type Incident struct {
	ID            string            `json:"id"`
	KPI           string            `json:"kpi"`
	Status        string            `json:"status"`
	Start         time.Time         `json:"start"`
	End           time.Time         `json:"end"`
	Buckets       int               `json:"buckets"`
	Direction     string            `json:"direction"`
	Severity      string            `json:"severity"`
	PeakScore     num.Float         `json:"peak_score"`
	Impact        num.Float         `json:"impact"` // cumulative over all buckets
	ImpactMeasure string            `json:"impact_measure,omitempty"`
	TopCause      string            `json:"top_cause"`
	Causes        []rootcause.Cause `json:"causes"`

	quiet   int // buckets since the last anomaly
	run     int // current run of consecutive anomalous buckets
	longest int // longest run so far; decides dismissed vs resolved
}

// IncidentTracker turns a stream of anomalies into incidents. It is driven
// by the pipeline goroutine and is not safe for concurrent use.
type IncidentTracker struct {
	gap, minBuckets int
	open            map[string]*Incident // by KPI
	seq             int
}

// NewIncidentTracker resolves incidents after gap quiet buckets and
// dismisses those that never had minBuckets consecutive anomalous buckets:
// two unrelated one-minute blips close together are noise, not an incident.
func NewIncidentTracker(gap, minBuckets int) *IncidentTracker {
	return &IncidentTracker{gap: max(gap, 1), minBuckets: max(minBuckets, 1), open: map[string]*Incident{}}
}

// MinBuckets returns how many anomalous buckets confirm an incident.
func (t *IncidentTracker) MinBuckets() int { return t.minBuckets }

// Observe folds one bucket's anomalies into incidents, stamps each anomaly
// with its IncidentID, and returns snapshots of every incident that changed.
func (t *IncidentTracker) Observe(end time.Time, anomalies []Anomaly) []Incident {
	var changed []Incident
	hit := map[string]bool{}
	for i := range anomalies {
		a := &anomalies[i]
		hit[a.KPI] = true
		inc, ok := t.open[a.KPI]
		if !ok {
			t.seq++
			inc = &Incident{
				ID: fmt.Sprintf("INC-%04d", t.seq), KPI: a.KPI, Status: StatusOpen,
				Start: a.Time, Direction: a.Direction, Severity: a.Severity,
				ImpactMeasure: a.ImpactMeasure, PeakScore: num.Float(0), Causes: []rootcause.Cause{},
			}
			t.open[a.KPI] = inc
		}
		if inc.quiet > 0 {
			inc.run = 0
		}
		inc.Buckets++
		inc.run++
		inc.longest = max(inc.longest, inc.run)
		inc.End = end
		inc.quiet = 0
		if a.Impact.Valid() {
			inc.Impact += a.Impact
		}
		if detect.SeverityRank(a.Severity) > detect.SeverityRank(inc.Severity) {
			inc.Severity = a.Severity
		}
		if inc.Buckets >= escalateAfter && detect.SeverityRank(inc.Severity) < detect.SeverityRank("major") {
			inc.Severity = "major"
		}
		if s := math.Abs(float64(a.Score)); s > math.Abs(float64(inc.PeakScore)) || inc.Buckets == 1 {
			inc.PeakScore = a.Score
			if len(a.Causes) > 0 || inc.Buckets == 1 {
				inc.Causes = a.Causes
				inc.TopCause = Describe(a.Causes)
			}
		}
		a.IncidentID = inc.ID
		changed = append(changed, *inc)
	}
	for kpi, inc := range t.open {
		if hit[kpi] {
			continue
		}
		inc.quiet++
		if inc.quiet >= t.gap {
			changed = append(changed, t.close(kpi, inc))
		}
	}
	return changed
}

// Flush closes every open incident, e.g. at the end of a replay.
func (t *IncidentTracker) Flush() []Incident {
	var out []Incident
	for kpi, inc := range t.open {
		out = append(out, t.close(kpi, inc))
	}
	return out
}

func (t *IncidentTracker) close(kpi string, inc *Incident) Incident {
	delete(t.open, kpi)
	inc.Status = StatusResolved
	if inc.longest < t.minBuckets {
		inc.Status = StatusDismissed
	}
	return *inc
}

// Describe summarises root causes for humans, e.g. "device=android (94%)".
// It reports the contributors of the top-ranked dimension.
func Describe(causes []rootcause.Cause) string {
	if len(causes) == 0 {
		return "no clear cause"
	}
	top := causes[0]
	parts := make([]string, 0, len(top.Contributors))
	for _, c := range top.Contributors {
		parts = append(parts, fmt.Sprintf("%s=%s (%.0f%%)", top.Dimension, c.Value, 100*c.ExplanatoryPower))
	}
	return strings.Join(parts, " + ")
}
