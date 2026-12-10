package rootcause

import (
	"testing"

	"github.com/ritzjosh08-wq/kpipulse/internal/expr"
)

func env(sessions, orders float64) expr.MapEnv {
	return expr.MapEnv{Sums: map[string]float64{"sessions": sessions, "orders": orders}, N: 1}
}

func add(envs ...expr.MapEnv) expr.MapEnv {
	out := expr.MapEnv{Sums: map[string]float64{}}
	for _, e := range envs {
		for k, v := range e.Sums {
			out.Sums[k] += v
		}
		out.N += e.N
	}
	return out
}

// A conversion drop caused only by android: sessions are unchanged
// everywhere, android orders collapse. Region is spread evenly so it must
// not win.
func TestConversionDropBlamesAndroid(t *testing.T) {
	kpi := expr.MustParse("sum(orders) / sum(sessions)")

	expIOS, expAndroid, expWeb := env(3000, 120), env(4000, 120), env(3000, 90)
	actIOS, actAndroid, actWeb := env(3000, 121), env(4000, 12), env(3000, 89)
	total := add(actIOS, actAndroid, actWeb)

	half := func(e expr.MapEnv) expr.MapEnv {
		return expr.MapEnv{Sums: map[string]float64{"sessions": e.Sums["sessions"] / 2, "orders": e.Sums["orders"] / 2}, N: 1}
	}
	expAll, actAll := add(expIOS, expAndroid, expWeb), total

	dims := []Dimension{
		{Name: "region", Slices: []Slice{
			{Value: "us", Actual: half(actAll), Expected: half(expAll)},
			{Value: "eu", Actual: half(actAll), Expected: half(expAll)},
		}},
		{Name: "device", Slices: []Slice{
			{Value: "ios", Actual: actIOS, Expected: expIOS},
			{Value: "android", Actual: actAndroid, Expected: expAndroid},
			{Value: "web", Actual: actWeb, Expected: expWeb},
		}},
	}
	causes := Analyze(kpi, total, dims)
	if len(causes) == 0 {
		t.Fatal("no causes found")
	}
	top := causes[0]
	if top.Dimension != "device" {
		t.Fatalf("top dimension = %s, want device (causes: %+v)", top.Dimension, causes)
	}
	c := top.Contributors[0]
	if c.Value != "android" || c.ExplanatoryPower < 0.95 {
		t.Fatalf("top contributor = %+v, want android with EP >= 0.95", c)
	}
	if float64(c.Actual) >= float64(c.Expected) {
		t.Fatalf("android actual %v should be below expected %v", c.Actual, c.Expected)
	}
}

// A brand-new country appears and explains a sessions spike.
func TestNewSegmentExplainsSpike(t *testing.T) {
	kpi := expr.MustParse("sum(sessions)")
	zero := expr.MapEnv{Sums: map[string]float64{}}
	dims := []Dimension{{Name: "country", Slices: []Slice{
		{Value: "us", Actual: env(5020, 0), Expected: env(5000, 0)},
		{Value: "uk", Actual: env(2990, 0), Expected: env(3000, 0)},
		{Value: "br", Actual: env(6000, 0), Expected: zero},
	}}}
	total := add(env(5020, 0), env(2990, 0), env(6000, 0))
	causes := Analyze(kpi, total, dims)
	if len(causes) != 1 || causes[0].Contributors[0].Value != "br" {
		t.Fatalf("causes = %+v, want country=br", causes)
	}
	if ep := causes[0].Contributors[0].ExplanatoryPower; ep < 0.95 {
		t.Fatalf("br EP = %v", ep)
	}
}

// A count()-only KPI uses row counts for surprise.
func TestCountOnlyKPI(t *testing.T) {
	kpi := expr.MustParse("count()")
	rows := func(n float64) expr.MapEnv { return expr.MapEnv{Sums: map[string]float64{}, N: n} }
	dims := []Dimension{{Name: "service", Slices: []Slice{
		{Value: "api", Actual: rows(10), Expected: rows(10)},
		{Value: "auth", Actual: rows(90), Expected: rows(10)},
	}}}
	causes := Analyze(kpi, rows(100), dims)
	if len(causes) != 1 || causes[0].Contributors[0].Value != "auth" || causes[0].Surprise <= 0 {
		t.Fatalf("causes = %+v", causes)
	}
}

// No deviation, or a NaN KPI, means nothing to explain.
func TestNothingToExplain(t *testing.T) {
	kpi := expr.MustParse("sum(orders) / sum(sessions)")
	same := []Dimension{{Name: "device", Slices: []Slice{{Value: "ios", Actual: env(100, 3), Expected: env(100, 3)}}}}
	if c := Analyze(kpi, env(100, 3), same); c != nil {
		t.Fatalf("expected no causes, got %+v", c)
	}
	if c := Analyze(kpi, env(0, 0), same); c != nil {
		t.Fatalf("expected no causes for NaN KPI, got %+v", c)
	}
}

func TestJSDivergence(t *testing.T) {
	if js(0.5, 0.5) != 0 {
		t.Fatal("identical shares must have zero divergence")
	}
	if js(0, 0.5) <= 0 || js(0.4, 0.1) <= js(0.4, 0.3) {
		t.Fatal("divergence must grow with the shift")
	}
}
