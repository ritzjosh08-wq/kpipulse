package alert

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ritzjosh08-wq/kpipulse/internal/config"
	"github.com/ritzjosh08-wq/kpipulse/internal/model"
)

var t0 = time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)

func at(min int) time.Time { return t0.Add(time.Duration(min) * time.Minute) }

func anomaly(metric string, sev model.Severity, score float64) *model.Anomaly {
	return &model.Anomaly{Metric: metric, Value: 1, Expected: 2, Score: score, Detector: "ewma+seasonal", Severity: sev}
}

func report(metric, top string) *model.RootCauseReport {
	r := &model.RootCauseReport{Metric: metric, Summary: metric + " dropped"}
	if top != "" {
		name, value, _ := strings.Cut(top, "=")
		r.TopPath = []model.Dimension{{Name: name, Value: value}}
	}
	return r
}

type recorder struct {
	mu      sync.Mutex
	notes   []Notification
	changes []string
}

func (r *recorder) note(n Notification) { r.mu.Lock(); r.notes = append(r.notes, n); r.mu.Unlock() }
func (r *recorder) change(kind string, in model.Incident) {
	r.mu.Lock()
	r.changes = append(r.changes, kind+":"+in.ID)
	r.mu.Unlock()
}

func newManager(rules []config.AlertRule, now *time.Time) (*Manager, *recorder) {
	rec := &recorder{}
	cfg := config.AlertConfig{Rules: rules, ResolveAfter: 3}
	m := NewManager(cfg, Options{Step: time.Minute, Notify: rec.note, OnChange: rec.change, Now: func() time.Time { return *now }})
	return m, rec
}

func rule(name, metric string, sev model.Severity, forN int, cooldown time.Duration) config.AlertRule {
	return config.AlertRule{Name: name, Metric: metric, MinSeverity: sev, For: forN, Cooldown: model.Duration(cooldown)}
}

// step is one bucket observation in a scripted scenario.
type step struct {
	min    int
	metric string
	sev    model.Severity // 0 = normal bucket
	top    string
}

func play(m *Manager, now *time.Time, steps []step) {
	for _, s := range steps {
		*now = at(s.min)
		var a *model.Anomaly
		var rc *model.RootCauseReport
		if s.sev != 0 {
			a = anomaly(s.metric, s.sev, -6)
			rc = report(s.metric, s.top)
		}
		m.Observe(s.metric, at(s.min), a, rc)
	}
}

func TestIncidentsAndNotifications(t *testing.T) {
	W, C := model.SeverityWarning, model.SeverityCritical
	tests := []struct {
		name      string
		rules     []config.AlertRule
		steps     []step
		incidents int
		notes     []string // kind of each notification, in order
		state     model.IncidentState
	}{
		{
			name:      "for=2 needs two consecutive buckets",
			rules:     []config.AlertRule{rule("r", "*", W, 2, time.Hour)},
			steps:     []step{{0, "revenue", W, "region=eu"}, {1, "revenue", 0, ""}, {2, "revenue", W, "region=eu"}, {3, "revenue", W, "region=eu"}},
			incidents: 1, notes: []string{KindOpened}, state: model.StateOpen,
		},
		{
			name:      "min severity filters",
			rules:     []config.AlertRule{rule("r", "*", C, 1, time.Hour)},
			steps:     []step{{0, "revenue", W, ""}, {1, "revenue", W, ""}},
			incidents: 1, notes: nil, state: model.StateOpen,
		},
		{
			name:      "glob limits metrics",
			rules:     []config.AlertRule{rule("r", "rev*", W, 1, time.Hour)},
			steps:     []step{{0, "orders", W, ""}, {1, "orders", W, ""}},
			incidents: 1, notes: nil, state: model.StateOpen,
		},
		{
			name:      "overlapping metrics share one incident; cooldown dedups",
			rules:     []config.AlertRule{rule("r", "*", W, 1, time.Hour)},
			steps:     []step{{0, "revenue", W, "region=eu"}, {0, "checkout_errors", W, "region=eu"}, {1, "revenue", W, "region=eu"}, {2, "orders", W, "region=eu"}},
			incidents: 1, notes: []string{KindOpened}, state: model.StateOpen,
		},
		{
			name:      "escalation bypasses cooldown",
			rules:     []config.AlertRule{rule("r", "*", W, 1, time.Hour)},
			steps:     []step{{0, "revenue", W, ""}, {1, "revenue", C, ""}, {2, "revenue", C, ""}},
			incidents: 1, notes: []string{KindOpened, KindEscalated}, state: model.StateOpen,
		},
		{
			name:      "quiet buckets resolve and a later anomaly opens a new incident",
			rules:     []config.AlertRule{rule("r", "*", W, 1, 0)},
			steps:     []step{{0, "revenue", W, ""}, {1, "revenue", 0, ""}, {2, "revenue", 0, ""}, {3, "revenue", 0, ""}, {20, "revenue", W, ""}},
			incidents: 2, notes: []string{KindOpened, KindResolved, KindOpened}, state: model.StateOpen,
		},
		{
			name:      "same fingerprint in a new incident is deduped within cooldown",
			rules:     []config.AlertRule{rule("r", "*", W, 1, time.Hour)},
			steps:     []step{{0, "revenue", W, "region=eu"}, {1, "revenue", 0, ""}, {2, "revenue", 0, ""}, {3, "revenue", 0, ""}, {20, "revenue", W, "region=eu"}},
			incidents: 2, notes: []string{KindOpened, KindResolved}, state: model.StateOpen,
		},
		{
			name:      "two rules notify independently",
			rules:     []config.AlertRule{rule("a", "*", W, 1, time.Hour), rule("b", "revenue", C, 1, time.Hour)},
			steps:     []step{{0, "revenue", C, ""}},
			incidents: 1, notes: []string{KindOpened, KindOpened}, state: model.StateOpen,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			now := t0
			m, rec := newManager(tt.rules, &now)
			play(m, &now, tt.steps)
			all := m.List("", 0)
			if len(all) != tt.incidents {
				t.Fatalf("%d incidents, want %d", len(all), tt.incidents)
			}
			var kinds []string
			for _, n := range rec.notes {
				kinds = append(kinds, n.Kind)
			}
			if strings.Join(kinds, ",") != strings.Join(tt.notes, ",") {
				t.Fatalf("notifications %v, want %v", kinds, tt.notes)
			}
			if all[0].State != tt.state {
				t.Fatalf("newest incident state %s", all[0].State)
			}
		})
	}
}

func TestIncidentContents(t *testing.T) {
	now := t0
	m, rec := newManager([]config.AlertRule{rule("r", "*", model.SeverityInfo, 1, time.Hour)}, &now)
	play(m, &now, []step{
		{0, "revenue", model.SeverityWarning, "region=eu"},
		{0, "checkout_errors", model.SeverityCritical, "region=eu"},
		{1, "revenue", model.SeverityWarning, "region=eu"},
	})
	in, ok := m.Get("INC-0001")
	if !ok {
		t.Fatal("not found")
	}
	if len(in.Metrics) != 2 || len(in.Anomalies) != 3 || in.Severity != model.SeverityCritical || !in.End.Equal(at(1)) {
		t.Fatalf("incident %+v", in)
	}
	if in.RootCause == nil || in.RootCause.Metric != "revenue" {
		t.Fatalf("root cause should stay with the first metric: %+v", in.RootCause)
	}
	if in.Fingerprint != "revenue|seasonal|region=eu" {
		t.Fatalf("fingerprint %q", in.Fingerprint)
	}
	if in.Anomalies[0].IncidentID != "INC-0001" || in.Anomalies[0].ID == "" {
		t.Fatalf("anomaly ids %+v", in.Anomalies[0])
	}
	if !strings.Contains(rec.notes[0].Text, "[WARNING] INC-0001 opened: revenue") || !strings.Contains(rec.notes[0].Text, "revenue dropped") {
		t.Fatalf("text %q", rec.notes[0].Text)
	}
	if got := strings.Join(rec.changes, " "); got != "opened:INC-0001 escalated:INC-0001 updated:INC-0001" {
		t.Fatalf("changes %q", got)
	}
	// mutate the copy: the manager must not change
	in.Metrics[0] = "x"
	if again, _ := m.Get("INC-0001"); again.Metrics[0] != "revenue" {
		t.Fatal("Get returned shared memory")
	}
}

func TestAckResolveListRestorePrune(t *testing.T) {
	now := t0
	m, rec := newManager([]config.AlertRule{rule("r", "*", model.SeverityInfo, 1, 0)}, &now)
	play(m, &now, []step{{0, "revenue", model.SeverityWarning, ""}})
	if _, err := m.Ack("INC-9999", "x", ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ack unknown: %v", err)
	}
	in, err := m.Ack("INC-0001", "", "on it")
	if err != nil || in.State != model.StateAcknowledged || in.AckedBy != "anonymous" {
		t.Fatalf("ack: %+v %v", in, err)
	}
	if !strings.Contains(in.Timeline[len(in.Timeline)-1].Message, "on it") {
		t.Fatal("note missing")
	}
	in, _ = m.Resolve("INC-0001", "alice")
	if in.State != model.StateResolved || rec.notes[len(rec.notes)-1].Kind != KindResolved {
		t.Fatalf("resolve: %+v", in.State)
	}
	if _, err := m.Ack("INC-0001", "x", ""); !errors.Is(err, ErrResolved) {
		t.Fatalf("ack resolved: %v", err)
	}
	if _, err := m.Resolve("INC-9", "x"); !errors.Is(err, ErrNotFound) {
		t.Fatal("resolve unknown")
	}
	play(m, &now, []step{{10, "orders", model.SeverityWarning, ""}})
	if l := m.List("active", 0); len(l) != 1 || l[0].ID != "INC-0002" {
		t.Fatalf("active %+v", l)
	}
	if l := m.List("", 1); len(l) != 1 || l[0].ID != "INC-0002" {
		t.Fatal("active first, limit")
	}
	if l := m.List("resolved", 0); len(l) != 1 {
		t.Fatal("filter")
	}
	// restore into a new manager: IDs continue after the highest
	m2, _ := newManager(nil, &now)
	m2.Restore(m.List("", 0))
	play(m2, &now, []step{{100, "sessions", model.SeverityWarning, ""}})
	if _, ok := m2.Get("INC-0003"); !ok {
		t.Fatalf("sequence not continued: %+v", m2.List("", 0))
	}
	if n := m2.Prune(at(50)); n != 1 {
		t.Fatalf("pruned %d", n)
	}
	if _, ok := m2.Get("INC-0001"); ok {
		t.Fatal("old resolved incident survived prune")
	}
}

func TestWebhookSink(t *testing.T) {
	tests := []struct {
		name     string
		statuses []int
		retries  int
		wantErr  string
		calls    int32
	}{
		{"ok", []int{200}, 3, "", 1},
		{"retry then ok", []int{500, 503, 204}, 3, "", 3},
		{"429 retried", []int{429, 200}, 3, "", 2},
		{"permanent 400", []int{400}, 3, "400", 1},
		{"gives up", []int{500, 500, 500}, 2, "giving up after 3 attempts", 3},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var calls atomic.Int32
			var body []byte
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				i := calls.Add(1) - 1
				if r.Header.Get("Content-Type") != "application/json" {
					t.Error("content type")
				}
				body, _ = readAll(r)
				w.WriteHeader(tt.statuses[min(int(i), len(tt.statuses)-1)])
			}))
			defer srv.Close()
			var slept []time.Duration
			s := &WebhookSink{URL: srv.URL, MaxRetries: tt.retries, BaseDelay: 100 * time.Millisecond, MaxDelay: time.Second,
				sleep: func(_ context.Context, d time.Duration) error { slept = append(slept, d); return nil }}
			err := s.Send(context.Background(), Notification{Kind: KindOpened, Incident: model.Incident{ID: "INC-1"}})
			if tt.wantErr == "" && err != nil || tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)) {
				t.Fatalf("err = %v", err)
			}
			if calls.Load() != tt.calls {
				t.Fatalf("calls = %d", calls.Load())
			}
			for i, d := range slept { // full jitter: within [0, base·2^i]
				if d < 0 || d > 100*time.Millisecond<<i {
					t.Fatalf("backoff %d = %v", i, d)
				}
			}
			var n Notification
			if json.Unmarshal(body, &n) != nil || n.Incident.ID != "INC-1" {
				t.Fatalf("body %s", body)
			}
		})
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	s := &WebhookSink{URL: "http://127.0.0.1:1", MaxRetries: 5}
	if err := s.Send(ctx, Notification{}); err == nil {
		t.Fatal("cancelled context should fail")
	}
	if s.Name() != "webhook" {
		t.Fatal("default name")
	}
}

func readAll(r *http.Request) ([]byte, error) {
	var b bytes.Buffer
	_, err := b.ReadFrom(r.Body)
	return b.Bytes(), err
}

type slowSink struct {
	release chan struct{}
	got     atomic.Int32
}

func (s *slowSink) Name() string { return "slow" }
func (s *slowSink) Send(ctx context.Context, n Notification) error {
	select {
	case <-s.release:
	case <-ctx.Done():
		return ctx.Err()
	}
	s.got.Add(1)
	return nil
}

func TestDispatcherNeverBlocks(t *testing.T) {
	slow := &slowSink{release: make(chan struct{})}
	var fast atomic.Int32
	var logs bytes.Buffer
	const queue = 64
	d := NewDispatcher([]Sink{slow, FuncSink{"feed", func(Notification) { fast.Add(1) }}, LogSink{slog.New(slog.NewJSONHandler(&logs, nil))}}, queue, nil)
	n := Notification{Kind: KindOpened, Incident: model.Incident{ID: "INC-1"}, Text: "hello"}
	waitFast := func(want int32) {
		deadline := time.Now().Add(2 * time.Second)
		for fast.Load() < want && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
		if fast.Load() != want {
			t.Fatalf("fast sink got %d, want %d", fast.Load(), want)
		}
	}
	start := time.Now()
	for i := 0; i < 40; i++ { // fits every queue
		d.Send(n)
	}
	waitFast(40)
	for i := 0; i < 30; i++ { // the blocked sink now overflows: 1 in flight + 64 queued < 70
		d.Send(n)
	}
	if time.Since(start) > 500*time.Millisecond {
		t.Fatal("Send blocked on a slow sink")
	}
	waitFast(70)
	// The blocked sink holds 1 in flight (once its worker has dequeued) plus
	// queue: at least 70-queue-1 of its notifications are dropped. The
	// fast sink dropped none (it got all 70).
	if got := d.Stats.Dropped.Load(); got < 70-queue-1 {
		t.Fatalf("dropped %d, want at least %d", got, 70-queue-1)
	}
	close(slow.release)
	if err := d.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	if slow.got.Load() < queue || !strings.Contains(logs.String(), `"incident":"INC-1"`) {
		t.Fatalf("slow got %d; logs %.100s", slow.got.Load(), logs.String())
	}
	d.Send(Notification{}) // after close: ignored, no panic
}

func TestDispatcherCloseTimeout(t *testing.T) {
	slow := &slowSink{release: make(chan struct{})}
	d := NewDispatcher([]Sink{slow}, 4, nil)
	d.Send(Notification{})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := d.Close(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("close: %v", err)
	}
}

func sized(rc *model.RootCauseReport, delta, expected float64) *model.RootCauseReport {
	rc.Delta, rc.Expected, rc.Actual = delta, expected, expected+delta
	return rc
}

func TestHeadlineRootCause(t *testing.T) {
	bare := func(metric string) *model.RootCauseReport { return &model.RootCauseReport{Metric: metric} }
	tests := []struct {
		name    string
		reports []*model.RootCauseReport // metrics in order of arrival
		want    string                   // headline metric/top segment
	}{
		{"first wins when equal", []*model.RootCauseReport{bare("errors"), bare("revenue")}, "errors"},
		{"breakdown beats none", []*model.RootCauseReport{bare("errors"), report("revenue", "region=eu")}, "revenue/region=eu"},
		{"no downgrade", []*model.RootCauseReport{report("revenue", "region=eu"), bare("errors")}, "revenue/region=eu"},
		{"same metric no downgrade", []*model.RootCauseReport{report("revenue", "region=eu"), bare("revenue")}, "revenue/region=eu"},
		{"bigger change wins a tie", []*model.RootCauseReport{sized(report("orders", "region=eu"), -6, 100), sized(report("revenue", "region=eu"), -17, 100)}, "revenue/region=eu"},
		{"smaller change does not replace", []*model.RootCauseReport{sized(report("revenue", "region=eu"), -17, 100), sized(report("revenue", "region=us"), -5, 100)}, "revenue/region=eu"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			now := at(0)
			m, _ := newManager(nil, &now)
			var in *model.Incident
			for i, rc := range tt.reports {
				in = m.Observe(rc.Metric, at(i), anomaly(rc.Metric, model.SeverityWarning, -5), rc)
			}
			got := in.RootCause.Metric
			if top := in.RootCause.TopSegment(); top != "" {
				got += "/" + top
			}
			if got != tt.want {
				t.Fatalf("headline %q, want %q", got, tt.want)
			}
		})
	}
}

func TestResolveStampWithSkewedMetrics(t *testing.T) {
	now := at(0)
	m, _ := newManager(nil, &now)
	m.Observe("a", at(0), anomaly("a", model.SeverityWarning, -5), nil)
	m.Observe("b", at(0), anomaly("b", model.SeverityWarning, -5), nil)
	for i := 1; i <= 60; i++ { // metric a runs far ahead of b (another shard)
		m.Observe("a", at(i), nil, nil)
	}
	for i := 1; i <= 5; i++ {
		m.Observe("b", at(i), nil, nil)
	}
	in, _ := m.Get("INC-0001")
	last := in.Timeline[len(in.Timeline)-1]
	want := at(m.cfg.ResolveAfter) // quiet since the anomaly at minute 0
	if in.State != model.StateResolved || !last.TS.Equal(want) {
		t.Fatalf("state %s, resolved at %v, want %v", in.State, last.TS, want)
	}
}

func TestMaxIncidents(t *testing.T) {
	tests := []struct {
		name     string
		max      int
		resolve  int // incidents resolved before the last one opens
		opened   int
		wantKept int
		wantGone string
	}{
		{"unlimited", 0, 5, 5, 5, ""},
		{"drops oldest resolved", 3, 4, 5, 3, "INC-0001"},
		{"never drops active", 2, 0, 4, 4, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			now := at(0)
			m := NewManager(config.AlertConfig{ResolveAfter: 3}, Options{Step: time.Minute, MaxIncidents: tt.max, Now: func() time.Time { return now }})
			for i := 0; i < tt.opened; i++ {
				m.Observe("revenue", at(i*20), anomaly("revenue", model.SeverityWarning, -5), nil)
				if i < tt.resolve {
					id := fmt.Sprintf("INC-%04d", i+1)
					if _, err := m.Resolve(id, "test"); err != nil {
						t.Fatal(err)
					}
				}
			}
			got := m.List("", 0)
			if len(got) != tt.wantKept {
				t.Fatalf("kept %d incidents, want %d", len(got), tt.wantKept)
			}
			if _, ok := m.Get(tt.wantGone); tt.wantGone != "" && ok {
				t.Errorf("%s should have been dropped", tt.wantGone)
			}
		})
	}
}
