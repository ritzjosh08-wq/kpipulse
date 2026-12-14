package demo

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sort"
	"sync"
	"time"

	"github.com/ritzjosh08-wq/kpipulse/internal/model"
)

// Sink accepts generated points; ingest.Pipeline satisfies it.
type Sink interface {
	SubmitWait(context.Context, model.Point) error
}

// RunnerOptions configure a Runner. Zero values take the defaults.
type RunnerOptions struct {
	Sink      Sink
	Speed     float64       // simulated minutes per real minute (default 30)
	Backfill  time.Duration // history generated at once on start (default 26h)
	Incident  time.Duration // how long a triggered incident lasts, simulated (default 45m: 90s at 30x)
	Seed      uint64
	PerBucket int                      // points per metric and segment per minute (default 1)
	Now       func() time.Time         // wall clock (default time.Now)
	Last      func() time.Time         // newest data time already stored, so a restart resumes after it; may be nil
	OnChange  func(Status)             // called after every state change, outside the lock; may be nil
	Logger    *slog.Logger             // may be nil
	sleep     func(time.Duration) bool // test hook: waits, false when stopped
}

// Runner streams the demo shop into a pipeline with time compressed: on
// start it backfills a day and two hours of history at once (so the detectors have a
// baseline), then emits one simulated minute every 60s/Speed of real time.
// Runner is safe for concurrent use.
type Runner struct {
	o RunnerOptions

	mu        sync.Mutex
	gen       *Generator
	running   bool
	warming   bool
	sim       time.Time // next minute to emit
	startedAt time.Time
	liveFrom  time.Time // first minute after the backfill
	emitted   uint64
	err       string
	stop      context.CancelFunc
	done      chan struct{}
}

// Status is the runner's state, as served at GET /api/demo.
type Status struct {
	Running   bool            `json:"running"`
	WarmingUp bool            `json:"warming_up"` // backfilling history; incidents are muted
	Speed     float64         `json:"speed"`
	SimTime   *time.Time      `json:"sim_time,omitempty"` // data clock: the newest minute emitted
	StartedAt *time.Time      `json:"started_at,omitempty"`
	Points    uint64          `json:"points"`
	Error     string          `json:"error,omitempty"`
	Scenarios []ScenarioInfo  `json:"scenarios"`
	Incidents []IncidentState `json:"incidents"`
}

// ScenarioInfo describes a scenario that can be triggered.
type ScenarioInfo struct {
	Name        string `json:"name"`
	Title       string `json:"title"`
	Description string `json:"description"`
}

// IncidentState is a triggered incident window in simulated time.
type IncidentState struct {
	Scenario string    `json:"scenario"`
	Title    string    `json:"title"`
	From     time.Time `json:"from"`
	To       time.Time `json:"to"`
	Active   bool      `json:"active"`
}

// ErrNotRunning is returned by Trigger when the runner is stopped.
var ErrNotRunning = errors.New("demo mode is not running")

// NewRunner returns a stopped runner.
func NewRunner(o RunnerOptions) *Runner {
	if o.Speed <= 0 {
		o.Speed = 30
	}
	if o.Backfill <= 0 {
		// the seasonal and CUSUM detectors learn a daily profile from the
		// first day, then need an hour of residuals before they vote
		o.Backfill = 26 * time.Hour
	}
	if o.Incident <= 0 {
		o.Incident = 45 * time.Minute
	}
	if o.PerBucket <= 0 {
		o.PerBucket = 1
	}
	if o.Seed == 0 {
		o.Seed = 42
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Logger == nil {
		o.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	return &Runner{o: o}
}

// Start begins streaming; it returns at once and is a no-op when the
// runner is already running.
func (r *Runner) Start() {
	r.mu.Lock()
	if r.running {
		r.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	r.running, r.warming, r.err = true, true, ""
	r.stop, r.done = cancel, make(chan struct{})
	r.startedAt = r.o.Now().UTC()
	r.gen = NewGenerator(r.o.Seed+uint64(r.startedAt.Unix()), r.o.PerBucket)
	now := r.startedAt.Truncate(time.Minute)
	from := now.Add(-r.o.Backfill)
	if r.o.Last != nil {
		if last := r.o.Last(); !last.IsZero() {
			// resume after the stored data instead of writing behind it
			next := last.UTC().Truncate(time.Minute).Add(time.Minute)
			from = maxTime(from, next)
			now = maxTime(now, next)
		}
	}
	r.sim, r.liveFrom = from, now
	done := r.done
	r.mu.Unlock()
	r.changed()
	go r.loop(ctx, now, done)
}

// Stop halts streaming and waits for the generator goroutine to exit.
func (r *Runner) Stop() {
	r.mu.Lock()
	if !r.running {
		r.mu.Unlock()
		return
	}
	r.stop()
	done := r.done
	r.mu.Unlock()
	<-done
	r.changed()
}

// Trigger schedules a scenario starting at the current simulated minute.
func (r *Runner) Trigger(name string) (IncidentState, error) {
	sc, ok := Scenarios[name]
	if !ok || name == "none" {
		return IncidentState{}, fmt.Errorf("unknown scenario %q (want one of %s)", name, ScenarioNames())
	}
	r.mu.Lock()
	if !r.running {
		r.mu.Unlock()
		return IncidentState{}, ErrNotRunning
	}
	from := r.sim
	r.gen.Schedule(sc, from, from.Add(r.o.Incident))
	r.mu.Unlock()
	r.o.Logger.Info("demo incident triggered", "scenario", name, "sim_from", from, "sim_for", r.o.Incident)
	r.changed()
	return IncidentState{Scenario: sc.Name, Title: sc.Title, From: from, To: from.Add(r.o.Incident), Active: true}, nil
}

// Status returns a snapshot of the runner's state.
func (r *Runner) Status() Status {
	r.mu.Lock()
	defer r.mu.Unlock()
	st := Status{Running: r.running, WarmingUp: r.running && r.warming, Speed: r.o.Speed, Points: r.emitted, Error: r.err,
		Scenarios: []ScenarioInfo{}, Incidents: []IncidentState{}}
	names := make([]string, 0, len(Scenarios))
	for n := range Scenarios {
		if n != "none" {
			names = append(names, n)
		}
	}
	sort.Strings(names)
	for _, n := range names {
		sc := Scenarios[n]
		st.Scenarios = append(st.Scenarios, ScenarioInfo{Name: sc.Name, Title: sc.Title, Description: sc.Description})
	}
	if r.gen != nil && !r.sim.IsZero() {
		last := r.sim.Add(-time.Minute)
		st.SimTime = &last
		for _, w := range r.gen.Windows() {
			st.Incidents = append(st.Incidents, IncidentState{Scenario: w.Scenario.Name, Title: w.Scenario.Title,
				From: w.From, To: w.To, Active: !last.Before(w.From) && last.Before(w.To)})
		}
	}
	if !r.startedAt.IsZero() {
		s := r.startedAt
		st.StartedAt = &s
	}
	return st
}

// WarmingUp reports whether the runner is backfilling history. Alerts on
// the backfill would only be noise from detectors still learning.
func (r *Runner) WarmingUp() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.running && r.warming
}

// Backfilled reports whether ts belongs to the history generated at start.
// Anomalies there are muted: the detectors are still learning the shop.
func (r *Runner) Backfilled(ts time.Time) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return !r.liveFrom.IsZero() && ts.Before(r.liveFrom) && !ts.Before(r.liveFrom.Add(-r.o.Backfill))
}

func (r *Runner) changed() {
	if r.o.OnChange != nil {
		r.o.OnChange(r.Status())
	}
}

func (r *Runner) loop(ctx context.Context, live time.Time, done chan struct{}) {
	defer close(done)
	defer func() {
		r.mu.Lock()
		r.running, r.warming = false, false
		r.mu.Unlock()
	}()
	t0 := time.Now()
	for {
		r.mu.Lock()
		at := r.sim
		r.mu.Unlock()
		if !at.Before(live) {
			break
		}
		if !r.emit(ctx, at) {
			return
		}
	}
	r.mu.Lock()
	r.warming = false
	n := r.emitted
	r.mu.Unlock()
	r.o.Logger.Info("demo backfill done", "points", n, "took", time.Since(t0).Round(time.Millisecond))
	r.changed()

	tick := time.Duration(float64(time.Minute) / r.o.Speed)
	sleep := r.o.sleep
	if sleep == nil {
		sleep = func(d time.Duration) bool {
			t := time.NewTimer(d)
			defer t.Stop()
			select {
			case <-ctx.Done():
				return false
			case <-t.C:
				return true
			}
		}
	}
	next := time.Now()
	for {
		r.mu.Lock()
		at := r.sim
		r.mu.Unlock()
		if !r.emit(ctx, at) {
			return
		}
		r.changed()
		next = next.Add(tick)
		if !sleep(time.Until(next)) {
			return
		}
	}
}

// emit sends one simulated minute and advances the clock; false when the
// runner should stop.
func (r *Runner) emit(ctx context.Context, at time.Time) bool {
	r.mu.Lock()
	pts := r.gen.Points(at)
	r.mu.Unlock()
	for _, p := range pts {
		if err := r.o.Sink.SubmitWait(ctx, p); err != nil {
			if ctx.Err() == nil {
				r.mu.Lock()
				r.err = err.Error()
				r.mu.Unlock()
				r.o.Logger.Error("demo: submit failed", "err", err)
			}
			return false
		}
	}
	r.mu.Lock()
	r.sim = at.Add(time.Minute)
	r.emitted += uint64(len(pts))
	r.mu.Unlock()
	return ctx.Err() == nil
}

func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}
