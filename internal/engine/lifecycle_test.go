package engine

import (
	"bytes"
	"context"
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/ritzjosh08-wq/kpipulse/internal/alert"
	"github.com/ritzjosh08-wq/kpipulse/internal/model"
	"github.com/ritzjosh08-wq/kpipulse/internal/num"
	"github.com/ritzjosh08-wq/kpipulse/internal/rootcause"
	"github.com/ritzjosh08-wq/kpipulse/internal/store"
)

func cause(dim, val string) []rootcause.Cause {
	return []rootcause.Cause{{Dimension: dim, ExplanatoryPower: 0.9,
		Contributors: []rootcause.Contributor{{Value: val, ExplanatoryPower: 0.9}}}}
}

func an(kpi string, at time.Time, sev string, c []rootcause.Cause) Anomaly {
	return Anomaly{KPI: kpi, Time: at, Score: num.Float(-8), Severity: sev, Direction: "drop", Votes: 3,
		Confidence: 0.8, Causes: c}
}

func TestIncidentEventsAndTimeline(t *testing.T) {
	tr := NewIncidentTracker(2, 2)
	at := func(i int) time.Time { return base.Add(time.Duration(i) * time.Minute) }
	kinds := func(evs []IncidentEvent) string {
		var k []string
		for _, e := range evs {
			k = append(k, e.Kind)
		}
		return strings.Join(k, ",")
	}
	_, ev := tr.Observe(at(1), []Anomaly{an("orders", at(0), "minor", cause("device", "android"))})
	if len(ev) != 0 {
		t.Fatalf("alerted before confirmation: %v", kinds(ev))
	}
	_, ev = tr.Observe(at(2), []Anomaly{an("orders", at(1), "minor", cause("device", "android"))})
	if kinds(ev) != EventOpened {
		t.Fatalf("events = %q, want opened", kinds(ev))
	}
	_, ev = tr.Observe(at(3), []Anomaly{an("orders", at(2), "critical", cause("device", "android"))})
	if kinds(ev) != EventEscalated {
		t.Fatalf("events = %q, want escalated", kinds(ev))
	}
	tr.Observe(at(4), nil)
	changed, ev := tr.Observe(at(5), nil)
	if kinds(ev) != EventResolved || changed[0].Status != StatusResolved {
		t.Fatalf("events = %q status = %s", kinds(ev), changed[0].Status)
	}
	var tl []string
	for _, e := range changed[0].Timeline {
		tl = append(tl, e.Kind)
	}
	if got := strings.Join(tl, ","); got != "opened,cause,escalated,resolved" {
		t.Fatalf("timeline = %s", got)
	}
	if changed[0].Confidence != 0.8 || changed[0].CauseKey != "device=android" {
		t.Fatalf("incident = %+v", changed[0])
	}
}

func TestCorrelationGroups(t *testing.T) {
	tr := NewIncidentTracker(3, 2)
	t1 := base.Add(time.Minute)
	paid := cause("channel", "paid")
	ch, _ := tr.Observe(t1, []Anomaly{
		an("sessions", base, "major", paid),
		an("conversion_rate", base, "major", paid),
		an("avg_order_value", base, "minor", cause("device", "ios")),
	})
	groups := map[string]string{}
	for _, inc := range ch {
		groups[inc.KPI] = inc.GroupID
	}
	if groups["sessions"] != groups["conversion_rate"] || groups["avg_order_value"] == groups["sessions"] {
		t.Fatalf("groups = %v", groups)
	}
	var grouped bool
	for _, inc := range ch {
		for _, e := range inc.Timeline {
			grouped = grouped || (e.Kind == "grouped" && strings.Contains(e.Message, "channel=paid"))
		}
	}
	if !grouped {
		t.Fatal("no grouped timeline entry")
	}
}

func TestAcknowledgeFeedbackAndCalibration(t *testing.T) {
	p, err := NewPipeline(DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	for m := 0; m < 30; m++ {
		p.process(gridWindow(m, nil))
	}
	for m := 30; m < 33; m++ {
		p.process(gridWindow(m, func(d, _ string) bool { return d == "android" }))
	}
	active := p.Store.Incidents("active")
	if len(active) == 0 {
		t.Fatal("no active incidents")
	}
	id := active[0].ID
	inc, err := p.Acknowledge(id, "dana", "looking into the android release", base)
	if err != nil || inc.Status != StatusAcknowledged || inc.AckedBy != "dana" || len(inc.Notes) != 1 {
		t.Fatalf("ack = %+v, %v", inc, err)
	}
	if _, err := p.Feedback(id, "maybe", "dana", base); !errors.Is(err, model.ErrInvalidLabel) {
		t.Fatalf("invalid label err = %v", err)
	}
	inc, err = p.Feedback(id, model.LabelFalsePositive, "dana", base)
	if err != nil || inc.Status != StatusDismissed || inc.Label != model.LabelFalsePositive {
		t.Fatalf("feedback = %+v, %v", inc, err)
	}
	if got, _ := p.Store.Incident(id); got.Status != StatusDismissed {
		t.Fatal("store not updated")
	}
	cal := p.Calibration()
	if len(cal) != 1 || cal[0].KPI != inc.KPI || math.Abs(cal[0].Multiplier-1.1) > 1e-9 {
		t.Fatalf("calibration = %+v", cal)
	}
	if _, err := p.AddNote("INC-9999", "x", "y", base); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown incident err = %v", err)
	}
	// The next anomalous bucket for that KPI opens a fresh incident.
	p.process(gridWindow(33, func(d, _ string) bool { return d == "android" }))
	if again := p.Store.Incidents("active"); len(again) == 0 || again[0].ID == id {
		t.Fatalf("dismissed incident kept tracking: %+v", again)
	}
}

func TestHubReplay(t *testing.T) {
	h := NewHub(nil, 3)
	for _, e := range []string{"a", "b", "c", "d", "e"} {
		h.Publish(e, nil)
	}
	msgs, complete := h.Since(3)
	if !complete || len(msgs) != 2 || msgs[0].Event != "d" || msgs[1].ID != 5 {
		t.Fatalf("Since(3) = %+v complete=%v", msgs, complete)
	}
	if msgs, complete := h.Since(1); complete || len(msgs) != 3 {
		t.Fatalf("Since(1) = %d msgs, complete=%v; want 3, false", len(msgs), complete)
	}
	if msgs, complete := h.Since(5); !complete || len(msgs) != 0 {
		t.Fatal("up-to-date client got messages")
	}
	if _, complete := h.Since(99); complete {
		t.Fatal("future ID reported complete")
	}
	if h.LastID() != 5 {
		t.Fatalf("LastID = %d", h.LastID())
	}
}

func TestHistogram(t *testing.T) {
	h := NewHistogram(0.001, 0.01, 0.1)
	if !math.IsNaN(h.Quantile(0.5)) {
		t.Fatal("empty quantile")
	}
	for _, d := range []time.Duration{500 * time.Microsecond, 2 * time.Millisecond, 3 * time.Millisecond, 50 * time.Millisecond, time.Second} {
		h.Observe(d)
	}
	if h.Quantile(0.5) != 0.01 || h.Quantile(0.8) != 0.1 || !math.IsInf(h.Quantile(1), 1) || h.Count() != 5 {
		t.Fatalf("quantiles p50=%v p80=%v p100=%v", h.Quantile(0.5), h.Quantile(0.8), h.Quantile(1))
	}
	var buf bytes.Buffer
	m := NewMetrics()
	m.BucketLatency.Observe(time.Millisecond)
	if err := m.WritePrometheus(&buf); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"# TYPE kpipulse_bucket_analysis_seconds histogram",
		`kpipulse_bucket_analysis_seconds_bucket{le="+Inf"} 1`, "kpipulse_bucket_analysis_seconds_count 1"} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("missing %q", want)
		}
	}
}

func TestRestartResumesFromStore(t *testing.T) {
	dir := t.TempDir()
	run := func(from, to int) (*Pipeline, *store.Store) {
		st, err := store.Open(store.Options{Dir: dir})
		if err != nil {
			t.Fatal(err)
		}
		p, err := NewPipelineWith(DefaultConfig(), Options{Store: st})
		if err != nil {
			t.Fatal(err)
		}
		for m := from; m < to; m++ {
			fail := func(d, _ string) bool { return m >= 30 && d == "android" }
			p.process(gridWindow(m, fail))
		}
		return p, st
	}
	p, st := run(0, 32)
	act := p.Store.Incidents("active")
	if len(act) == 0 {
		t.Fatal("no incidents before restart")
	}
	if _, err := p.Feedback(act[0].ID, model.LabelTruePositive, "ci", base); err != nil {
		t.Fatal(err)
	}
	_, lastSeq := p.Store.MaxSeq()
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	p2, st2 := run(40, 41) // a new process: same data dir
	defer st2.Close()
	if got := p2.Calibration(); len(got) != 1 || got[0].TruePositives != 1 {
		t.Fatalf("calibration after restart = %+v", got)
	}
	if k, _ := p2.Store.KPI("orders", 0, time.Time{}, time.Time{}); len(k.Points) != 33 {
		t.Fatalf("points after restart = %d", len(k.Points))
	}
	p2.process(gridWindow(41, func(d, _ string) bool { return d == "web" }))
	p2.process(gridWindow(42, func(d, _ string) bool { return d == "web" }))
	for _, inc := range p2.Store.Incidents("") {
		if inc.Start.After(base.Add(40*time.Minute)) && inc.ID <= act[0].ID && inc.ID != act[0].ID {
			t.Fatalf("incident ID %s reused after restart (last before restart %d)", inc.ID, lastSeq)
		}
	}
}

func TestPipelineSendsAlerts(t *testing.T) {
	fake := &alert.Fake{ID: "chat"}
	d, err := alert.NewDispatcher([]alert.Rule{{Name: "revenue", Notifier: "chat", Tags: []string{"revenue"}}},
		[]alert.Notifier{fake}, alert.Options{})
	if err != nil {
		t.Fatal(err)
	}
	p, _ := NewPipelineWith(DefaultConfig(), Options{Alerts: d, BaseURL: "http://pulse.test"})
	for m := 0; m < 30; m++ {
		p.process(gridWindow(m, nil))
	}
	for m := 30; m < 35; m++ {
		p.process(gridWindow(m, func(dev, _ string) bool { return dev == "android" }))
	}
	for m := 35; m < 45; m++ {
		p.process(gridWindow(m, nil))
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	d.Run(ctx)
	got := map[string]bool{}
	for _, a := range fake.Alerts() {
		got[a.Event+":"+a.Incident.KPI] = true
		if a.Owner == "" || !strings.HasPrefix(a.URL, "http://pulse.test/#/incidents/INC-") {
			t.Fatalf("alert = %+v", a)
		}
	}
	if !got["opened:conversion_rate"] || !got["resolved:conversion_rate"] || got["opened:sessions"] {
		t.Fatalf("alerts = %v", got)
	}
}

func TestEngineCommands(t *testing.T) {
	e, _ := New(DefaultConfig(), 16)
	if _, err := e.Acknowledge(context.Background(), "INC-0001", "x", ""); !errors.Is(err, ErrNotRunning) {
		t.Fatalf("ack before Run: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error)
	go func() { done <- e.Run(ctx) }()
	for !e.Ready() {
		time.Sleep(time.Millisecond)
	}
	if _, err := e.Feedback(ctx, "INC-0404", model.LabelTruePositive, "x"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("feedback unknown: %v", err)
	}
	cfg := DefaultConfig()
	cfg.KPIs = cfg.KPIs[:2]
	if err := e.Reconfigure(ctx, cfg); err != nil || len(e.Store.KPIs(0, time.Time{}, time.Time{})) != 2 {
		t.Fatalf("reconfigure: %v", err)
	}
	if len(e.Config().KPIs) != 2 {
		t.Fatal("Config() not updated")
	}
	cancel()
	<-done
	if e.Ready() {
		t.Fatal("still ready after Run returned")
	}
}

func TestBreakdown(t *testing.T) {
	p, _ := NewPipeline(DefaultConfig())
	if _, err := p.Breakdown("orders", "device"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("breakdown before data: %v", err)
	}
	for m := 0; m < 30; m++ {
		p.process(gridWindow(m, nil))
	}
	p.process(gridWindow(30, func(d, _ string) bool { return d == "android" }))
	b, err := p.Breakdown("conversion_rate", "device")
	if err != nil {
		t.Fatal(err)
	}
	if len(b.Segments) != 3 || b.Segments[0].Value != "android" || float64(b.Segments[0].Delta) > -0.99 {
		t.Fatalf("breakdown = %+v", b.Segments)
	}
	if strings.Join(b.Dimensions, ",") != "device,region" || math.Abs(b.Segments[0].Share-1.0/3) > 1e-9 {
		t.Fatalf("dimensions = %v share = %v", b.Dimensions, b.Segments[0].Share)
	}
	if d, _ := p.Breakdown("orders", ""); d.Dimension != "device" {
		t.Fatalf("default dimension = %q", d.Dimension)
	}
	for _, bad := range [][2]string{{"nope", "device"}, {"orders", "planet"}} {
		if _, err := p.Breakdown(bad[0], bad[1]); !errors.Is(err, ErrNotFound) {
			t.Fatalf("Breakdown(%v) err = %v", bad, err)
		}
	}
}
