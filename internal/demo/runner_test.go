package demo

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/ritzjosh08-wq/kpipulse/internal/model"
)

type sink struct {
	mu  sync.Mutex
	pts []model.Point
}

func (s *sink) SubmitWait(_ context.Context, p model.Point) error {
	s.mu.Lock()
	s.pts = append(s.pts, p)
	s.mu.Unlock()
	return nil
}

func (s *sink) since(t time.Time) []model.Point {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []model.Point
	for _, p := range s.pts {
		if !p.TS.Before(t) {
			out = append(out, p)
		}
	}
	return out
}

// stepper lets the test release the live loop one minute at a time.
type stepper struct{ ch chan struct{} }

func (s stepper) sleep(time.Duration) bool { _, ok := <-s.ch; return ok }

func TestRunner(t *testing.T) {
	wall := time.Date(2026, 3, 2, 12, 0, 30, 0, time.UTC)
	sk := &sink{}
	st := stepper{make(chan struct{})}
	var mu sync.Mutex
	changes := 0
	r := NewRunner(RunnerOptions{Sink: sk, Backfill: 2 * time.Hour, Incident: 10 * time.Minute, Now: func() time.Time { return wall },
		OnChange: func(Status) { mu.Lock(); changes++; mu.Unlock() }})
	r.o.sleep = st.sleep
	if _, err := r.Trigger("payment-outage"); err != ErrNotRunning {
		t.Fatalf("trigger while stopped: %v", err)
	}
	r.Start()
	r.Start() // no-op
	per := len(Segments) * len(Metrics)
	// the backfill (120 minutes) plus the first live minute arrive before the first sleep
	waitFor(t, func() bool { return len(sk.since(time.Time{})) == 121*per })
	s := r.Status()
	if !s.Running || s.WarmingUp || s.SimTime == nil || !s.SimTime.Equal(wall.Truncate(time.Minute)) || len(s.Scenarios) != 3 {
		t.Fatalf("status after backfill: %+v", s)
	}
	if _, err := r.Trigger("nope"); err == nil {
		t.Fatal("unknown scenario accepted")
	}
	inc, err := r.Trigger("payment-outage")
	if err != nil || !inc.From.Equal(wall.Truncate(time.Minute).Add(time.Minute)) {
		t.Fatalf("trigger: %+v %v", inc, err)
	}
	for i := 0; i < 5; i++ {
		st.ch <- struct{}{}
	}
	waitFor(t, func() bool { return len(sk.since(inc.From)) >= 5*per })
	late := sk.since(inc.From.Add(3 * time.Minute))
	normal := sk.since(time.Time{})[:per] // a backfill minute
	if r := sum(late, Revenue, euMobile) / sum(normal, Revenue, euMobile); r > 0.3 {
		t.Fatalf("EU mobile revenue ratio %.2f during the incident", r)
	}
	if s := r.Status(); len(s.Incidents) != 1 || !s.Incidents[0].Active {
		t.Fatalf("incidents: %+v", s.Incidents)
	}
	close(st.ch)
	r.Stop()
	if r.Status().Running {
		t.Fatal("still running after Stop")
	}
	mu.Lock()
	defer mu.Unlock()
	if changes < 4 {
		t.Fatalf("%d change notifications", changes)
	}
}

func TestRunnerResumesAfterStoredData(t *testing.T) {
	wall := time.Date(2026, 3, 2, 12, 0, 0, 0, time.UTC)
	last := wall.Add(90 * time.Minute) // data from an earlier, compressed run is ahead of the wall clock
	sk := &sink{}
	r := NewRunner(RunnerOptions{Sink: sk, Backfill: time.Hour, Now: func() time.Time { return wall }, Last: func() time.Time { return last }})
	r.o.sleep = func(time.Duration) bool { return false }
	r.Start()
	waitFor(t, func() bool { return !r.Status().Running })
	pts := sk.since(time.Time{})
	if len(pts) == 0 || pts[0].TS.Before(last.Add(time.Minute)) {
		t.Fatalf("wrote behind stored data: first %v", pts[0].TS)
	}
}

func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
		time.Sleep(time.Millisecond)
	}
}
