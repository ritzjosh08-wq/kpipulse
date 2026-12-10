package eval

import (
	"strings"
	"testing"

	"github.com/ritzjosh08-wq/kpipulse/internal/engine"
	"github.com/ritzjosh08-wq/kpipulse/internal/sim"
	"github.com/ritzjosh08-wq/kpipulse/internal/stream"
)

func run(t *testing.T, sc sim.Config, minutes int) Result {
	t.Helper()
	r, err := Run(engine.DefaultConfig(), sc, minutes)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// TestEndToEndScenarios replays the three scripted incidents and checks
// detection, root cause, drill-down, correlation and impact.
func TestEndToEndScenarios(t *testing.T) {
	r := run(t, sim.Config{Seed: 42}, 600)
	byName := map[string]IncidentResult{}
	for _, ir := range r.Incidents {
		byName[ir.Name] = ir
		t.Logf("%-28s detected=%v kpis=%v cause=%v drill=%v delay=%d %v", ir.Name, ir.Detected, ir.KPIs,
			ir.CauseOK, ir.DrillOK, ir.DelayMin, ir.TopCauses)
	}

	android := byName[sim.AndroidOutage.Name]
	if !android.Detected || !android.CauseOK || android.DelayMin > 1 {
		t.Fatalf("android outage: %+v", android)
	}
	bots := byName[sim.BotTraffic.Name]
	if strings.Join(bots.KPIs, ",") != "conversion_rate,sessions" || !bots.CauseOK {
		t.Fatalf("bot traffic: %+v", bots)
	}
	eu := byName[sim.EUCheckoutLatency.Name]
	if !eu.Detected || !eu.CauseOK || !eu.DrillOK {
		t.Fatalf("EU latency: %+v", eu)
	}
	if len(r.FalseIncidents) != 0 {
		t.Fatalf("false incidents: %v", r.FalseIncidents)
	}

	store := r.Pipeline.Store
	get := func(id string) engine.Incident {
		inc, _ := store.Incident(id)
		return inc
	}
	// Android: negative revenue impact, no sessions incident.
	for _, id := range android.IncidentID {
		if inc := get(id); inc.KPI == "revenue" && (inc.Impact >= 0 || inc.ImpactMeasure != "revenue") {
			t.Fatalf("android revenue impact = %v", inc.Impact)
		}
	}
	for _, k := range android.KPIs {
		if k == "sessions" {
			t.Fatal("sessions incident during android outage")
		}
	}
	// Bots: sessions spike and conversion drop share one correlation group.
	a, b := get(bots.IncidentID[0]), get(bots.IncidentID[1])
	if a.GroupID != b.GroupID {
		t.Fatalf("bot incidents not correlated: %s vs %s", a.GroupID, b.GroupID)
	}
	// EU: the drill path names the region then a mobile device.
	inc := get(eu.IncidentID[0])
	if !strings.HasPrefix(inc.CauseKey, "region=eu → device=") || strings.Contains(inc.CauseKey, "web") {
		t.Fatalf("EU cause path = %q", inc.CauseKey)
	}
}

// TestAccuracyAcrossSeeds is the headline quality gate.
func TestAccuracyAcrossSeeds(t *testing.T) {
	seeds := 6
	if testing.Short() {
		seeds = 2
	}
	var rs []Result
	for seed := int64(1); seed <= int64(seeds); seed++ {
		rs = append(rs, run(t, sim.Config{Seed: seed}, 600))
	}
	s := Summarize(rs)
	t.Logf("\n%s", s)
	if s.Points.Precision() < 0.9 || s.Points.Recall() < 0.8 {
		t.Fatalf("P=%.3f R=%.3f", s.Points.Precision(), s.Points.Recall())
	}
	if s.Detected != s.Incidents || s.CauseOK < s.Incidents*9/10 || s.DrillOK < s.Incidents*9/10 {
		t.Fatalf("detected %d cause %d drill %d of %d", s.Detected, s.CauseOK, s.DrillOK, s.Incidents)
	}
	if s.FalseIncidents > seeds/3 {
		t.Fatalf("%d false incidents", s.FalseIncidents)
	}
}

// TestQuietRun: traffic with no incidents raises (almost) nothing.
func TestQuietRun(t *testing.T) {
	r := run(t, sim.Config{Seed: 9, Quiet: true}, 720)
	rate := float64(r.Points.FP) / float64(r.Points.FP+r.Points.TN)
	t.Logf("anomalous points %.3f%%, incidents %v", 100*rate, r.FalseIncidents)
	if rate >= 0.01 || len(r.FalseIncidents) != 0 || len(r.Incidents) != 0 {
		t.Fatalf("quiet run: rate=%.4f incidents=%v", rate, r.FalseIncidents)
	}
	if !strings.Contains(Summarize([]Result{r}).String(), "false incidents      0") {
		t.Fatal("summary rendering")
	}
}

// BenchmarkPipeline measures end-to-end ingest throughput including
// windowing, detection, root cause, incidents and the store.
func BenchmarkPipeline(b *testing.B) {
	g := sim.New(sim.Config{Seed: 1})
	var evs []stream.Event
	for g.Minute() < 600 {
		evs = append(evs, g.Next()...)
	}
	b.ReportAllocs()
	b.ResetTimer()
	var p *engine.Pipeline
	for i := 0; i < b.N; i++ {
		if i%len(evs) == 0 {
			b.StopTimer()
			p, _ = engine.NewPipeline(engine.DefaultConfig())
			b.StartTimer()
		}
		_ = p.Ingest(evs[i%len(evs)])
	}
	b.ReportMetric(float64(b.N)/b.Elapsed().Seconds(), "events/s")
}
