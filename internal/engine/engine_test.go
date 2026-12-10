package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	numpkg "github.com/ritzjosh08-wq/kpipulse/internal/num"
	"github.com/ritzjosh08-wq/kpipulse/internal/rootcause"
	"github.com/ritzjosh08-wq/kpipulse/internal/sim"
	"github.com/ritzjosh08-wq/kpipulse/internal/stream"
)

// runSim pushes minutes of simulated traffic through a fresh pipeline.
func runSim(t testing.TB, cfg sim.Config, minutes int) *Pipeline {
	t.Helper()
	p, err := NewPipeline(DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	g := sim.New(cfg)
	for g.Minute() < minutes {
		for _, e := range g.Next() {
			if err := p.Ingest(e); err != nil {
				t.Fatal(err)
			}
		}
	}
	p.Flush()
	return p
}

// realIncidents returns non-dismissed incidents for kpi overlapping inc.
func realIncidents(p *Pipeline, kpi string, window sim.Incident) []Incident {
	from := sim.New(sim.Config{}).Time(window.StartMinute)
	to := from.Add(time.Duration(window.Minutes) * time.Minute)
	var out []Incident
	for _, inc := range p.Store.Incidents() {
		if inc.KPI == kpi && inc.Status != StatusDismissed && inc.Start.Before(to) && inc.End.After(from) {
			out = append(out, inc)
		}
	}
	return out
}

func topContributor(t *testing.T, inc Incident) (string, rootcause.Contributor) {
	t.Helper()
	if len(inc.Causes) == 0 || len(inc.Causes[0].Contributors) == 0 {
		t.Fatalf("%s has no causes", inc.ID)
	}
	return inc.Causes[0].Dimension, inc.Causes[0].Contributors[0]
}

func TestEndToEndAndroidOutage(t *testing.T) {
	p := runSim(t, sim.Config{Seed: 42}, 360)
	incs := realIncidents(p, "conversion_rate", sim.AndroidOutage)
	if len(incs) != 1 {
		t.Fatalf("conversion_rate incidents during outage = %d, want 1", len(incs))
	}
	inc := incs[0]
	dim, top := topContributor(t, inc)
	if dim != "device" || top.Value != "android" {
		t.Fatalf("blamed %s=%s, want device=android (%s)", dim, top.Value, inc.TopCause)
	}
	if !strings.HasPrefix(inc.TopCause, "device=android") {
		t.Fatalf("TopCause = %q", inc.TopCause)
	}
	if inc.Impact >= 0 || inc.ImpactMeasure != "revenue" {
		t.Fatalf("impact = %v %s, want negative revenue", inc.Impact, inc.ImpactMeasure)
	}
	if inc.Buckets < 20 || inc.Direction != "drop" || inc.Status != StatusResolved {
		t.Fatalf("incident = %+v", inc)
	}
	if s := realIncidents(p, "sessions", sim.AndroidOutage); len(s) != 0 {
		t.Fatalf("sessions incident during android outage: %+v", s)
	}
}

func TestEndToEndBotTraffic(t *testing.T) {
	p := runSim(t, sim.Config{Seed: 42}, 520)
	for _, kpi := range []string{"sessions", "conversion_rate"} {
		incs := realIncidents(p, kpi, sim.BotTraffic)
		if len(incs) != 1 {
			t.Fatalf("%s incidents during bot traffic = %d, want 1", kpi, len(incs))
		}
		dim, top := topContributor(t, incs[0])
		if dim != "channel" || top.Value != "paid" {
			t.Fatalf("%s blamed %s=%s, want channel=paid", kpi, dim, top.Value)
		}
	}
	if s := realIncidents(p, "sessions", sim.BotTraffic)[0]; s.Direction != "spike" {
		t.Fatalf("sessions direction = %s", s.Direction)
	}
}

func TestQuietRunHasNoIncidents(t *testing.T) {
	for _, seed := range []int64{1, 2, 3} {
		p := runSim(t, sim.Config{Seed: seed, Quiet: true}, 600)
		points := p.Metrics.Windows.Load() * int64(len(p.Config.KPIs))
		if rate := float64(p.Metrics.Anomalies.Load()) / float64(points); rate >= 0.01 {
			t.Errorf("seed %d: %.2f%% anomalous points, want < 1%%", seed, 100*rate)
		}
		for _, inc := range p.Store.Incidents() {
			if inc.Status != StatusDismissed {
				t.Errorf("seed %d: incident on a quiet run: %+v", seed, inc)
			}
		}
	}
}

func TestOutageShowsAsZero(t *testing.T) {
	p, _ := NewPipeline(DefaultConfig())
	g := sim.New(sim.Config{Seed: 9, Quiet: true})
	for g.Minute() < 120 {
		for _, e := range g.Next() {
			p.Ingest(e)
		}
	}
	for g.Minute() < 125 { // five minutes with no data at all
		g.Next()
	}
	for g.Minute() < 130 {
		for _, e := range g.Next() {
			p.Ingest(e)
		}
	}
	p.Flush()
	var zeroes, flagged int
	for _, pt := range p.Store.KPIs(0)[0].Points { // sessions
		if pt.Value == 0 {
			zeroes++
			if pt.Anomaly {
				flagged++
			}
		}
	}
	if zeroes != 5 || flagged != 5 {
		t.Fatalf("gap buckets: %d zero, %d flagged; want 5 and 5", zeroes, flagged)
	}
	// Conversion rate in the gap is 0/0: no data, not an anomaly.
	for _, s := range p.Store.KPIs(0) {
		if s.Name != "conversion_rate" {
			continue
		}
		nan := 0
		for _, pt := range s.Points {
			if !pt.Value.Valid() {
				nan++
				if pt.Anomaly {
					t.Fatal("NaN point flagged as anomaly")
				}
			}
		}
		if nan != 5 {
			t.Fatalf("conversion NaN points = %d, want 5", nan)
		}
	}
	if _, err := json.Marshal(p.Store.KPIs(0)); err != nil {
		t.Fatalf("NaN broke JSON encoding: %v", err)
	}
}

func TestIncidentTracker(t *testing.T) {
	tr := NewIncidentTracker(3, 2)
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	at := func(i int) time.Time { return t0.Add(time.Duration(i) * time.Minute) }
	causes := []rootcause.Cause{{Dimension: "device", ExplanatoryPower: 0.94,
		Contributors: []rootcause.Contributor{{Value: "android", ExplanatoryPower: 0.94}}}}
	anom := func(i int, score float64) []Anomaly {
		return []Anomaly{{KPI: "orders", Time: at(i), Score: nf(score), Severity: "minor", Direction: "drop", Impact: -10, Causes: causes}}
	}

	// A one-bucket blip is dismissed after 3 quiet buckets.
	tr.Observe(at(1), anom(0, -4))
	for i := 1; i <= 2; i++ {
		if ch := tr.Observe(at(i+1), nil); len(ch) != 0 {
			t.Fatalf("resolved too early at quiet bucket %d", i)
		}
	}
	ch := tr.Observe(at(4), nil)
	if len(ch) != 1 || ch[0].Status != StatusDismissed {
		t.Fatalf("blip = %+v, want dismissed", ch)
	}

	// A 12-bucket incident with a short gap stays one incident, escalates,
	// keeps the peak's causes and accumulates impact.
	var last []Incident
	for i := 10; i < 22; i++ {
		if i == 15 {
			tr.Observe(at(i+1), nil) // a single quiet bucket inside the incident
			continue
		}
		score := -4.0
		if i == 12 {
			score = -9
		}
		a := anom(i, score)
		last = tr.Observe(at(i+1), a)
		if a[0].IncidentID != "INC-0002" {
			t.Fatalf("anomaly %d got incident %q", i, a[0].IncidentID)
		}
	}
	inc := last[0]
	if inc.Buckets != 11 || inc.Severity != "major" || float64(inc.PeakScore) != -9 || float64(inc.Impact) != -110 {
		t.Fatalf("incident = %+v", inc)
	}
	if inc.TopCause != "device=android (94%)" {
		t.Fatalf("TopCause = %q", inc.TopCause)
	}
	if fl := tr.Flush(); len(fl) != 1 || fl[0].Status != StatusResolved {
		t.Fatalf("flush = %+v", fl)
	}
	if Describe(nil) != "no clear cause" {
		t.Fatal("Describe(nil)")
	}
}

func TestStore(t *testing.T) {
	cfg := DefaultConfig()
	kpis, _ := cfg.CompileKPIs()
	s := NewStore(kpis, 3)
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 5; i++ {
		s.Apply(BucketResult{Points: map[string]Point{"sessions": {Time: t0.Add(time.Duration(i) * time.Minute), Value: nf(float64(i))}}})
	}
	pts := s.KPIs(0)[0].Points
	if len(pts) != 3 || pts[0].Value != 2 {
		t.Fatalf("history = %+v", pts)
	}
	if got := s.KPIs(2)[0].Points; len(got) != 2 || got[1].Value != 4 {
		t.Fatalf("KPIs(2) = %+v", got)
	}
	for i := 0; i < 600; i++ {
		s.Apply(BucketResult{Anomalies: []Anomaly{{ID: string(rune('a' + i%26))}}})
	}
	if n := len(s.Anomalies(0)); n != maxAnomalies {
		t.Fatalf("kept %d anomalies", n)
	}
	s.Apply(BucketResult{Incidents: []Incident{
		{ID: "INC-0001", Status: StatusResolved, Start: t0.Add(time.Hour)},
		{ID: "INC-0002", Status: StatusOpen, Start: t0},
		{ID: "INC-0003", Status: StatusResolved, Start: t0.Add(2 * time.Hour)},
	}})
	got := s.Incidents()
	if got[0].ID != "INC-0002" || got[1].ID != "INC-0003" || got[2].ID != "INC-0001" {
		t.Fatalf("incident order = %s %s %s", got[0].ID, got[1].ID, got[2].ID)
	}
}

func TestHubNeverBlocks(t *testing.T) {
	h := NewHub(nil)
	ch, cancel := h.Subscribe(1)
	h.Publish(Message{Event: "a"})
	h.Publish(Message{Event: "b"}) // buffer full: dropped, not blocked
	if h.Dropped() != 1 || (<-ch).Event != "a" {
		t.Fatal("hub did not drop the second message")
	}
	cancel()
	cancel() // idempotent
	if h.Subscribers() != 0 {
		t.Fatal("unsubscribe failed")
	}
}

func TestEngineBackpressureAndRun(t *testing.T) {
	e, err := New(DefaultConfig(), 2)
	if err != nil {
		t.Fatal(err)
	}
	ev := sim.New(sim.Config{Seed: 1}).Next()
	if err := e.Ingest(stream.Event{}); err == nil {
		t.Fatal("invalid event accepted")
	}
	e.Ingest(ev[0])
	e.Ingest(ev[1])
	if err := e.Ingest(ev[2]); !errors.Is(err, ErrBackpressure) {
		t.Fatalf("third event: %v, want ErrBackpressure", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error)
	go func() { done <- e.Run(ctx) }()
	e.Idle(time.Second)
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("Run returned %v", err)
	}
	if e.Metrics.EventsIngested.Load() != 2 || e.Metrics.Windows.Load() != 1 || e.Metrics.EventsRejected.Load() != 2 {
		t.Fatalf("metrics ingested=%d windows=%d rejected=%d", e.Metrics.EventsIngested.Load(),
			e.Metrics.Windows.Load(), e.Metrics.EventsRejected.Load())
	}
}

func TestMetricsAndLateEvents(t *testing.T) {
	p := runSim(t, sim.Config{Seed: 1, Quiet: true}, 3)
	late := sim.New(sim.Config{Seed: 1}).Next()[0] // minute 0 again: its window is closed
	p.Ingest(late)
	var buf bytes.Buffer
	p.Metrics.WritePrometheus(&buf)
	out := buf.String()
	for _, want := range []string{"kpipulse_events_ingested_total 108", "kpipulse_events_late_total 1",
		"kpipulse_windows_total 3", "# TYPE kpipulse_queue_length gauge"} {
		if !strings.Contains(out, want) {
			t.Errorf("metrics missing %q:\n%s", want, out)
		}
	}
}

func TestConfig(t *testing.T) {
	var d struct{ A, B Duration }
	if err := json.Unmarshal([]byte(`{"A":"1m30s","B":90}`), &d); err != nil || d.A.D() != 90*time.Second || d.B.D() != 90*time.Second {
		t.Fatalf("durations = %v %v (%v)", d.A, d.B, err)
	}
	if err := json.Unmarshal([]byte(`{"A":"soon"}`), &d); err == nil {
		t.Fatal("accepted bad duration")
	}
	if b, _ := json.Marshal(Duration(time.Minute)); string(b) != `"1m0s"` {
		t.Fatalf("marshal = %s", b)
	}

	bad := Config{KPIs: []KPIConfig{
		{Name: "a", Expr: "sum(x)"}, {Name: "a", Expr: "sum(y)"},
		{Name: "b", Expr: "sum(x"}, {Name: "c", Expr: "1", Direction: "sideways"}, {Name: ""},
	}}
	err := bad.Validate()
	for _, want := range []string{`duplicate kpi name "a"`, `kpi "b"`, `invalid direction "sideways"`, "kpi #5 has no name"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("Validate error %v, want it to mention %q", err, want)
		}
	}
	if err := (&Config{}).Validate(); err == nil {
		t.Error("empty config validated")
	}

	c, err := LoadConfig("../../configs/kpis.example.json")
	if err != nil {
		t.Fatal(err)
	}
	if c.Bucket.D() != time.Minute || c.AllowedLateness.D() != 10*time.Second || len(c.KPIs) != 5 || c.Detector.Threshold != 3.5 {
		t.Fatalf("example config = %+v", c)
	}
	def := DefaultConfig()
	if def.History != 1440 || def.Workers < 1 || def.MaxCardinality != 200 || def.IncidentGap != 3 || def.MinIncidentBuckets != 2 {
		t.Fatalf("defaults = %+v", def)
	}
}

func TestMaxCardinality(t *testing.T) {
	cfg := DefaultConfig()
	cfg.MaxCardinality = 5
	a, _ := NewAnalyzer(cfg)
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for m := 0; m < 3; m++ {
		w := stream.NewWindow(t0.Add(time.Duration(m)*time.Minute), time.Minute)
		for u := 0; u < 50; u++ {
			w.Add(stream.Event{Time: w.Start, Dims: map[string]string{"user": string(rune('A' + u))},
				Measures: map[string]float64{"sessions": 1}})
		}
		a.Process(w)
	}
	if n := len(a.segs["user"]); n != 5 {
		t.Fatalf("tracked %d user segments, want 5", n)
	}
}

func nf(f float64) numpkg.Float { return numpkg.Float(f) }

// BenchmarkPipeline measures end-to-end throughput on simulated traffic.
func BenchmarkPipeline(b *testing.B) {
	g := sim.New(sim.Config{Seed: 1})
	var events []stream.Event
	for g.Minute() < 600 {
		events = append(events, g.Next()...)
	}
	b.ResetTimer()
	start := time.Now()
	total := 0
	for i := 0; i < b.N; i++ {
		p, _ := NewPipeline(DefaultConfig())
		for _, e := range events {
			p.Ingest(e)
		}
		p.Flush()
		total += len(events)
	}
	b.ReportMetric(float64(total)/time.Since(start).Seconds(), "events/s")
	b.ReportMetric(math.Round(float64(b.Elapsed().Nanoseconds())/float64(total)), "ns/event")
}
