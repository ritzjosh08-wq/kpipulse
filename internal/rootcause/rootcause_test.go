package rootcause

import (
	"encoding/json"
	"math"
	"math/rand"
	randv2 "math/rand/v2"
	"strings"
	"testing"
	"time"

	"github.com/ritzjosh08-wq/kpipulse/internal/model"
	"github.com/ritzjosh08-wq/kpipulse/internal/window"
)

var regions = map[string]float64{"us": 0.40, "eu": 0.35, "apac": 0.20, "latam": 0.05}
var channels = map[string]float64{"web": 0.45, "mobile": 0.45, "partner": 0.10}

// scenario builds an Input for a sum metric of total 10,000 where factor
// gives each cell's actual multiplier.
func scenario(factor func(region, channel string) float64) Input {
	in := Input{Metric: "revenue", Unit: "$", TS: time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC), Step: time.Minute, Agg: window.AggSum,
		Segments: map[string]*window.Agg{}, Baseline: map[string]window.Stat{}}
	for r, rs := range regions {
		for c, cs := range channels {
			key := model.SegmentKey(map[string]string{"region": r, "channel": c})
			exp := 10000 * rs * cs
			act := exp * factor(r, c)
			in.Segments[key] = &window.Agg{Sum: act, Count: int64(100 * rs * cs * factor(r, c))}
			in.Baseline[key] = window.Stat{Sum: exp, Count: 100 * rs * cs}
			in.Actual += act
			in.Expected += exp
		}
	}
	return in
}

func opts() Options { return Options{MaxDepth: 2, MaxSegments: 5, MaxLag: 5} }

func TestDrillDown(t *testing.T) {
	tests := []struct {
		name    string
		factor  func(r, c string) float64
		path    string
		topDim  string
		contrib float64 // contribution of the deepest path segment
	}{
		{"eu mobile outage", func(r, c string) float64 {
			if r == "eu" && c == "mobile" {
				return 0.05
			}
			return 1
		}, "region=eu/channel=mobile", "region", 1},
		{"mobile fails everywhere: no misleading drill", func(_, c string) float64 {
			if c == "mobile" {
				return 0.2
			}
			return 1
		}, "channel=mobile", "channel", 1},
		{"small segment, big shift", func(r, _ string) float64 {
			if r == "latam" {
				return 3
			}
			return 1
		}, "region=latam", "region", 1},
		{"partner spike inside us only", func(r, c string) float64 {
			if r == "us" && c == "partner" {
				return 4
			}
			return 1
		}, "channel=partner/region=us", "channel", 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rep := Analyze(scenario(tt.factor), opts())
			if got := rep.TopSegment(); got != tt.path {
				t.Fatalf("path = %q, want %q\n%s", got, tt.path, strings.Join(rep.Explanations, "\n"))
			}
			if rep.Dimensions[0].Dimension != tt.topDim {
				t.Fatalf("top dimension %q", rep.Dimensions[0].Dimension)
			}
			seg, ok := findPath(rep.Dimensions, rep.TopPath)
			if !ok || math.Abs(seg.Contribution-tt.contrib) > 0.02 {
				t.Fatalf("contribution %.3f, want %.2f", seg.Contribution, tt.contrib)
			}
			// contributions of one dimension add up to the whole delta
			sum := 0.0
			for _, s := range rep.Dimensions[0].Segments {
				sum += s.Contribution
			}
			if math.Abs(sum-1) > 1e-9 {
				t.Fatalf("contributions sum to %v", sum)
			}
			if rep.Summary == "" || len(rep.Explanations) == 0 {
				t.Fatal("no explanation")
			}
		})
	}
}

// A failure confined to region=eu, channel=mobile that splits evenly over
// two mobile devices: the drill must go to channel=mobile (which holds the
// whole change), not stop because the more surprising device split has no
// single winner.
func TestDrillPicksConcentratedDimension(t *testing.T) {
	devices := map[string]struct {
		channel string
		share   float64
	}{"desktop": {"web", 0.40}, "tablet": {"web", 0.07}, "ios": {"mobile", 0.30}, "android": {"mobile", 0.23}}
	in := Input{Metric: "checkout_errors", TS: time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC), Step: time.Minute, Agg: window.AggSum,
		Segments: map[string]*window.Agg{}, Baseline: map[string]window.Stat{}}
	for r, rs := range regions {
		for d, ds := range devices {
			key := model.SegmentKey(map[string]string{"region": r, "channel": ds.channel, "device": d})
			exp := 1000 * rs * ds.share
			act := exp
			if r == "eu" && ds.channel == "mobile" {
				act += 200 // the same absolute spike on each mobile device
			}
			in.Segments[key] = &window.Agg{Sum: act, Count: 10}
			in.Baseline[key] = window.Stat{Sum: exp, Count: 10}
			in.Actual += act
			in.Expected += exp
		}
	}
	rep := Analyze(in, opts())
	if got := rep.TopSegment(); got != "region=eu/channel=mobile" {
		t.Fatalf("path = %q\n%s", got, strings.Join(rep.Explanations, "\n"))
	}
	seg, _ := findPath(rep.Dimensions, rep.TopPath[:1])
	if len(seg.Children) == 0 || seg.Children[0].Path[1].Name != "channel" {
		t.Fatalf("children of the top segment: %+v", seg.Children)
	}
}

// A dimension implied by the parent (every android device is mobile) must
// not extend the path: the drill goes to the dimension that has a choice.
func TestDrillSkipsImpliedDimension(t *testing.T) {
	devices := map[string]struct {
		channel string
		share   float64
	}{"desktop": {"web", 0.5}, "ios": {"mobile", 0.3}, "android": {"mobile", 0.2}}
	in := Input{Metric: "p95_latency_ms", TS: time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC), Step: time.Minute, Agg: window.AggSum,
		Segments: map[string]*window.Agg{}, Baseline: map[string]window.Stat{}}
	for r, rs := range regions {
		for d, dv := range devices {
			key := model.SegmentKey(map[string]string{"region": r, "channel": dv.channel, "device": d})
			exp := 1000 * rs * dv.share
			act := exp * 1.01 // a little drift everywhere, as in real data
			if r == "us" && d == "android" {
				act = exp * 3
			}
			in.Segments[key] = &window.Agg{Sum: act, Count: 10}
			in.Baseline[key] = window.Stat{Sum: exp, Count: 10}
			in.Actual += act
			in.Expected += exp
		}
	}
	rep := Analyze(in, opts())
	if got := rep.TopSegment(); got != "device=android/region=us" && got != "region=us/device=android" {
		t.Fatalf("path = %q\n%s", got, strings.Join(rep.Explanations, "\n"))
	}
}

func TestSummaryText(t *testing.T) {
	rep := Analyze(scenario(func(r, c string) float64 {
		if r == "eu" && c == "mobile" {
			return 0.05
		}
		return 1
	}), opts())
	want := "revenue dropped 15.0% ($8,504 vs $10,000 expected). region=eu / channel=mobile explains 100% of the change: $78.8 vs $1,575 expected (-95.0%)."
	if rep.Summary != want {
		t.Fatalf("summary:\n got %s\nwant %s", rep.Summary, want)
	}
	if !strings.Contains(rep.Explanations[1], "Within region=eu, channel=mobile accounts for 100%") {
		t.Fatalf("explanations: %q", rep.Explanations)
	}
}

func TestAverageMetric(t *testing.T) {
	// checkout latency: EU is three times slower; volumes unchanged
	in := Input{Metric: "latency_ms", Unit: "ms", Agg: window.AggAvg, Step: time.Minute, Segments: map[string]*window.Agg{}, Baseline: map[string]window.Stat{}}
	var sum, cnt, esum float64
	for r, share := range regions {
		key := "region=" + r
		n := 1000 * share
		lat := 800.0
		act := lat
		if r == "eu" {
			act = 2400
		}
		in.Segments[key] = &window.Agg{Sum: act * n, Count: int64(n)}
		in.Baseline[key] = window.Stat{Sum: lat * n, Count: n}
		sum += act * n
		cnt += n
		esum += lat * n
	}
	in.Actual, in.Expected = sum/cnt, esum/cnt
	rep := Analyze(in, opts())
	if rep.TopSegment() != "region=eu" {
		t.Fatalf("path %q", rep.TopSegment())
	}
	seg, _ := findPath(rep.Dimensions, rep.TopPath)
	if seg.Actual != 2400 || seg.Expected != 800 || math.Abs(seg.Contribution-1) > 1e-9 {
		t.Fatalf("segment %+v", seg)
	}
}

func TestReportAlwaysEncodes(t *testing.T) {
	in := Input{Metric: "latency_ms", Agg: window.AggAvg, Actual: 900, Expected: 800, Step: time.Minute,
		Segments: map[string]*window.Agg{"region=eu": {Sum: 900, Count: 1}},
		Baseline: map[string]window.Stat{"region=eu": {Sum: 800, Count: 1}, "region=us": {Sum: 0, Count: 0}}}
	rep := Analyze(in, opts())
	if _, err := json.Marshal(rep); err != nil {
		t.Fatalf("report does not encode: %v", err)
	}
}

func TestNonDecomposableAndEmpty(t *testing.T) {
	in := scenario(func(string, string) float64 { return 2 })
	in.Agg = window.AggMax
	rep := Analyze(in, opts())
	if len(rep.Dimensions) != 0 || !strings.Contains(strings.Join(rep.Explanations, " "), "No dimension breakdown") {
		t.Fatalf("max metric: %+v", rep.Dimensions)
	}
	rep = Analyze(Input{Metric: "x", Actual: 5, Expected: 5}, Options{})
	if len(rep.Dimensions) != 0 || rep.Summary == "" {
		t.Fatal("empty input")
	}
}

func TestCorrelation(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	n := 60
	target := make([]float64, n)
	errorsLead := make([]float64, n)
	same := make([]float64, n)
	noise := make([]float64, n)
	for i := range target {
		target[i] = 10000 + 50*r.NormFloat64()
		errorsLead[i] = 20 + 2*r.NormFloat64()
		same[i] = 500 + 5*r.NormFloat64()
		noise[i] = 100 + 10*r.NormFloat64()
	}
	// errors jump at 47, revenue drops at 50 (three buckets later); orders drop with revenue
	for i := 47; i < n; i++ {
		errorsLead[i] += 400
	}
	for i := 50; i < n; i++ {
		target[i] -= 1500
		same[i] -= 75
	}
	target[52] = math.NaN() // a missing bucket must not break anything
	in := Input{Metric: "revenue", Step: time.Minute, Target: target, Related: []History{
		{"checkout_errors", errorsLead}, {"orders", same}, {"noise", noise}, {"revenue", target}, {"short", []float64{1, 2}},
	}}
	rep := Analyze(in, opts())
	if len(rep.Correlations) != 2 {
		t.Fatalf("correlations %+v", rep.Correlations)
	}
	byName := map[string]model.Correlation{}
	for _, c := range rep.Correlations {
		byName[c.Metric] = c
	}
	e := byName["checkout_errors"]
	if e.Lag != 3 || e.R > -0.8 {
		t.Fatalf("errors: lag %d r %.2f", e.Lag, e.R)
	}
	if !strings.HasPrefix(e.Text, "checkout_errors leads revenue by 3 min, r = -0.") {
		t.Fatalf("text %q", e.Text)
	}
	if o := byName["orders"]; o.Lag != 0 || o.R < 0.5 {
		t.Fatalf("orders: lag %d r %.2f", o.Lag, o.R)
	}
	if !strings.Contains(rep.Summary, "leads revenue by 3 min") {
		t.Fatalf("summary %q", rep.Summary)
	}
}

func TestCorrText(t *testing.T) {
	tests := []struct {
		lag  int
		step float64
		want string
	}{
		{3, 1, "a leads b by 3 min, r = -0.87"},
		{-2, 5, "a lags b by 10 min, r = -0.87"},
		{1, 60, "a leads b by 1 h, r = -0.87"},
		{2, 1.0 / 6, "a leads b by 20 s, r = -0.87"},
		{0, 1, "a moves with b in the same bucket, r = -0.87"},
	}
	for _, tt := range tests {
		if got := corrText("a", "b", -0.87, tt.lag, tt.step); got != tt.want {
			t.Errorf("corrText(%d, %v) = %q", tt.lag, tt.step, got)
		}
	}
}

func TestJSTermAndPearson(t *testing.T) {
	tests := []struct {
		p, q, want float64
	}{
		{0.5, 0.5, 0},
		{1, 0, 0.5},
		{0, 1, 0.5},
	}
	for _, tt := range tests {
		if got := jsTerm(tt.p, tt.q); math.Abs(got-tt.want) > 1e-12 {
			t.Errorf("jsTerm(%v,%v) = %v", tt.p, tt.q, got)
		}
	}
	x := []float64{1, 2, 3, 4, 5}
	if r, n := pearson(x, []float64{2, 4, 6, 8, 10}, 0); r < 0.9999 || n != 5 {
		t.Errorf("r=%v n=%d", r, n)
	}
	if r, _ := pearson(x, []float64{5, 4, 3, 2, 1}, 0); r > -0.9999 {
		t.Errorf("r=%v", r)
	}
	if r, _ := pearson(x, []float64{1, 1, 1, 1, 1}, 0); !math.IsNaN(r) {
		t.Errorf("constant series r=%v", r)
	}
	if got := lagOrder(2); len(got) != 5 || got[1] != 1 || got[2] != -1 {
		t.Errorf("lagOrder %v", got)
	}
}

func TestNum(t *testing.T) {
	tests := []struct {
		v    float64
		unit string
		want string
	}{
		{1234567.4, "", "1,234,567"},
		{-1575, "$", "-$1,575"},
		{78.75, "$", "$78.8"},
		{0.1234, "", "0.123"},
		{2400, "ms", "2,400 ms"},
		{math.NaN(), "", "n/a"},
		{999, "", "999"},
	}
	if pctAbs(-0.001) != "0%" {
		t.Error("tiny negative should print 0%")
	}
	for _, tt := range tests {
		if got := num(tt.v, tt.unit); got != tt.want {
			t.Errorf("num(%v, %q) = %q, want %q", tt.v, tt.unit, got, tt.want)
		}
	}
	if signedPct(math.Inf(1)) != "n/a" || pctAbs(math.NaN()) != "n/a" || capital("") != "" {
		t.Error("edge cases")
	}
}

func BenchmarkAnalyze(b *testing.B) {
	in := scenario(func(r, c string) float64 {
		if r == "eu" && c == "mobile" {
			return 0.05
		}
		return 1
	})
	in.Target = make([]float64, 60)
	in.Related = []History{{"orders", make([]float64, 60)}, {"checkout_errors", make([]float64, 60)}}
	for i := range in.Target {
		in.Target[i] = float64(i % 7)
		in.Related[0].Values[i] = float64(i % 5)
		in.Related[1].Values[i] = float64(i % 3)
	}
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		Analyze(in, Options{MaxDepth: 2, MaxSegments: 5, MaxLag: 10})
	}
}

// An incident is a run of residuals. Correlating residuals finds the
// shared run at lag 0; differencing reduces it to two noisy spikes.
func TestResidualCorrelation(t *testing.T) {
	rng := randv2.New(randv2.NewPCG(3, 4))
	const n, from = 60, 50
	target := make([]float64, n)
	errs := make([]float64, n)
	for i := range target {
		target[i] = 300 * rng.NormFloat64() // noisy revenue residual
		errs[i] = 3 * rng.NormFloat64()
		if i >= from {
			target[i] -= 1900
			errs[i] += 110
		}
	}
	tests := []struct {
		name      string
		residuals bool
		minAbsR   float64
		lag       int
	}{
		{"residuals", true, 0.9, 0},
		{"differences", false, 0, 0},
	}
	var rs [2]float64
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r, lag, _, ok := crossCorrelate(target, errs, 10, 10, !tt.residuals)
			if !ok || math.Abs(r) < tt.minAbsR || r > 0 || (tt.residuals && lag != tt.lag) {
				t.Fatalf("r = %.2f lag %d", r, lag)
			}
			rs[i] = math.Abs(r)
		})
	}
	if rs[0] <= rs[1] {
		t.Fatalf("residual |r| %.2f should beat differenced |r| %.2f", rs[0], rs[1])
	}
}

func TestLagMargin(t *testing.T) {
	// related leads by 2 buckets exactly: the lag must be found.
	base := make([]float64, 80)
	rng := randv2.New(randv2.NewPCG(5, 6))
	for i := range base {
		base[i] = rng.NormFloat64()
	}
	target := make([]float64, 70)
	related := make([]float64, 70)
	for i := range target {
		target[i] = base[i]
		related[i] = base[i+2] // related[t] = target[t+2]: related moves first
	}
	if r, lag, _, _ := crossCorrelate(target, related, 5, 10, false); lag != 2 || r < 0.99 {
		t.Fatalf("lag %d r %.2f", lag, r)
	}
}
