package rootcause

import (
	"reflect"
	"sort"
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
	expAll := add(expIOS, expAndroid, expWeb)
	dims := []Dimension{
		{Name: "region", Slices: []Slice{
			{Value: "us", Actual: half(total), Expected: half(expAll)},
			{Value: "eu", Actual: half(total), Expected: half(expAll)},
		}},
		{Name: "device", Slices: []Slice{
			{Value: "ios", Actual: actIOS, Expected: expIOS},
			{Value: "android", Actual: actAndroid, Expected: expAndroid},
			{Value: "web", Actual: actWeb, Expected: expWeb},
		}},
	}
	causes := Analyze(kpi, total, dims)
	if len(causes) == 0 || causes[0].Dimension != "device" {
		t.Fatalf("top dimension wrong: %+v", causes)
	}
	c := causes[0].Contributors[0]
	if c.Value != "android" || c.ExplanatoryPower < 0.95 {
		t.Fatalf("top contributor = %+v, want android with EP >= 0.95", c)
	}
	if float64(c.Actual) >= float64(c.Expected) || c.ActualShare >= c.ExpectedShare {
		t.Fatalf("android should be below expectation: %+v", c)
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
	causes := Analyze(kpi, add(env(5020, 0), env(2990, 0), env(6000, 0)), dims)
	if len(causes) != 1 || causes[0].Contributors[0].Value != "br" || causes[0].Contributors[0].ExplanatoryPower < 0.95 {
		t.Fatalf("causes = %+v, want country=br", causes)
	}
	if causes[0].Contributors[0].ExpectedShare != 0 {
		t.Fatal("a new segment has zero expected share")
	}
}

// grid builds device × region cells where every cell expects 1000
// sessions and 30 orders, and failing cells get 0 orders.
type grid struct {
	act, exp map[[2]string]expr.MapEnv
}

func newGrid(fails func(device, region string) bool) grid {
	g := grid{act: map[[2]string]expr.MapEnv{}, exp: map[[2]string]expr.MapEnv{}}
	for _, d := range []string{"ios", "android", "web"} {
		for _, r := range []string{"eu", "us", "apac"} {
			k := [2]string{d, r}
			g.exp[k] = env(1000, 30)
			g.act[k] = env(1000, 30)
			if fails(d, r) {
				g.act[k] = env(1000, 0)
			}
		}
	}
	return g
}

// slices sums cells matching keep, grouped by the chosen coordinate.
func (g grid) slices(dim int, keep func(k [2]string) bool) []Slice {
	act, exp := map[string][]expr.MapEnv{}, map[string][]expr.MapEnv{}
	for k := range g.exp {
		if keep(k) {
			act[k[dim]] = append(act[k[dim]], g.act[k])
			exp[k[dim]] = append(exp[k[dim]], g.exp[k])
		}
	}
	var out []Slice
	for v := range act {
		out = append(out, Slice{Value: v, Actual: add(act[v]...), Expected: add(exp[v]...)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Value < out[j].Value })
	return out
}

func (g grid) total(keep func(k [2]string) bool) expr.MapEnv {
	var a []expr.MapEnv
	for k, v := range g.act {
		if keep(k) {
			a = append(a, v)
		}
	}
	return add(a...)
}

// explain runs top-level analysis and drills into the top contributor.
func explain(g grid, kpi *expr.Expr) []Cause {
	all := func([2]string) bool { return true }
	dims := []Dimension{{Name: "device", Slices: g.slices(0, all)}, {Name: "region", Slices: g.slices(1, all)}}
	causes := Analyze(kpi, g.total(all), dims)
	if len(causes) == 0 {
		return nil
	}
	top := causes[0]
	val := top.Contributors[0].Value
	idx, other, otherName := 0, 1, "region"
	if top.Dimension == "region" {
		idx, other, otherName = 1, 0, "device"
	}
	in := func(k [2]string) bool { return k[idx] == val }
	causes[0].Drill = Drill(kpi, g.total(in), []Dimension{{Name: otherName, Slices: g.slices(other, in)}})
	return causes
}

func TestDrillDownFindsTwoDimensionalCause(t *testing.T) {
	kpi := expr.MustParse("sum(orders) / sum(sessions)")
	causes := explain(newGrid(func(d, r string) bool { return d == "android" && r == "eu" }), kpi)
	if len(causes) == 0 || causes[0].Drill == nil {
		t.Fatalf("no drill-down: %+v", causes)
	}
	got := causes[0].Path()
	sort.Strings(got)
	if want := []string{"device=android", "region=eu"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("path = %v, want %v", got, want)
	}
	if ep := causes[0].Drill.Contributors[0].ExplanatoryPower; ep < 0.95 {
		t.Fatalf("drill EP = %v", ep)
	}
}

func TestNoDrillDownWhenSegmentFailsUniformly(t *testing.T) {
	kpi := expr.MustParse("sum(orders) / sum(sessions)")
	causes := explain(newGrid(func(d, _ string) bool { return d == "android" }), kpi)
	if len(causes) == 0 || causes[0].Dimension != "device" || causes[0].Contributors[0].Value != "android" {
		t.Fatalf("top cause = %+v", causes)
	}
	if causes[0].Drill != nil {
		t.Fatalf("uniform android failure drilled into %v", causes[0].Path())
	}
	if p := causes[0].Path(); !reflect.DeepEqual(p, []string{"device=android"}) {
		t.Fatalf("path = %v", p)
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

func TestNothingToExplain(t *testing.T) {
	kpi := expr.MustParse("sum(orders) / sum(sessions)")
	same := []Dimension{{Name: "device", Slices: []Slice{{Value: "ios", Actual: env(100, 3), Expected: env(100, 3)}}}}
	if c := Analyze(kpi, env(100, 3), same); c != nil {
		t.Fatalf("expected no causes, got %+v", c)
	}
	if c := Analyze(kpi, env(0, 0), same); c != nil {
		t.Fatalf("expected no causes for NaN KPI, got %+v", c)
	}
	if c := Analyze(expr.MustParse("max(orders)"), env(1, 1), same); c != nil {
		t.Fatal("min/max KPIs cannot be explained counterfactually")
	}
	if Drill(kpi, env(100, 3), same) != nil {
		t.Fatal("drill with nothing to explain")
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

func BenchmarkAnalyze(b *testing.B) {
	kpi := expr.MustParse("100 * sum(orders) / sum(sessions)")
	g := newGrid(func(d, r string) bool { return d == "android" && r == "eu" })
	all := func([2]string) bool { return true }
	dims := []Dimension{{Name: "device", Slices: g.slices(0, all)}, {Name: "region", Slices: g.slices(1, all)}}
	total := g.total(all)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		Analyze(kpi, total, dims)
	}
}
