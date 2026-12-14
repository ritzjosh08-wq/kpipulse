package eval

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ritzjosh08-wq/kpipulse/internal/model"
	"github.com/ritzjosh08-wq/kpipulse/internal/summarize"
)

var t0 = time.Date(2026, 3, 3, 0, 0, 0, 0, time.UTC)

func at(min int) time.Time { return t0.Add(time.Duration(min) * time.Minute) }

func TestScoreSeries(t *testing.T) {
	seed := SeedInfo{DayKind: CondWeekend, ScoredFrom: at(0), End: at(300), Events: []Event{
		{ID: "long", Type: TypeShift, Start: at(100), End: at(160), IsAnomaly: true},
		{ID: "short", Type: TypeSpike, Start: at(200), End: at(202), IsAnomaly: true},
		{ID: "gap", Type: CondGap, Start: at(250), End: at(260)},
	}}
	tests := []struct {
		name        string
		flags       []int
		detected    int
		falseEvents int
		gapAlarms   int
		delays      []float64
		types       map[string]int // detected per type
	}{
		{"nothing", nil, 0, 0, 0, nil, map[string]int{}},
		{"onset of both", []int{100, 101, 200}, 2, 0, 0, []float64{1, 1}, map[string]int{TypeShift: 1, TypeSpike: 1}},
		{"late but inside the long window", []int{130}, 1, 0, 0, []float64{31}, map[string]int{TypeShift: 1}},
		{"only when the shift reverts: not a detection, not a false alarm", []int{165}, 0, 0, 0, nil, map[string]int{}},
		{"a short window is detected within grace of its start", []int{210}, 1, 0, 0, []float64{11}, map[string]int{TypeSpike: 1}},
		{"before the window is false", []int{90}, 0, 1, 0, nil, map[string]int{}},
		{"alarms 3 buckets apart merge", []int{20, 23, 26}, 0, 1, 0, nil, map[string]int{}},
		{"alarms 10 buckets apart do not", []int{20, 30}, 0, 2, 0, nil, map[string]int{}},
		{"gap alarms are counted apart", []int{252, 253}, 0, 0, 1, nil, map[string]int{}},
		{"warm-up day is not scored", []int{-30}, 0, 0, 0, nil, map[string]int{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			flag := map[time.Time]bool{}
			for _, m := range tt.flags {
				flag[at(m)] = true
			}
			var s []Bucket
			for m := -60; m < 300; m++ {
				s = append(s, Bucket{TS: at(m), Fired: flag[at(m)]})
			}
			got := scoreSeries(seed, s, func(b Bucket) bool { return b.Fired }, Step)
			if got.Windows != 2 || got.Detected != tt.detected || got.FalseEvents != tt.falseEvents || got.GapAlarms != tt.gapAlarms {
				t.Fatalf("windows %d detected %d false %d gap %d", got.Windows, got.Detected, got.FalseEvents, got.GapAlarms)
			}
			if len(got.Delays) != len(tt.delays) {
				t.Fatalf("delays %v, want %v", got.Delays, tt.delays)
			}
			for i := range tt.delays {
				if got.Delays[i] != tt.delays[i] {
					t.Fatalf("delays %v, want %v", got.Delays, tt.delays)
				}
			}
			for typ, n := range tt.types {
				if got.ByType[typ].Detected != n {
					t.Errorf("%s detected %d, want %d", typ, got.ByType[typ].Detected, n)
				}
			}
			if tt.falseEvents > 0 && got.FalseByDay[CondWeekend] != tt.falseEvents {
				t.Errorf("false by day %v", got.FalseByDay)
			}
			// clean buckets: 300 scored minus the windows, their grace and the gap with its grace
			if want := 300 - (60 + 15) - (2 + 15) - (10 + 15); got.CleanBuckets != want {
				t.Errorf("clean buckets %d, want %d", got.CleanBuckets, want)
			}
		})
	}
}

func TestResultRates(t *testing.T) {
	tl := newTally()
	tl.Windows, tl.Detected, tl.PredEvents, tl.FalseEvents = 10, 8, 10, 2
	tl.CleanBuckets, tl.FalseBuckets = 20000, 3
	tl.PointTP, tl.PointFP, tl.PointFN = 30, 10, 60
	tl.Delays = []float64{1, 1, 2, 3, 4, 5, 9, 30}
	tl.ByType[TypeDip] = &typeTally{Windows: 5, Detected: 5}
	tl.ByType[TypeDrift] = &typeTally{Windows: 5, Detected: 3}
	r := tl.result(Ensemble)
	if r.Event != (PRF{0.8, 0.8, 0.8}) || r.FPPer10k != 1.5 || r.Point != (PRF{0.75, 0.333, 0.462}) {
		t.Fatalf("%+v %+v fp %v", r.Event, r.Point, r.FPPer10k)
	}
	if r.DelayMedian != 3.5 || r.DelayP90 != 15.3 {
		t.Fatalf("delays %v %v", r.DelayMedian, r.DelayP90)
	}
	// each type carries half the false alarms: dip P = 5/6, R = 1
	if d := r.ByType[TypeDip]; d.Precision != 0.833 || d.Recall != 1 || d.F1 != 0.909 {
		t.Fatalf("dip %+v", d)
	}
	if quantile(nil, 0.5) != 0 || quantile([]float64{7}, 0.9) != 7 {
		t.Fatal("quantile edge cases")
	}
}

func dims(kv ...string) []model.Dimension {
	var out []model.Dimension
	for i := 0; i < len(kv); i += 2 {
		out = append(out, model.Dimension{Name: kv[i], Value: kv[i+1]})
	}
	return out
}

func TestSegmentKeys(t *testing.T) {
	tests := []struct {
		root, reported string
		match, rel     bool
	}{
		{"region=EU/channel=mobile", "channel=mobile/region=eu", true, false},
		{"region=EU/channel=mobile/device=ios", "region=eu/device=ios", true, false}, // a device implies its channel
		{"region=EU", "region=eu/channel=mobile", false, true},
		{"region=EU/channel=web", "region=eu/device=desktop", false, false},
		{"region=US", "region=eu", false, false},
	}
	for _, tt := range tests {
		t.Run(tt.root+" vs "+tt.reported, func(t *testing.T) {
			var path []model.Dimension
			for _, p := range strings.Split(tt.reported, "/") {
				kv := strings.SplitN(p, "=", 2)
				path = append(path, model.Dimension{Name: kv[0], Value: kv[1]})
			}
			a, b := rootKey(tt.root), pathKey(path)
			if (a == b) != tt.match || related(b, a) != tt.rel {
				t.Fatalf("%q vs %q: match %v related %v", a, b, a == b, related(b, a))
			}
		})
	}
}

func TestCandidates(t *testing.T) {
	rc := &model.RootCauseReport{
		TopPath: dims("region", "EU", "channel", "mobile"),
		Dimensions: []model.DimensionBreakdown{
			{Dimension: "region", Segments: []model.Segment{
				{Path: dims("region", "EU"), Children: []model.Segment{{Path: dims("region", "EU", "channel", "mobile")}, {Path: dims("region", "EU", "channel", "web")}}},
				{Path: dims("region", "US")},
			}},
			{Dimension: "device", Segments: []model.Segment{{Path: dims("device", "ios")}}},
		},
	}
	got := Candidates(rc, 3)
	want := []string{"channel=mobile/region=eu", "channel=web/region=eu", "region=eu"}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("got %v, want %v", got, want)
	}
	if len(Candidates(rc, 10)) != 5 || Candidates(nil, 3) != nil {
		t.Fatal("bad candidate list")
	}
}

func TestBest(t *testing.T) {
	pts := []SweepPoint{
		{Params: Params{Threshold: 3}, Event: PRF{0.7, 0.99, 0.82}},
		{Params: Params{Threshold: 5}, Event: PRF{0.95, 0.6, 0.735}, FPPer10k: 3},
		{Params: Params{Threshold: 4.5}, Event: PRF{0.92, 0.6, 0.735}, FPPer10k: 2},
	}
	tests := []struct {
		floor float64
		want  float64
	}{{0, 3}, {0.9, 4.5}, {0.99, 5}} // no setting reaches 0.99: the most precise
	for _, tt := range tests {
		if got := Best(pts, Params{Threshold: 4}, tt.floor); got.Params.Threshold != tt.want {
			t.Errorf("floor %v: threshold %v, want %v", tt.floor, got.Params.Threshold, tt.want)
		}
	}
}

// evalDir writes a two-seed dataset (seed 2: test, seed 3: tune) once.
func evalDir(t *testing.T) (string, Manifest) {
	t.Helper()
	dir := t.TempDir()
	m, err := WriteDir(dir, 2, 2, "test")
	if err != nil {
		t.Fatal(err)
	}
	return dir, m
}

func TestRunEndToEnd(t *testing.T) {
	dir, m := evalDir(t)
	r, err := Run(context.Background(), dir, m, "test", Config(), Options{Curves: true})
	if err != nil {
		t.Fatal(err)
	}
	ens := r.Detector(Ensemble)
	if len(r.Seeds) != 1 || r.Seeds[0] != 2 || ens.Windows != 8 || len(r.Detectors) != 5 {
		t.Fatalf("seeds %v windows %d detectors %d", r.Seeds, ens.Windows, len(r.Detectors))
	}
	// seed 2 has an obvious spike and dip; the pipeline finds them
	if ens.ByType[TypeSpike].Detected != 2 || ens.Event.Precision < 0.9 {
		t.Fatalf("ensemble %+v", ens)
	}
	if r.RootCause.Localized == 0 || r.RootCause.Explained == 0 {
		t.Fatalf("root cause %+v", r.RootCause)
	}
	for _, n := range []string{"ewma", "robust_z", "seasonal", "cusum"} {
		c := r.Curves[n]
		if len(c) != len(Thresholds) || c[0].Recall < c[len(c)-1].Recall {
			t.Fatalf("%s curve %+v", n, c)
		}
	}
	rep := &Report{Test: r}
	var md strings.Builder
	rep.Markdown(&md)
	for _, want := range []string{"| **ensemble** |", "| spike | 2 | 2 |", "### Root cause", "False alarm events by kind of day"} {
		if !strings.Contains(md.String(), want) {
			t.Errorf("markdown lacks %q:\n%s", want, md.String())
		}
	}
	for name, draw := range map[string]func(io.Writer, *Result){"pr": PRCurvesSVG, "f1": F1ByTypeSVG} {
		var b strings.Builder
		draw(&b, r)
		d := xml.NewDecoder(strings.NewReader(b.String()))
		n := 0
		for {
			_, err := d.Token()
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatalf("%s svg: %v", name, err)
			}
			n++
		}
		if n < 50 || !strings.HasPrefix(b.String(), "<svg") {
			t.Fatalf("%s svg: %d tokens", name, n)
		}
	}
	if _, err := Run(context.Background(), dir, m, "holdout", Config(), Options{}); err == nil {
		t.Fatal("unknown split accepted")
	}
}

// fakeClaude answers like the Messages API: grounded summaries built from
// the facts in the prompt, or, with lie set, one with an invented number.
func fakeClaude(t *testing.T, lie bool) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []struct{ Content string } `json:"messages"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		msg := req.Messages[0].Content
		var f summarize.IncidentFacts
		json.Unmarshal([]byte(msg[strings.Index(msg, "{"):strings.LastIndex(msg, "}")+1]), &f)
		where := "across segments"
		if len(f.DrillDown) > 0 {
			where = "in " + strings.Join(f.DrillDown, " / ")
		}
		head := f.Metric + " moved " + where
		if lie {
			head = f.Metric + " moved 777% " + where
		}
		text, _ := json.Marshal(map[string]any{"headline": head, "narrative": "The change sits " + where + ".",
			"likely_cause": "Something " + where + ".", "suggested_checks": []string{"Check " + where + "."}})
		json.NewEncoder(w).Encode(map[string]any{"model": "claude-opus-5-5", "stop_reason": "end_turn",
			"content": []map[string]any{{"type": "text", "text": string(text)}}, "usage": map[string]any{"input_tokens": 1000, "output_tokens": 200}})
	}))
}

func TestSummarizeLLM(t *testing.T) {
	dir, m := evalDir(t)
	r, err := Run(context.Background(), dir, m, "test", Config(), Options{})
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name     string
		lie      bool
		grounded float64
	}{{"grounded", false, 1}, {"invented number", true, 0}}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			api := fakeClaude(t, tt.lie)
			defer api.Close()
			l := Summarize(context.Background(), m, r, func(sm *summarize.Metrics) (summarize.Summarizer, string) {
				c := summarize.NewClaude(summarize.ClaudeConfig{APIKey: "sk-test", BaseURL: api.URL, Metrics: sm})
				return c, c.Model()
			})
			if l.Incidents != r.RootCause.Explained || l.GroundedRate != tt.grounded || l.TokensPerSummary != 1200 {
				t.Fatalf("%+v", l)
			}
			if want := float64(l.Incidents) * (1000*PriceInputPerMTok + 200*PriceOutputPerMTok) / 1e6; math.Abs(l.CostUSD-want) > 1e-4 {
				t.Fatalf("cost %v, want %v", l.CostUSD, want)
			}
			// the fake names the drill-down path, like the template does
			if l.NamesTruth != l.TemplateNamesTruth {
				t.Fatalf("names %v, template %v", l.NamesTruth, l.TemplateNamesTruth)
			}
		})
	}
}
