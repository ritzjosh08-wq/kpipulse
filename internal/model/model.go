// Package model holds the domain types shared by every stage of the
// pipeline: raw points, regular series, anomalies, incidents and
// root-cause reports. It has no dependencies beyond the standard library
// and no behaviour beyond validation and small helpers.
package model

import (
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
)

// Limits protect the pipeline from pathological input.
const (
	MaxMetricLen = 128
	MaxDims      = 16
	MaxDimLen    = 128
)

// Point is one raw observation of a metric, optionally tagged with
// dimensions such as region or channel.
type Point struct {
	Metric string            `json:"metric"`
	TS     time.Time         `json:"ts"`
	Value  float64           `json:"value"`
	Dims   map[string]string `json:"dims,omitempty"`
}

// Validation errors returned by Point.Validate.
var (
	ErrNoMetric    = errors.New("metric is required")
	ErrNoTimestamp = errors.New("ts is required")
	ErrBadValue    = errors.New("value must be a finite number")
)

// Validate reports whether p can enter the pipeline.
func (p Point) Validate() error {
	switch {
	case p.Metric == "":
		return ErrNoMetric
	case len(p.Metric) > MaxMetricLen:
		return fmt.Errorf("metric longer than %d bytes", MaxMetricLen)
	case p.TS.IsZero():
		return ErrNoTimestamp
	case math.IsNaN(p.Value) || math.IsInf(p.Value, 0):
		return ErrBadValue
	case len(p.Dims) > MaxDims:
		return fmt.Errorf("more than %d dimensions", MaxDims)
	}
	for k, v := range p.Dims {
		if k == "" || len(k) > MaxDimLen || len(v) > MaxDimLen {
			return fmt.Errorf("dimension %q=%q: empty name or longer than %d bytes", k, v, MaxDimLen)
		}
	}
	return nil
}

// Dimension is one name=value pair, e.g. region=eu.
type Dimension struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// String renders the dimension as name=value.
func (d Dimension) String() string { return d.Name + "=" + d.Value }

// SegmentKey is a canonical, sorted "a=1,b=2" encoding of a dimension set,
// usable as a map key. The empty key is the whole metric.
func SegmentKey(dims map[string]string) string {
	if len(dims) == 0 {
		return ""
	}
	var buf [128]byte
	return string(AppendSegmentKey(buf[:0], dims))
}

// AppendSegmentKey appends the segment key of dims to dst. With up to 8
// dimensions it does not allocate beyond growing dst, so callers on the
// ingest path can reuse a buffer and intern the result.
func AppendSegmentKey(dst []byte, dims map[string]string) []byte {
	var stack [8]string
	keys := stack[:0]
	for k := range dims {
		keys = append(keys, k)
	}
	// insertion sort: dims are few, and sort.Strings would make keys escape
	for i := 1; i < len(keys); i++ {
		for j := i; j > 0 && keys[j] < keys[j-1]; j-- {
			keys[j], keys[j-1] = keys[j-1], keys[j]
		}
	}
	for i, k := range keys {
		if i > 0 {
			dst = append(dst, ',')
		}
		dst = append(dst, k...)
		dst = append(dst, '=')
		dst = append(dst, dims[k]...)
	}
	return dst
}

// ParseSegmentKey is the inverse of SegmentKey.
func ParseSegmentKey(key string) []Dimension {
	if key == "" {
		return nil
	}
	parts := strings.Split(key, ",")
	out := make([]Dimension, 0, len(parts))
	for _, p := range parts {
		name, value, _ := strings.Cut(p, "=")
		out = append(out, Dimension{Name: name, Value: value})
	}
	return out
}

// SeriesPoint is one regular bucket of a series together with the
// detector's view of it. Expected and the band are NaN while detectors
// are warming up; they marshal as null.
type SeriesPoint struct {
	TS       time.Time `json:"ts"`
	Value    Num       `json:"value"`
	Count    int64     `json:"count"`
	Expected Num       `json:"expected"`
	Lower    Num       `json:"lower"`
	Upper    Num       `json:"upper"`
	Anomaly  bool      `json:"anomaly,omitempty"`
	// Detectors holds each detector's own view of this bucket, so the UI
	// can show one detector's band instead of the ensemble's.
	Detectors []DetectorView `json:"detectors,omitempty"`
}

// DetectorView is one detector's evaluation of one bucket.
type DetectorView struct {
	Name     string `json:"name"`
	Expected Num    `json:"expected"`
	Lower    Num    `json:"lower"`
	Upper    Num    `json:"upper"`
	Score    Num    `json:"score"`
	Fired    bool   `json:"fired,omitempty"`
	Warm     bool   `json:"warm"`
}

// Series is a metric as a regular, bucketed time series.
type Series struct {
	Metric string        `json:"metric"`
	Step   Duration      `json:"step"`
	Points []SeriesPoint `json:"points"`
}

// Severity grades an anomaly or incident.
type Severity int

// Severity levels, in increasing order.
const (
	SeverityInfo Severity = iota + 1
	SeverityWarning
	SeverityCritical
)

var severityNames = map[Severity]string{SeverityInfo: "info", SeverityWarning: "warning", SeverityCritical: "critical"}

// String returns the lower-case name of s; the zero value is "none".
func (s Severity) String() string {
	if s == 0 {
		return "none"
	}
	if n, ok := severityNames[s]; ok {
		return n
	}
	return "unknown"
}

// ParseSeverity parses "info", "warning" or "critical"; "none" and "" give
// the zero value.
func ParseSeverity(s string) (Severity, error) {
	if s == "" || strings.EqualFold(s, "none") {
		return 0, nil
	}
	for k, v := range severityNames {
		if strings.EqualFold(v, s) {
			return k, nil
		}
	}
	return 0, fmt.Errorf("unknown severity %q (want info, warning or critical)", s)
}

// MarshalText implements encoding.TextMarshaler.
func (s Severity) MarshalText() ([]byte, error) { return []byte(s.String()), nil }

// UnmarshalText implements encoding.TextUnmarshaler.
func (s *Severity) UnmarshalText(b []byte) error {
	v, err := ParseSeverity(string(b))
	if err != nil {
		return err
	}
	*s = v
	return nil
}

// Anomaly is one bucket of one metric that detectors judged abnormal.
type Anomaly struct {
	ID       string    `json:"id"`
	Metric   string    `json:"metric"`
	TS       time.Time `json:"ts"`
	Value    float64   `json:"value"`
	Expected float64   `json:"expected"`
	Lower    float64   `json:"lower"`
	Upper    float64   `json:"upper"`
	Score    float64   `json:"score"`    // signed; negative is a drop
	Detector string    `json:"detector"` // detector, or "a+b" for an ensemble vote
	Severity Severity  `json:"severity"`
	// IncidentID is set once the anomaly joins an incident.
	IncidentID string `json:"incident_id,omitempty"`
}

// Direction is "spike" for a positive score and "drop" otherwise.
func (a Anomaly) Direction() string {
	if a.Score >= 0 {
		return "spike"
	}
	return "drop"
}

// IncidentState is the lifecycle state of an incident.
type IncidentState string

// Incident states: open -> acknowledged -> resolved.
const (
	StateOpen         IncidentState = "open"
	StateAcknowledged IncidentState = "acknowledged"
	StateResolved     IncidentState = "resolved"
)

// TimelineEntry is one event in an incident's history.
type TimelineEntry struct {
	TS      time.Time `json:"ts"`
	Kind    string    `json:"kind"` // opened, anomaly, escalated, acknowledged, resolved, alert
	Message string    `json:"message"`
}

// Incident groups anomalies that overlap in time, possibly across several
// metrics, into one problem with a lifecycle.
type Incident struct {
	ID          string           `json:"id"`
	State       IncidentState    `json:"state"`
	Severity    Severity         `json:"severity"`
	Fingerprint string           `json:"fingerprint"` // metric + detector + top segment of the first anomaly
	Start       time.Time        `json:"start"`
	End         time.Time        `json:"end"` // last anomalous bucket
	Metrics     []string         `json:"metrics"`
	Anomalies   []Anomaly        `json:"anomalies"`
	RootCause   *RootCauseReport `json:"root_cause,omitempty"`
	AckedBy     string           `json:"acked_by,omitempty"`
	Timeline    []TimelineEntry  `json:"timeline"`
}

// HasMetric reports whether metric is part of the incident.
func (in *Incident) HasMetric(metric string) bool {
	for _, m := range in.Metrics {
		if m == metric {
			return true
		}
	}
	return false
}

// Active reports whether the incident is still open or acknowledged.
func (in *Incident) Active() bool { return in.State != StateResolved }

// Segment is one dimension slice in a root-cause report.
type Segment struct {
	Path         []Dimension `json:"path"` // e.g. [region=eu, channel=mobile]
	Actual       float64     `json:"actual"`
	Expected     float64     `json:"expected"`
	Delta        float64     `json:"delta"`        // actual − expected
	Contribution float64     `json:"contribution"` // share of the total delta
	Surprise     float64     `json:"surprise"`     // JS-divergence term of this segment
	Children     []Segment   `json:"children,omitempty"`
}

// Label renders the segment path as "region=eu / channel=mobile".
func (s Segment) Label() string {
	parts := make([]string, len(s.Path))
	for i, d := range s.Path {
		parts[i] = d.String()
	}
	return strings.Join(parts, " / ")
}

// DimensionBreakdown ranks the segments of one dimension.
type DimensionBreakdown struct {
	Dimension string    `json:"dimension"`
	Surprise  float64   `json:"surprise"` // JS divergence of expected vs actual shares
	Segments  []Segment `json:"segments"` // by |contribution| descending
}

// Correlation describes how a related metric moved with the anomalous one.
type Correlation struct {
	Metric string  `json:"metric"`
	R      float64 `json:"r"`   // Pearson r of first differences at the best lag
	Lag    int     `json:"lag"` // buckets; positive: Metric leads the anomalous metric
	R0     float64 `json:"r0"`  // r at lag 0
	Text   string  `json:"text"`
}

// RootCauseReport explains an anomaly.
type RootCauseReport struct {
	Metric       string               `json:"metric"`
	TS           time.Time            `json:"ts"`
	Actual       float64              `json:"actual"`
	Expected     float64              `json:"expected"`
	Delta        float64              `json:"delta"`
	Dimensions   []DimensionBreakdown `json:"dimensions"`   // ranked by surprise
	TopPath      []Dimension          `json:"top_path"`     // drill-down path of the top segment
	Correlations []Correlation        `json:"correlations"` // ranked by |r|
	Summary      string               `json:"summary"`
	Explanations []string             `json:"explanations"`
}

// TopSegment renders the drill path, e.g. "region=eu/channel=mobile".
func (r *RootCauseReport) TopSegment() string {
	if r == nil {
		return ""
	}
	parts := make([]string, len(r.TopPath))
	for i, d := range r.TopPath {
		parts[i] = d.String()
	}
	return strings.Join(parts, "/")
}
