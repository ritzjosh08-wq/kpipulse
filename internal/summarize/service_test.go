package summarize

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// newTestService runs a Service on a real ClaudeSummarizer pointed at a
// fake API.
func newTestService(t *testing.T, api *fakeAPI, onReady func(string, Summary), now func() time.Time) *Service {
	t.Helper()
	srv := newServer(t, api)
	c := NewClaude(ClaudeConfig{APIKey: testKey, BaseURL: srv, Now: now, Sleep: func(context.Context, time.Duration) error { return nil }})
	s := NewService(ServiceOptions{Summarizer: c, OnReady: onReady, Now: now, Refresh: time.Minute})
	t.Cleanup(s.Close)
	return s
}

func TestServiceTemplateFirstThenAI(t *testing.T) {
	facts := FactsFrom(loadIncident(t, "localized_drop"), time.Minute)
	api := &fakeAPI{t: t, steps: []step{{status: 200, body: reply("end_turn", goodText(t))}}}
	ready := make(chan Summary, 1)
	s := newTestService(t, api, func(id string, sum Summary) {
		if id != facts.IncidentID {
			t.Errorf("id %s", id)
		}
		ready <- sum
	}, fixedNow)

	first, pending := s.Summary(facts)
	if first.Source != SourceTemplate || !pending {
		t.Fatalf("first answer must be the template with AI pending: %+v %v", first, pending)
	}
	select {
	case got := <-ready:
		if got.Source != SourceClaude {
			t.Fatalf("ready %+v", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("AI summary never arrived")
	}
	again, pending := s.Summary(facts)
	if again.Source != SourceClaude || pending {
		t.Errorf("cached answer %+v %v", again, pending)
	}
	if api.calls.Load() != 1 {
		t.Errorf("same facts called the API %d times", api.calls.Load())
	}
}

func TestServiceRefreshAndRegenerate(t *testing.T) {
	facts := FactsFrom(loadIncident(t, "localized_drop"), time.Minute)
	var mu sync.Mutex
	now := fixedNow()
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	steps := make([]step, 4)
	for i := range steps {
		steps[i] = step{status: 200, body: reply("end_turn", goodText(t))}
	}
	api := &fakeAPI{t: t, steps: steps}
	var done atomic.Int32
	s := newTestService(t, api, func(string, Summary) { done.Add(1) }, clock)
	wait := func(n int32) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for done.Load() < n {
			if time.Now().After(deadline) {
				t.Fatalf("only %d summaries ready, want %d", done.Load(), n)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	s.Summary(facts)
	wait(1)

	// facts change within the refresh window: no new call, AI summary kept
	changed := facts
	changed.AnomalyCount++
	if got, pending := s.Summary(changed); got.Source != SourceClaude || pending || api.calls.Load() != 1 {
		t.Fatalf("inside refresh window: %v %v calls=%d", got.Source, pending, api.calls.Load())
	}
	// after the window it refreshes
	mu.Lock()
	now = now.Add(2 * time.Minute)
	mu.Unlock()
	if _, pending := s.Summary(changed); !pending {
		t.Fatal("expected a refresh")
	}
	wait(2)
	// explicit regenerate ignores the window
	if err := s.Regenerate(changed); err != nil {
		t.Fatal(err)
	}
	if err := s.Regenerate(changed); !errors.Is(err, ErrPending) {
		t.Errorf("second regenerate: %v", err)
	}
	wait(3)
	if api.calls.Load() != 3 {
		t.Errorf("calls %d", api.calls.Load())
	}
}

func TestServiceTemplateOnly(t *testing.T) {
	facts := FactsFrom(loadIncident(t, "no_root_cause"), time.Minute)
	s := NewService(ServiceOptions{Now: fixedNow})
	defer s.Close()
	got, pending := s.Summary(facts)
	if got.Source != SourceTemplate || pending || s.AIEnabled() || s.Model() != "" {
		t.Errorf("%+v %v", got, pending)
	}
	if err := s.Regenerate(facts); !errors.Is(err, ErrNoAI) {
		t.Errorf("regenerate: %v", err)
	}
}

func TestServiceEvicts(t *testing.T) {
	facts := FactsFrom(loadIncident(t, "no_root_cause"), time.Minute)
	now := fixedNow()
	s := NewService(ServiceOptions{Now: func() time.Time { now = now.Add(time.Second); return now }, MaxEntries: 2})
	defer s.Close()
	for _, id := range []string{"a", "b", "c"} {
		f := facts
		f.IncidentID = id
		s.Summary(f)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.entries["a"]; ok || len(s.entries) != 2 || s.entries["c"] == nil {
		t.Errorf("entries %v", s.entries)
	}
}
