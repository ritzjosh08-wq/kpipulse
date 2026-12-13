package model

import (
	"encoding/json"
	"errors"
	"math"
	"strings"
	"testing"
	"time"
)

func TestPointValidate(t *testing.T) {
	ts := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	long := strings.Repeat("x", MaxMetricLen+1)
	many := map[string]string{}
	for i := 0; i <= MaxDims; i++ {
		many[string(rune('a'+i))] = "v"
	}
	tests := []struct {
		name string
		p    Point
		want error  // sentinel, or nil
		sub  string // substring when not a sentinel
	}{
		{"ok", Point{Metric: "revenue", TS: ts, Value: 1, Dims: map[string]string{"region": "eu"}}, nil, ""},
		{"no metric", Point{TS: ts}, ErrNoMetric, ""},
		{"long metric", Point{Metric: long, TS: ts}, nil, "longer than"},
		{"no ts", Point{Metric: "m"}, ErrNoTimestamp, ""},
		{"nan", Point{Metric: "m", TS: ts, Value: math.NaN()}, ErrBadValue, ""},
		{"inf", Point{Metric: "m", TS: ts, Value: math.Inf(1)}, ErrBadValue, ""},
		{"too many dims", Point{Metric: "m", TS: ts, Dims: many}, nil, "dimensions"},
		{"empty dim name", Point{Metric: "m", TS: ts, Dims: map[string]string{"": "x"}}, nil, "empty name"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.p.Validate()
			switch {
			case tt.want != nil:
				if !errors.Is(err, tt.want) {
					t.Fatalf("err = %v, want %v", err, tt.want)
				}
			case tt.sub != "":
				if err == nil || !strings.Contains(err.Error(), tt.sub) {
					t.Fatalf("err = %v, want it to contain %q", err, tt.sub)
				}
			case err != nil:
				t.Fatalf("unexpected error %v", err)
			}
		})
	}
}

func TestSegmentKey(t *testing.T) {
	tests := []struct {
		dims map[string]string
		want string
	}{
		{nil, ""},
		{map[string]string{"region": "eu"}, "region=eu"},
		{map[string]string{"region": "eu", "channel": "mobile"}, "channel=mobile,region=eu"},
	}
	for _, tt := range tests {
		got := SegmentKey(tt.dims)
		if got != tt.want {
			t.Errorf("SegmentKey(%v) = %q, want %q", tt.dims, got, tt.want)
		}
		back := ParseSegmentKey(got)
		if len(back) != len(tt.dims) {
			t.Fatalf("round trip of %q gave %v", got, back)
		}
		for _, d := range back {
			if tt.dims[d.Name] != d.Value {
				t.Errorf("round trip of %q: %v", got, d)
			}
		}
	}
}

func TestSeverity(t *testing.T) {
	tests := []struct {
		in   string
		want Severity
		err  bool
	}{
		{"info", SeverityInfo, false},
		{"WARNING", SeverityWarning, false},
		{"critical", SeverityCritical, false},
		{"fatal", 0, true},
		{"none", 0, false},
	}
	for _, tt := range tests {
		var s Severity
		err := json.Unmarshal([]byte(`"`+tt.in+`"`), &s)
		if (err != nil) != tt.err || s != tt.want {
			t.Errorf("%q: got %v, %v", tt.in, s, err)
		}
	}
	b, _ := json.Marshal(SeverityCritical)
	if string(b) != `"critical"` {
		t.Errorf("marshal = %s", b)
	}
	if Severity(9).String() != "unknown" {
		t.Error("unknown severity name")
	}
}

func TestNumJSON(t *testing.T) {
	tests := []struct {
		n    Num
		want string
	}{
		{1.5, "1.5"},
		{NaN(), "null"},
		{Num(math.Inf(-1)), "null"},
	}
	for _, tt := range tests {
		b, err := json.Marshal(tt.n)
		if err != nil || string(b) != tt.want {
			t.Errorf("Marshal(%v) = %s, %v", tt.n, b, err)
		}
	}
	var n Num
	if err := json.Unmarshal([]byte("null"), &n); err != nil || n.Valid() {
		t.Errorf("null -> %v, %v", n, err)
	}
	if err := json.Unmarshal([]byte("2"), &n); err != nil || n != 2 {
		t.Errorf("2 -> %v, %v", n, err)
	}
}

func TestDurationJSON(t *testing.T) {
	tests := []struct {
		in   string
		want time.Duration
		err  bool
	}{
		{`"5m"`, 5 * time.Minute, false},
		{`90`, 90 * time.Second, false},
		{`"soon"`, 0, true},
		{`true`, 0, true},
	}
	for _, tt := range tests {
		var d Duration
		err := json.Unmarshal([]byte(tt.in), &d)
		if (err != nil) != tt.err || (!tt.err && d.D() != tt.want) {
			t.Errorf("%s: got %v, %v", tt.in, d.D(), err)
		}
	}
	b, _ := json.Marshal(Duration(time.Minute))
	if string(b) != `"1m0s"` {
		t.Errorf("marshal = %s", b)
	}
}

func TestIncidentAndReportHelpers(t *testing.T) {
	in := Incident{State: StateAcknowledged, Metrics: []string{"revenue"}}
	if !in.Active() || !in.HasMetric("revenue") || in.HasMetric("orders") {
		t.Error("incident helpers")
	}
	r := &RootCauseReport{TopPath: []Dimension{{"region", "eu"}, {"channel", "mobile"}}}
	if got := r.TopSegment(); got != "region=eu/channel=mobile" {
		t.Errorf("TopSegment = %q", got)
	}
	var nilReport *RootCauseReport
	if nilReport.TopSegment() != "" {
		t.Error("nil report")
	}
	s := Segment{Path: r.TopPath}
	if s.Label() != "region=eu / channel=mobile" {
		t.Errorf("Label = %q", s.Label())
	}
	if (Anomaly{Score: -3}).Direction() != "drop" || (Anomaly{Score: 3}).Direction() != "spike" {
		t.Error("direction")
	}
}
