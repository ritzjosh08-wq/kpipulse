package alert

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ritzjosh08-wq/kpipulse/internal/model"
	"github.com/ritzjosh08-wq/kpipulse/internal/num"
)

func mk(sev, event string, tags ...string) Alert {
	return Alert{Event: event, Tags: tags, Owner: "checkout",
		Incident: model.Incident{ID: "INC-0001", KPI: "conversion_rate", Severity: sev, Direction: "drop",
			TopCause: "device=android (94%)", Impact: num.Float(-1234), ImpactMeasure: "revenue"}}
}

func TestQuietHours(t *testing.T) {
	q := QuietHours{Start: "22:00", End: "07:00"}
	for hour, want := range map[int]bool{23: true, 3: true, 7: false, 12: false, 22: true} {
		got, err := q.Contains(time.Date(2026, 1, 1, hour, 0, 0, 0, time.UTC))
		if err != nil || got != want {
			t.Errorf("%02d:00 quiet = %v (%v), want %v", hour, got, err, want)
		}
	}
	day := QuietHours{Start: "12:00", End: "13:00", Timezone: "Europe/Berlin"}
	if in, _ := day.Contains(time.Date(2026, 1, 1, 11, 30, 0, 0, time.UTC)); !in {
		t.Error("12:30 Berlin should be quiet")
	}
	if _, err := (QuietHours{Start: "25:00", End: "07:00"}).Contains(time.Now()); err == nil {
		t.Error("invalid clock accepted")
	}
}

func TestRuleMatching(t *testing.T) {
	night := time.Date(2026, 1, 1, 23, 0, 0, 0, time.UTC)
	r := Rule{MinSeverity: "major", Tags: []string{"revenue"}, Events: []string{EventOpened},
		QuietHours: &QuietHours{Start: "22:00", End: "07:00"}}
	tests := []struct {
		name string
		a    Alert
		at   time.Time
		want bool
	}{
		{"major revenue by day", mk("major", EventOpened, "revenue"), night.Add(-10 * time.Hour), true},
		{"minor is below threshold", mk("minor", EventOpened, "revenue"), night.Add(-10 * time.Hour), false},
		{"wrong tag", mk("critical", EventOpened, "traffic"), night, false},
		{"wrong event", mk("major", EventResolved, "revenue"), night.Add(-10 * time.Hour), false},
		{"major muted at night", mk("major", EventOpened, "revenue"), night, false},
		{"critical bypasses quiet hours", mk("critical", EventOpened, "revenue"), night, true},
	}
	for _, tt := range tests {
		if got := r.Matches(tt.a, tt.at); got != tt.want {
			t.Errorf("%s: Matches = %v", tt.name, got)
		}
	}
}

func TestDispatcherRoutesAndDeduplicates(t *testing.T) {
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	pager, chat := &Fake{ID: "pager"}, &Fake{ID: "chat"}
	d, err := NewDispatcher([]Rule{
		{Name: "page", Notifier: "pager", MinSeverity: "critical"},
		{Name: "all", Notifier: "chat"},
		{Name: "all-again", Notifier: "chat"}, // same notifier: sent once
	}, []Notifier{pager, chat}, Options{Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	if n := d.Submit(mk("critical", EventOpened)); n != 2 {
		t.Fatalf("queued %d, want 2", n)
	}
	if n := d.Submit(mk("critical", EventOpened)); n != 0 {
		t.Fatalf("duplicate queued %d", n)
	}
	d.Submit(mk("major", EventResolved))
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // Run drains the queue and returns
	d.Run(ctx)
	if len(pager.Alerts()) != 1 || len(chat.Alerts()) != 2 {
		t.Fatalf("pager=%d chat=%d", len(pager.Alerts()), len(chat.Alerts()))
	}
	if d.Stats.Suppressed.Load() != 1 || d.Stats.Sent.Load() != 3 {
		t.Fatalf("stats sent=%d suppressed=%d", d.Stats.Sent.Load(), d.Stats.Suppressed.Load())
	}
	now = now.Add(31 * time.Minute) // past the dedup TTL
	if n := d.Submit(mk("critical", EventOpened)); n != 2 {
		t.Fatalf("after TTL queued %d", n)
	}
}

func TestDispatcherValidation(t *testing.T) {
	_, err := NewDispatcher([]Rule{
		{Name: "a", Notifier: "missing"},
		{Name: "b", Notifier: "x", QuietHours: &QuietHours{Start: "nope", End: "07:00"}},
	}, []Notifier{&Fake{ID: "x"}}, Options{})
	if err == nil || !strings.Contains(err.Error(), "unknown notifier") || !strings.Contains(err.Error(), "invalid clock") {
		t.Fatalf("err = %v", err)
	}
}

func TestDispatcherCountsFailuresAndDrops(t *testing.T) {
	bad := &Fake{ID: "bad", Fail: errors.New("boom")}
	d, _ := NewDispatcher([]Rule{{Name: "r", Notifier: "bad"}}, []Notifier{bad}, Options{QueueSize: 1})
	d.Submit(mk("major", EventOpened))
	d.Submit(mk("critical", EventOpened)) // different key, but the queue is full
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	d.Run(ctx)
	if d.Stats.Failed.Load() != 1 || d.Stats.Dropped.Load() != 1 {
		t.Fatalf("failed=%d dropped=%d", d.Stats.Failed.Load(), d.Stats.Dropped.Load())
	}
}

func TestWebhookRetriesWithBackoff(t *testing.T) {
	var calls atomic.Int32
	var got map[string]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) < 3 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_ = json.NewDecoder(r.Body).Decode(&got)
	}))
	defer srv.Close()
	wh := &Webhook{ID: "slack", URL: srv.URL, Format: "slack", BaseDelay: time.Millisecond}
	if err := wh.Notify(context.Background(), mk("critical", EventOpened)); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 3 {
		t.Fatalf("calls = %d, want 3", calls.Load())
	}
	for _, want := range []string{"CRITICAL", "INC-0001", "device=android", "-1234 revenue", "checkout"} {
		if !strings.Contains(got["text"], want) {
			t.Errorf("slack text missing %q: %s", want, got["text"])
		}
	}
}

func TestWebhookDoesNotRetryClientErrors(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer srv.Close()
	wh := &Webhook{ID: "hook", URL: srv.URL, BaseDelay: time.Millisecond}
	if err := wh.Notify(context.Background(), mk("major", EventOpened)); err == nil || calls.Load() != 1 {
		t.Fatalf("err=%v calls=%d", err, calls.Load())
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	down := &Webhook{ID: "down", URL: "http://127.0.0.1:1", BaseDelay: time.Hour}
	if err := down.Notify(ctx, mk("major", EventOpened)); err == nil {
		t.Fatal("cancelled notify succeeded")
	}
}
