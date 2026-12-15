package summarize

import (
	"context"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ritzjosh08-wq/kpipulse/internal/model"
)

var update = flag.Bool("update", false, "rewrite golden files")

var fixedNow = func() time.Time { return time.Date(2026, 12, 14, 15, 0, 0, 0, time.UTC) }

func loadIncident(t *testing.T, name string) *model.Incident {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name+".input.json"))
	if err != nil {
		t.Fatal(err)
	}
	var in model.Incident
	if err := json.Unmarshal(b, &in); err != nil {
		t.Fatal(err)
	}
	return &in
}

// TestTemplateGolden pins the facts and the template summary of each
// fixture. Run with -update after an intended change.
func TestTemplateGolden(t *testing.T) {
	for _, name := range []string{"localized_drop", "spread_spike", "no_root_cause"} {
		t.Run(name, func(t *testing.T) {
			f := FactsFrom(loadIncident(t, name), time.Minute)
			s, err := TemplateSummarizer{Now: fixedNow}.Summarize(context.Background(), f)
			if err != nil {
				t.Fatal(err)
			}
			got, _ := json.MarshalIndent(struct {
				Facts   IncidentFacts `json:"facts"`
				Summary Summary       `json:"summary"`
			}{f, s}, "", "  ")
			got = append(got, '\n')
			path := filepath.Join("testdata", name+".golden.json")
			if *update {
				if err := os.WriteFile(path, got, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			want, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("%v (run go test -update)", err)
			}
			if string(got) != string(want) {
				t.Errorf("golden mismatch for %s; got:\n%s", name, got)
			}
			// the template must pass its own grounding check
			if bad := Ungrounded(s, f); len(bad) > 0 {
				t.Errorf("template not grounded: %v", bad)
			}
		})
	}
}

func TestFactsFrom(t *testing.T) {
	tests := []struct {
		name  string
		file  string
		check func(t *testing.T, f IncidentFacts)
	}{
		{"primary metric and peak from root cause", "localized_drop", func(t *testing.T, f IncidentFacts) {
			if f.Metric != "checkout_conversion" || f.Direction != "drop" || f.Actual != 0.0219 || f.Expected != 0.0321 || f.DeviationPct != -31.8 {
				t.Errorf("%+v", f)
			}
			if len(f.OtherMetrics) != 1 || f.OtherMetrics[0] != "orders" || f.DurationMinutes != 46 {
				t.Errorf("other %v duration %v", f.OtherMetrics, f.DurationMinutes)
			}
		}},
		{"detectors counted across ensemble votes", "localized_drop", func(t *testing.T, f IncidentFacts) {
			want := map[string]DetectorFact{"robust_z": {"robust_z", 2, 8.7}, "ewma": {"ewma", 2, 8.7}, "cusum": {"cusum", 2, 8.7}, "seasonal": {"seasonal", 1, 6.1}}
			if len(f.Detectors) != len(want) || f.Detectors[len(f.Detectors)-1].Name != "seasonal" {
				t.Fatalf("%+v", f.Detectors)
			}
			for _, d := range f.Detectors {
				if want[d.Name] != d {
					t.Errorf("%+v, want %+v", d, want[d.Name])
				}
			}
		}},
		{"segments: drill-down answer first, then by contribution, deduplicated, capped", "localized_drop", func(t *testing.T, f IncidentFacts) {
			if len(f.TopSegments) != 3 || f.TopSegments[0].Segment != "region=eu / channel=mobile" || f.TopSegments[0].ContributionPct != 74.4 || f.TopSegments[1].Segment != "region=eu" || f.TopSegments[1].ContributionPct != 81.2 {
				t.Errorf("%+v", f.TopSegments)
			}
			if strings.Join(f.DrillDown, ",") != "region=eu,channel=mobile" {
				t.Errorf("drill %v", f.DrillDown)
			}
		}},
		{"correlation lag in minutes and relation", "localized_drop", func(t *testing.T, f IncidentFacts) {
			if f.Correlated[0] != (CorrelationFact{"payment_errors", -0.91, 2, "leads"}) || f.Correlated[1].Relation != "moves with" {
				t.Errorf("%+v", f.Correlated)
			}
		}},
		{"spike direction and lagging correlation", "spread_spike", func(t *testing.T, f IncidentFacts) {
			if f.Direction != "spike" || f.DeviationPct != 72.7 || f.Correlated[0].Relation != "lags" || f.Correlated[0].LagMinutes != -1 {
				t.Errorf("%+v", f)
			}
		}},
		{"no root cause: peak anomaly only", "no_root_cause", func(t *testing.T, f IncidentFacts) {
			if f.Actual != 3 || f.Expected != 14.2 || f.TopSegments != nil || f.Correlated != nil || f.Status != "acknowledged" || f.DurationMinutes != 1 {
				t.Errorf("%+v", f)
			}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.check(t, FactsFrom(loadIncident(t, tt.file), time.Minute))
		})
	}
}

func TestFactsDeterministic(t *testing.T) {
	in := loadIncident(t, "localized_drop")
	a := FactsFrom(in, time.Minute)
	// reordering anomalies must not change the facts
	in.Anomalies[0], in.Anomalies[2] = in.Anomalies[2], in.Anomalies[0]
	b := FactsFrom(in, time.Minute)
	if a.Hash() != b.Hash() || string(a.JSON()) != string(b.JSON()) {
		t.Errorf("facts depend on anomaly order:\n%s\n%s", a.JSON(), b.JSON())
	}
	if strings.Contains(string(a.JSON()), "lower") {
		t.Error("facts leak raw bounds")
	}
}

func TestFactsEmptyRootCauseKeepsPeak(t *testing.T) {
	in := loadIncident(t, "no_root_cause")
	in.RootCause = &model.RootCauseReport{Metric: "signups", Summary: "no breakdown"}
	f := FactsFrom(in, time.Minute)
	if f.Actual != 3 || f.Expected != 14.2 || f.DeviationPct != -78.9 || f.Direction != "drop" {
		t.Errorf("%+v", f)
	}
}

func TestFactsPrimaryMetricIsTheExplainedOne(t *testing.T) {
	in := loadIncident(t, "localized_drop")
	in.Metrics = []string{"orders", "checkout_conversion"} // root cause explains the second
	f := FactsFrom(in, time.Minute)
	if f.Metric != "checkout_conversion" || f.OtherMetrics[0] != "orders" || f.Actual != 0.0219 || len(f.TopSegments) == 0 {
		t.Errorf("%+v", f)
	}
	// a report about a metric outside the incident is not used
	in.RootCause.Metric = "elsewhere"
	f = FactsFrom(in, time.Minute)
	if f.Metric != "orders" || f.TopSegments != nil || f.Correlated != nil {
		t.Errorf("%+v", f)
	}
}

// TestTopSegmentsFollowsDrillDown reproduces a live-demo report: the
// single-dimension slice channel=mobile has the largest contribution, but
// the engine's drill-down answer is region=EU / channel=mobile, and the
// summary must lead with that answer.
func TestTopSegmentsFollowsDrillDown(t *testing.T) {
	eu := model.Dimension{Name: "region", Value: "EU"}
	mob := model.Dimension{Name: "channel", Value: "mobile"}
	report := func(top []model.Dimension) *model.RootCauseReport {
		return &model.RootCauseReport{
			TopPath: top,
			Dimensions: []model.DimensionBreakdown{
				{Dimension: "region", Segments: []model.Segment{{
					Path: []model.Dimension{eu}, Actual: 53.4, Expected: 4.34, Contribution: 0.933,
					Children: []model.Segment{{Path: []model.Dimension{eu, mob}, Actual: 50.7, Expected: 2.35, Contribution: 0.918}},
				}}},
				{Dimension: "channel", Segments: []model.Segment{{Path: []model.Dimension{mob}, Actual: 56.4, Expected: 5.87, Contribution: 0.96}}},
			},
		}
	}
	cases := []struct {
		name  string
		top   []model.Dimension
		first string
		n     int
	}{
		{"drill-down path leads", []model.Dimension{eu, mob}, "region=EU / channel=mobile", 3},
		{"no path: largest contribution", nil, "channel=mobile", 3},
		{"path not in tree: largest contribution", []model.Dimension{{Name: "region", Value: "US"}}, "channel=mobile", 3},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := topSegments(report(c.top))
			if len(got) != c.n || got[0].Segment != c.first {
				t.Fatalf("got %+v", got)
			}
		})
	}
}
