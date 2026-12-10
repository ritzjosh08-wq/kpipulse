// Package model holds the domain types shared by the engine, the store,
// alerting and the API: points, anomalies, bucket results and incidents.
// Keeping them here breaks what would otherwise be an import cycle between
// the engine (which produces them) and the store (which persists them).
package model

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ritzjosh08-wq/kpipulse/internal/num"
	"github.com/ritzjosh08-wq/kpipulse/internal/rootcause"
)

// Point is one analysed bucket of one KPI, as drawn on the dashboard.
type Point struct {
	Time     time.Time `json:"t"`
	Value    num.Float `json:"v"`
	Expected num.Float `json:"e"`
	Lower    num.Float `json:"lo"`
	Upper    num.Float `json:"hi"`
	Anomaly  bool      `json:"a,omitempty"`
}

// Anomaly is one KPI value the detectors agreed was abnormal, with its
// explanation and business impact.
type Anomaly struct {
	ID            string            `json:"id"`
	KPI           string            `json:"kpi"`
	Time          time.Time         `json:"time"`
	Value         num.Float         `json:"value"`
	Expected      num.Float         `json:"expected"`
	Score         num.Float         `json:"score"`
	RobustScore   num.Float         `json:"robust_score"`
	Confidence    float64           `json:"confidence"`
	Severity      string            `json:"severity"`
	Direction     string            `json:"direction"` // spike | drop
	Votes         int               `json:"votes"`
	Causes        []rootcause.Cause `json:"causes"`
	Impact        num.Float         `json:"impact"` // actual − expected of ImpactMeasure
	ImpactMeasure string            `json:"impact_measure,omitempty"`
	IncidentID    string            `json:"incident_id,omitempty"`
}

// BucketResult is everything learned from one closed window. It is what
// the pipeline stores and streams to dashboards.
type BucketResult struct {
	Start     time.Time        `json:"start"`
	End       time.Time        `json:"end"`
	Rows      float64          `json:"rows"`
	Points    map[string]Point `json:"points"`
	Anomalies []Anomaly        `json:"anomalies"`
	Incidents []Incident       `json:"incidents,omitempty"` // incidents changed by this bucket
}

// KPIInfo describes a KPI for API clients.
type KPIInfo struct {
	Name          string   `json:"name"`
	Expr          string   `json:"expr"`
	Description   string   `json:"description,omitempty"`
	Unit          string   `json:"unit,omitempty"`
	Format        string   `json:"format"`
	Owner         string   `json:"owner,omitempty"`
	Tags          []string `json:"tags,omitempty"`
	Direction     string   `json:"direction"`
	ImpactMeasure string   `json:"impact_measure,omitempty"`
}

// KPISeries is a KPI's definition plus its recent history.
type KPISeries struct {
	KPIInfo
	Points []Point `json:"points"`
}

// Incident statuses.
const (
	// StatusOpen means the incident is ongoing and nobody has taken it.
	StatusOpen = "open"
	// StatusAcknowledged means a human is on it; it is still ongoing.
	StatusAcknowledged = "acknowledged"
	// StatusResolved means the KPI has been normal for incident_gap buckets.
	StatusResolved = "resolved"
	// StatusDismissed means the incident was too short to matter (a blip)
	// or was marked a false positive.
	StatusDismissed = "dismissed"
)

// Feedback labels for an incident.
const (
	// LabelTruePositive confirms the incident was real.
	LabelTruePositive = "true_positive"
	// LabelFalsePositive says the incident should not have been raised.
	LabelFalsePositive = "false_positive"
)

// ErrInvalidLabel is returned for feedback labels other than the two above.
var ErrInvalidLabel = errors.New("label must be true_positive or false_positive")

// TimelineEntry is one event in an incident's life.
type TimelineEntry struct {
	Time    time.Time `json:"time"`
	Kind    string    `json:"kind"` // opened, escalated, acknowledged, note, feedback, grouped, resolved, dismissed
	Message string    `json:"message"`
}

// Note is a free-text comment by a person.
type Note struct {
	Time   time.Time `json:"time"`
	Author string    `json:"author"`
	Text   string    `json:"text"`
}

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
	Confidence    float64           `json:"confidence"`
	Impact        num.Float         `json:"impact"` // cumulative over all buckets
	ImpactMeasure string            `json:"impact_measure,omitempty"`
	TopCause      string            `json:"top_cause"`
	CauseKey      string            `json:"cause_key,omitempty"` // drill path, e.g. "device=android/region=eu"
	Causes        []rootcause.Cause `json:"causes"`
	GroupID       string            `json:"group_id"` // incidents sharing a root cause share a group
	AckedBy       string            `json:"acked_by,omitempty"`
	AckedAt       *time.Time        `json:"acked_at,omitempty"`
	Label         string            `json:"label,omitempty"`
	Timeline      []TimelineEntry   `json:"timeline"`
	Notes         []Note            `json:"notes"`
}

// Active reports whether the incident is still ongoing.
func (i *Incident) Active() bool {
	return i.Status == StatusOpen || i.Status == StatusAcknowledged
}

// Log appends a timeline entry.
func (i *Incident) Log(at time.Time, kind, format string, args ...any) {
	i.Timeline = append(i.Timeline, TimelineEntry{Time: at, Kind: kind, Message: fmt.Sprintf(format, args...)})
}

// Acknowledge marks the incident as taken by who, with an optional note.
// Acknowledging twice only adds the note.
func (i *Incident) Acknowledge(who, note string, at time.Time) {
	who = orAnonymous(who)
	if i.AckedAt == nil {
		t := at
		i.AckedAt, i.AckedBy = &t, who
		if i.Status == StatusOpen {
			i.Status = StatusAcknowledged
		}
		i.Log(at, "acknowledged", "Acknowledged by %s", who)
	}
	i.AddNote(who, note, at)
}

// AddNote attaches a comment; empty text is ignored.
func (i *Incident) AddNote(who, text string, at time.Time) {
	if text = strings.TrimSpace(text); text == "" {
		return
	}
	i.Notes = append(i.Notes, Note{Time: at, Author: orAnonymous(who), Text: text})
	i.Log(at, "note", "%s: %s", orAnonymous(who), text)
}

// SetLabel records analyst feedback. A false positive dismisses the
// incident if it is still active.
func (i *Incident) SetLabel(label, who string, at time.Time) error {
	if label != LabelTruePositive && label != LabelFalsePositive {
		return ErrInvalidLabel
	}
	i.Label = label
	i.Log(at, "feedback", "Marked %s by %s", strings.ReplaceAll(label, "_", " "), orAnonymous(who))
	if label == LabelFalsePositive && i.Active() {
		i.Status = StatusDismissed
	}
	return nil
}

func orAnonymous(who string) string {
	if who = strings.TrimSpace(who); who == "" {
		return "anonymous"
	}
	return who
}

// SeverityRank orders severities: minor=1, major=2, critical=3.
func SeverityRank(s string) int {
	switch s {
	case "minor":
		return 1
	case "major":
		return 2
	case "critical":
		return 3
	}
	return 0
}
