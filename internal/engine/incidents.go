package engine

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/ritzjosh08-wq/kpipulse/internal/model"
	"github.com/ritzjosh08-wq/kpipulse/internal/rootcause"
)

// Incident is an alias of model.Incident.
type Incident = model.Incident

// Incident statuses, re-exported from package model.
const (
	StatusOpen         = model.StatusOpen
	StatusAcknowledged = model.StatusAcknowledged
	StatusResolved     = model.StatusResolved
	StatusDismissed    = model.StatusDismissed
)

// Incident lifecycle events that may trigger alerts.
const (
	// EventOpened: the incident reached min_incident_buckets consecutive
	// anomalous buckets and is now confirmed.
	EventOpened = "opened"
	// EventEscalated: a confirmed incident's severity rose.
	EventEscalated = "escalated"
	// EventResolved: a confirmed incident ended.
	EventResolved = "resolved"
)

// IncidentEvent is a lifecycle change worth notifying about.
type IncidentEvent struct {
	Kind     string
	Incident Incident
}

// escalateAfter is how many buckets an incident may last before it is
// escalated to at least "major", however small each anomaly is.
const escalateAfter = 10

type tracked struct {
	inc       *Incident
	quiet     int    // buckets since the last anomaly
	run       int    // current run of consecutive anomalous buckets
	longest   int    // longest run so far; decides dismissed vs resolved
	confirmed bool   // reached minBuckets; alerts may fire
	alerted   string // highest severity alerted so far
}

// IncidentTracker turns a stream of anomalies into incidents: one active
// incident per KPI, with a timeline, and correlation groups for incidents
// that overlap in time and share a top root cause. It is driven by the
// pipeline goroutine and is not safe for concurrent use.
type IncidentTracker struct {
	gap, minBuckets int
	active          map[string]*tracked // by KPI
	seq             int
}

// NewIncidentTracker resolves incidents after gap quiet buckets and
// dismisses those that never had minBuckets consecutive anomalous buckets:
// two unrelated one-minute blips close together are noise, not an incident.
func NewIncidentTracker(gap, minBuckets int) *IncidentTracker {
	return &IncidentTracker{gap: max(gap, 1), minBuckets: max(minBuckets, 1), active: map[string]*tracked{}}
}

// MinBuckets returns how many anomalous buckets confirm an incident.
func (t *IncidentTracker) MinBuckets() int { return t.minBuckets }

// SetSeq makes new incident IDs continue after n (e.g. after a restart).
func (t *IncidentTracker) SetSeq(n int) { t.seq = max(t.seq, n) }

// Adopt resumes tracking of incidents that were active before a restart.
func (t *IncidentTracker) Adopt(incs []Incident) {
	for i := range incs {
		if inc := incs[i]; inc.Active() {
			t.active[inc.KPI] = &tracked{inc: &inc, longest: inc.Buckets,
				confirmed: inc.Buckets >= t.minBuckets, alerted: inc.Severity}
		}
	}
}

// Get returns the active incident with the given ID.
func (t *IncidentTracker) Get(id string) (*Incident, bool) {
	for _, tr := range t.active {
		if tr.inc.ID == id {
			return tr.inc, true
		}
	}
	return nil, false
}

// Forget stops tracking an incident that is no longer active (e.g. it was
// marked a false positive).
func (t *IncidentTracker) Forget(id string) {
	for kpi, tr := range t.active {
		if tr.inc.ID == id {
			delete(t.active, kpi)
		}
	}
}

// Observe folds one bucket's anomalies into incidents, stamps each anomaly
// with its IncidentID, and returns snapshots of every incident that
// changed plus the lifecycle events to alert on.
func (t *IncidentTracker) Observe(end time.Time, anomalies []Anomaly) ([]Incident, []IncidentEvent) {
	changed := map[string]*Incident{}
	var events []IncidentEvent
	hit := map[string]bool{}
	for i := range anomalies {
		a := &anomalies[i]
		hit[a.KPI] = true
		tr, ok := t.active[a.KPI]
		if !ok {
			t.seq++
			inc := &Incident{
				ID: fmt.Sprintf("INC-%04d", t.seq), KPI: a.KPI, Status: StatusOpen,
				Start: a.Time, Direction: a.Direction, Severity: a.Severity,
				ImpactMeasure: a.ImpactMeasure, PeakScore: a.Score, Causes: []rootcause.Cause{},
				Timeline: []model.TimelineEntry{}, Notes: []model.Note{},
			}
			inc.GroupID = inc.ID
			inc.Log(a.Time, "opened", "%s %s detected (score %.1f, %d/3 detectors agree)",
				a.KPI, a.Direction, float64(a.Score), a.Votes)
			tr = &tracked{inc: inc}
			t.active[a.KPI] = tr
		}
		inc := tr.inc
		if tr.quiet > 0 {
			tr.run = 0
		}
		inc.Buckets++
		tr.run++
		tr.longest = max(tr.longest, tr.run)
		tr.quiet = 0
		inc.End = end
		inc.Confidence = math.Max(inc.Confidence, a.Confidence)
		if a.Impact.Valid() {
			inc.Impact += a.Impact
		}
		sev := a.Severity
		if inc.Buckets >= escalateAfter && model.SeverityRank(sev) < model.SeverityRank("major") {
			sev = "major"
		}
		if model.SeverityRank(sev) > model.SeverityRank(inc.Severity) {
			inc.Severity = sev
			inc.Log(a.Time, "escalated", "Severity raised to %s", sev)
		}
		peak := math.Abs(float64(a.Score)) >= math.Abs(float64(inc.PeakScore))
		if peak {
			inc.PeakScore = a.Score
		}
		// Keep the causes of the peak bucket, but prefer an explanation with
		// a drill-down over one without when they blame the same segment.
		deeper := len(a.Causes) > 0 && len(inc.Causes) > 0 && inc.Causes[0].Drill == nil &&
			a.Causes[0].Drill != nil && topSegment(&Incident{Causes: a.Causes}) == topSegment(inc)
		if len(a.Causes) > 0 && (len(inc.Causes) == 0 || peak || deeper) {
			desc := Describe(a.Causes)
			if desc != inc.TopCause {
				inc.Log(a.Time, "cause", "Root cause: %s", desc)
			}
			inc.Causes, inc.TopCause = a.Causes, desc
			inc.CauseKey = strings.Join(a.Causes[0].Path(), " → ")
		} else if inc.TopCause == "" {
			inc.TopCause = Describe(nil)
		}
		a.IncidentID = inc.ID
		changed[inc.ID] = inc

		switch {
		case !tr.confirmed && tr.longest >= t.minBuckets:
			tr.confirmed, tr.alerted = true, inc.Severity
			events = append(events, IncidentEvent{Kind: EventOpened, Incident: *inc})
		case tr.confirmed && model.SeverityRank(inc.Severity) > model.SeverityRank(tr.alerted):
			tr.alerted = inc.Severity
			events = append(events, IncidentEvent{Kind: EventEscalated, Incident: *inc})
		}
	}

	for kpi, tr := range t.active {
		if hit[kpi] {
			continue
		}
		tr.quiet++
		if tr.quiet >= t.gap {
			inc := t.close(kpi, tr, end)
			changed[inc.ID] = inc
			if inc.Status == StatusResolved && tr.confirmed {
				events = append(events, IncidentEvent{Kind: EventResolved, Incident: *inc})
			}
		}
	}
	for _, inc := range t.group(end) {
		changed[inc.ID] = inc
	}

	out := make([]Incident, 0, len(changed))
	for _, inc := range changed {
		out = append(out, *inc)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, events
}

// group puts active incidents that share their top root-cause segment into
// one correlation group, led by the earliest. Active incidents overlap in
// time by definition. It returns the incidents whose group changed.
func (t *IncidentTracker) group(at time.Time) []*Incident {
	act := make([]*Incident, 0, len(t.active))
	for _, tr := range t.active {
		act = append(act, tr.inc)
	}
	sort.Slice(act, func(i, j int) bool {
		if !act[i].Start.Equal(act[j].Start) {
			return act[i].Start.Before(act[j].Start)
		}
		return act[i].ID < act[j].ID
	})
	var moved []*Incident
	leader := map[string]*Incident{} // top segment → earliest incident
	for _, inc := range act {
		key := topSegment(inc)
		if key == "" {
			continue
		}
		l, ok := leader[key]
		if !ok {
			leader[key] = inc
			continue
		}
		if inc.GroupID != l.GroupID {
			inc.GroupID = l.GroupID
			inc.Log(at, "grouped", "Correlated with %s (%s): same root cause %s", l.ID, l.KPI, key)
			moved = append(moved, inc)
		}
	}
	return moved
}

func topSegment(inc *Incident) string {
	if len(inc.Causes) == 0 || len(inc.Causes[0].Contributors) == 0 {
		return ""
	}
	return inc.Causes[0].Dimension + "=" + inc.Causes[0].Contributors[0].Value
}

// Flush closes every active incident, e.g. at the end of a replay.
func (t *IncidentTracker) Flush(at time.Time) []Incident {
	out := make([]Incident, 0, len(t.active))
	for kpi, tr := range t.active {
		out = append(out, *t.close(kpi, tr, at))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func (t *IncidentTracker) close(kpi string, tr *tracked, at time.Time) *Incident {
	delete(t.active, kpi)
	inc := tr.inc
	if tr.longest < t.minBuckets {
		inc.Status = StatusDismissed
		inc.Log(at, "dismissed", "Dismissed automatically: never %d consecutive anomalous buckets", t.minBuckets)
	} else {
		inc.Status = StatusResolved
		inc.Log(at, "resolved", "%s back to normal after %d anomalous buckets", inc.KPI, inc.Buckets)
	}
	return inc
}

// Describe summarises root causes for humans, e.g. "device=android (94%)",
// adding the drill-down when there is one: "device=android (94%) → region=eu".
func Describe(causes []rootcause.Cause) string {
	if len(causes) == 0 {
		return "no clear cause"
	}
	top := causes[0]
	parts := make([]string, 0, len(top.Contributors))
	for _, c := range top.Contributors {
		parts = append(parts, fmt.Sprintf("%s=%s (%.0f%%)", top.Dimension, c.Value, 100*c.ExplanatoryPower))
	}
	s := strings.Join(parts, " + ")
	if d := top.Drill; d != nil && len(d.Contributors) > 0 {
		s += fmt.Sprintf(" → %s=%s", d.Dimension, d.Contributors[0].Value)
	}
	return s
}
