package api

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/ritzjosh08-wq/kpipulse/internal/alert"
	"github.com/ritzjosh08-wq/kpipulse/internal/config"
	"github.com/ritzjosh08-wq/kpipulse/internal/demo"
	"github.com/ritzjosh08-wq/kpipulse/internal/model"
	"github.com/ritzjosh08-wq/kpipulse/internal/store"
)

type lockedSink struct {
	mu sync.Mutex
	n  int
}

func (s *lockedSink) SubmitWait(context.Context, model.Point) error {
	s.mu.Lock()
	s.n++
	s.mu.Unlock()
	return nil
}

func TestDemoEndpoints(t *testing.T) {
	cfg := config.Default()
	cfg.Server.RateLimit = 0
	st, _, err := store.Open(store.Options{History: 100})
	if err != nil {
		t.Fatal(err)
	}
	r := demo.NewRunner(demo.RunnerOptions{Sink: &lockedSink{}, Backfill: time.Hour, Speed: 6000})
	s := New(Options{Config: cfg, Store: st, Alerts: alert.NewManager(cfg.Alerts, alert.Options{Step: time.Minute}), Demo: r})
	t.Cleanup(func() { r.Stop(); s.cancel() })
	h := s.Handler()

	var stat demo.Status
	if rec := do(h, "GET", "/api/demo", ""); rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &stat) != nil || stat.Running || len(stat.Scenarios) != 3 {
		t.Fatalf("status: %d %s", rec.Code, rec.Body)
	}
	if rec := do(h, "POST", "/api/demo/incident", `{"scenario":"payment-outage"}`); rec.Code != 409 {
		t.Fatalf("trigger while stopped: %d %s", rec.Code, rec.Body)
	}
	if rec := do(h, "POST", "/api/demo/start", ""); rec.Code != 202 {
		t.Fatalf("start: %d %s", rec.Code, rec.Body)
	}
	deadline := time.Now().Add(5 * time.Second)
	for r.Status().WarmingUp {
		if time.Now().After(deadline) {
			t.Fatal("backfill did not finish")
		}
		time.Sleep(time.Millisecond)
	}
	if rec := do(h, "POST", "/api/demo/incident", `{"scenario":"nope"}`); rec.Code != 400 {
		t.Fatalf("unknown scenario: %d %s", rec.Code, rec.Body)
	}
	var inc demo.IncidentState
	if rec := do(h, "POST", "/api/demo/incident", ""); rec.Code != 202 || json.Unmarshal(rec.Body.Bytes(), &inc) != nil || inc.Scenario != "payment-outage" {
		t.Fatalf("default trigger: %d %s", rec.Code, rec.Body)
	}
	if rec := do(h, "POST", "/api/demo/stop", ""); rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &stat) != nil || stat.Running || len(stat.Incidents) != 1 {
		t.Fatalf("stop: %d %s", rec.Code, rec.Body)
	}
	// without a runner the routes do not exist
	s2, _, _ := newTestServer(t, nil)
	if rec := do(s2.Handler(), "GET", "/api/demo", ""); rec.Code != 404 {
		t.Fatalf("no runner: %d", rec.Code)
	}
}
