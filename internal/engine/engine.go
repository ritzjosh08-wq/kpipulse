package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ritzjosh08-wq/kpipulse/internal/alert"
	"github.com/ritzjosh08-wq/kpipulse/internal/detect"
	"github.com/ritzjosh08-wq/kpipulse/internal/model"
	"github.com/ritzjosh08-wq/kpipulse/internal/store"
	"github.com/ritzjosh08-wq/kpipulse/internal/stream"
)

// CalibrationStats is feedback statistics for one KPI.
type CalibrationStats = detect.CalibrationStats

// ---------------------------------------------------------------- metrics

// Histogram is a Prometheus-style cumulative histogram of durations. It is
// safe for concurrent use and allocation-free on Observe.
type Histogram struct {
	bounds []float64 // upper bounds in seconds, ascending
	counts []atomic.Int64
	count  atomic.Int64
	sumNs  atomic.Int64
}

// NewHistogram creates a histogram with upper bounds in seconds.
func NewHistogram(bounds ...float64) *Histogram {
	b := append([]float64(nil), bounds...)
	sort.Float64s(b)
	return &Histogram{bounds: b, counts: make([]atomic.Int64, len(b)+1)}
}

// Observe records one duration.
func (h *Histogram) Observe(d time.Duration) {
	h.counts[sort.SearchFloat64s(h.bounds, d.Seconds())].Add(1)
	h.count.Add(1)
	h.sumNs.Add(int64(d))
}

// Count returns the number of observations.
func (h *Histogram) Count() int64 { return h.count.Load() }

// Quantile estimates the q-quantile (0..1) in seconds as the upper bound
// of the bucket containing it: +Inf in the overflow bucket, NaN if empty.
func (h *Histogram) Quantile(q float64) float64 {
	n := h.count.Load()
	if n == 0 {
		return math.NaN()
	}
	rank := max(int64(math.Ceil(q*float64(n))), 1)
	var cum int64
	for i := range h.bounds {
		if cum += h.counts[i].Load(); cum >= rank {
			return h.bounds[i]
		}
	}
	return math.Inf(1)
}

func (h *Histogram) write(w io.Writer, name, help string) error {
	if _, err := fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s histogram\n", name, help, name); err != nil {
		return err
	}
	var cum int64
	for i, b := range h.bounds {
		cum += h.counts[i].Load()
		if _, err := fmt.Fprintf(w, "%s_bucket{le=\"%g\"} %d\n", name, b, cum); err != nil {
			return err
		}
	}
	cum += h.counts[len(h.bounds)].Load()
	_, err := fmt.Fprintf(w, "%s_bucket{le=\"+Inf\"} %d\n%s_sum %g\n%s_count %d\n",
		name, cum, name, float64(h.sumNs.Load())/1e9, name, h.count.Load())
	return err
}

// Metrics holds operational counters, exported in Prometheus text format.
// All fields are safe for concurrent use.
type Metrics struct {
	EventsIngested atomic.Int64
	EventsLate     atomic.Int64
	EventsRejected atomic.Int64
	Windows        atomic.Int64
	Anomalies      atomic.Int64
	Incidents      atomic.Int64 // incidents confirmed
	LastBucket     atomic.Int64 // unix seconds of the last analysed bucket
	QueueLength    atomic.Int64
	StreamDropped  atomic.Int64 // SSE messages dropped for slow clients
	StoreErrors    atomic.Int64
	// BucketLatency is the time to analyse and store one closed window.
	BucketLatency *Histogram
}

// NewMetrics returns metrics with latency buckets from 50µs to 1s.
func NewMetrics() *Metrics {
	return &Metrics{BucketLatency: NewHistogram(0.00005, 0.0001, 0.00025, 0.0005, 0.001, 0.0025, 0.005, 0.01, 0.025, 0.1, 1)}
}

// WritePrometheus writes all metrics in the Prometheus exposition format.
func (m *Metrics) WritePrometheus(w io.Writer) error {
	rows := []struct {
		name, kind, help string
		v                int64
	}{
		{"kpipulse_events_ingested_total", "counter", "Events accepted into windows.", m.EventsIngested.Load()},
		{"kpipulse_events_late_total", "counter", "Events dropped because their window had closed.", m.EventsLate.Load()},
		{"kpipulse_events_rejected_total", "counter", "Events rejected as invalid or by backpressure.", m.EventsRejected.Load()},
		{"kpipulse_windows_total", "counter", "Windows analysed.", m.Windows.Load()},
		{"kpipulse_anomalies_total", "counter", "Anomalous KPI points detected.", m.Anomalies.Load()},
		{"kpipulse_incidents_total", "counter", "Incidents confirmed.", m.Incidents.Load()},
		{"kpipulse_last_bucket_seconds", "gauge", "Start of the last analysed bucket (unix seconds).", m.LastBucket.Load()},
		{"kpipulse_queue_length", "gauge", "Events waiting in the ingest queue.", m.QueueLength.Load()},
		{"kpipulse_stream_dropped_total", "counter", "Live-stream messages dropped for slow clients.", m.StreamDropped.Load()},
		{"kpipulse_store_errors_total", "counter", "Failed writes to the store.", m.StoreErrors.Load()},
	}
	for _, r := range rows {
		if _, err := fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s %s\n%s %d\n", r.name, r.help, r.name, r.kind, r.name, r.v); err != nil {
			return err
		}
	}
	if m.BucketLatency != nil {
		return m.BucketLatency.write(w, "kpipulse_bucket_analysis_seconds", "Time to analyse one closed window.")
	}
	return nil
}

// -------------------------------------------------------------------- hub

// Message is one server-sent event: a sequential ID, a name and a JSON
// payload.
type Message struct {
	ID    uint64
	Event string
	Data  []byte
}

// Hub fans messages out to subscribers and remembers the most recent ones
// for clients that reconnect with Last-Event-ID. Publish never blocks: a
// subscriber whose buffer is full misses the message, and it is counted.
type Hub struct {
	mu      sync.Mutex
	subs    map[chan Message]struct{}
	dropped *atomic.Int64
	next    uint64
	ring    []Message
	pos     int // next slot to overwrite once the ring is full
}

// NewHub creates a hub remembering replay messages and counting dropped
// messages in dropped (may be nil).
func NewHub(dropped *atomic.Int64, replay int) *Hub {
	if dropped == nil {
		dropped = new(atomic.Int64)
	}
	return &Hub{subs: map[chan Message]struct{}{}, dropped: dropped, ring: make([]Message, 0, max(replay, 1))}
}

// Subscribe returns a channel of messages and a function to unsubscribe.
func (h *Hub) Subscribe(buffer int) (<-chan Message, func()) {
	ch := make(chan Message, max(buffer, 1))
	h.mu.Lock()
	h.subs[ch] = struct{}{}
	h.mu.Unlock()
	var once sync.Once
	return ch, func() {
		once.Do(func() {
			h.mu.Lock()
			delete(h.subs, ch)
			h.mu.Unlock()
		})
	}
}

// Publish assigns the next ID, remembers the message and sends it to every
// subscriber without blocking.
func (h *Hub) Publish(event string, data []byte) Message {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.next++
	msg := Message{ID: h.next, Event: event, Data: data}
	if len(h.ring) < cap(h.ring) {
		h.ring = append(h.ring, msg)
	} else {
		h.ring[h.pos] = msg
		h.pos = (h.pos + 1) % len(h.ring)
	}
	for ch := range h.subs {
		select {
		case ch <- msg:
		default:
			h.dropped.Add(1)
		}
	}
	return msg
}

// Since returns remembered messages with ID > id, oldest first. complete is
// false when some messages after id were already forgotten, so the client
// should reload its state instead of relying on the replay.
func (h *Hub) Since(id uint64) (msgs []Message, complete bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.ring) == 0 || id >= h.next {
		return nil, id <= h.next
	}
	n := len(h.ring)
	for i := 0; i < n; i++ {
		if m := h.ring[(h.pos+i)%n]; m.ID > id {
			msgs = append(msgs, m)
		}
	}
	return msgs, msgs[0].ID == id+1
}

// LastID returns the ID of the most recent message (0 if none).
func (h *Hub) LastID() uint64 {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.next
}

// Subscribers returns the number of active subscribers.
func (h *Hub) Subscribers() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.subs)
}

// Dropped returns how many messages were dropped.
func (h *Hub) Dropped() int64 { return h.dropped.Load() }

// --------------------------------------------------------------- pipeline

// ErrNotFound is returned for unknown incident IDs.
var ErrNotFound = errors.New("not found")

// Options are optional collaborators of a Pipeline.
type Options struct {
	Store   *store.Store      // default: in-memory store
	Alerts  *alert.Dispatcher // default: no alerting
	Logger  *slog.Logger      // default: discard
	BaseURL string            // dashboard URL used in alert links
	Replay  int               // live-stream messages kept for resume; default 512
}

// Pipeline is the synchronous heart of KPI Pulse:
// windower → analyzer → incident tracker → store → hub → alerts.
// Its mutating methods must be called from one goroutine; Store, Hub,
// Metrics and Config are safe to read concurrently.
type Pipeline struct {
	Store   *store.Store
	Hub     *Hub
	Metrics *Metrics
	Alerts  *alert.Dispatcher
	// OnBucket, if set, is called after every analysed bucket (e.g. logging).
	OnBucket func(BucketResult)

	cfg       atomic.Pointer[Config]
	log       *slog.Logger
	baseURL   string
	windower  *stream.Windower
	analyzer  *Analyzer
	incidents *IncidentTracker
	lastEnd   time.Time
	breakdown atomic.Pointer[breakdownSnap]
}

// NewPipeline builds a pipeline with an in-memory store and no alerting.
func NewPipeline(cfg Config) (*Pipeline, error) { return NewPipelineWith(cfg, Options{}) }

// NewPipelineWith builds a pipeline. If the store holds recovered state,
// ID sequences, calibration and active incidents resume from it.
func NewPipelineWith(cfg Config, o Options) (*Pipeline, error) {
	an, err := NewAnalyzer(cfg)
	if err != nil {
		return nil, err
	}
	cfg = an.Config()
	if o.Store == nil {
		o.Store = store.New(cfg.History)
	}
	if o.Logger == nil {
		o.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if o.Replay <= 0 {
		o.Replay = 512
	}
	m := NewMetrics()
	p := &Pipeline{
		Store: o.Store, Hub: NewHub(&m.StreamDropped, o.Replay), Metrics: m, Alerts: o.Alerts,
		log: o.Logger, baseURL: o.BaseURL,
		windower:  stream.NewWindower(cfg.Bucket.D(), cfg.AllowedLateness.D()),
		analyzer:  an,
		incidents: NewIncidentTracker(cfg.IncidentGap, cfg.MinIncidentBuckets),
	}
	p.cfg.Store(&cfg)
	p.Store.SetKPIs(kpiInfo(an.KPIs()))
	aSeq, iSeq := p.Store.MaxSeq()
	an.SetSeq(aSeq)
	p.incidents.SetSeq(iSeq)
	an.Calibrator().Restore(p.Store.Calibration())
	p.incidents.Adopt(p.Store.Incidents("active"))
	return p, nil
}

// Config returns the configuration in use. Safe for concurrent use.
func (p *Pipeline) Config() Config { return *p.cfg.Load() }

func kpiInfo(kpis []KPI) []model.KPIInfo {
	out := make([]model.KPIInfo, len(kpis))
	for i, k := range kpis {
		out[i] = model.KPIInfo{Name: k.Name, Expr: k.Formula.String(), Description: k.Description, Unit: k.Unit,
			Format: k.Format, Owner: k.Owner, Tags: k.Tags, Direction: string(k.Dir), ImpactMeasure: k.ImpactMeasure}
	}
	return out
}

// Ingest validates one event, adds it to its window and analyses any
// windows that closed as a result.
func (p *Pipeline) Ingest(e stream.Event) error {
	if err := e.Validate(); err != nil {
		p.Metrics.EventsRejected.Add(1)
		return fmt.Errorf("invalid event: %w", err)
	}
	closed, added := p.windower.Add(e)
	if added {
		p.Metrics.EventsIngested.Add(1)
	} else {
		p.Metrics.EventsLate.Add(1)
	}
	for _, w := range closed {
		p.process(w)
	}
	return nil
}

// Flush analyses every open window and closes active incidents. Use it at
// the end of a replay or on shutdown.
func (p *Pipeline) Flush() {
	for _, w := range p.windower.Flush() {
		p.process(w)
	}
	if closed := p.incidents.Flush(p.lastEnd); len(closed) > 0 {
		p.storeBucket(BucketResult{Points: map[string]Point{}, Anomalies: []Anomaly{}, Incidents: closed})
		for _, inc := range closed {
			p.publishIncident(inc)
		}
	}
}

// Reconfigure applies a new configuration (see Analyzer.Reconfigure).
func (p *Pipeline) Reconfigure(cfg Config) error {
	if err := p.analyzer.Reconfigure(cfg); err != nil {
		return err
	}
	c := p.analyzer.Config()
	p.cfg.Store(&c)
	p.Store.SetKPIs(kpiInfo(p.analyzer.KPIs()))
	return nil
}

// Acknowledge marks an incident as taken by who, with an optional note.
func (p *Pipeline) Acknowledge(id, who, note string, at time.Time) (Incident, error) {
	return p.updateIncident(id, func(inc *Incident) error {
		inc.Acknowledge(who, note, at)
		return nil
	})
}

// AddNote attaches a comment to an incident.
func (p *Pipeline) AddNote(id, who, text string, at time.Time) (Incident, error) {
	return p.updateIncident(id, func(inc *Incident) error {
		inc.AddNote(who, text, at)
		return nil
	})
}

// Feedback labels an incident true or false positive and feeds the label
// to the calibrator, which adjusts that KPI's alert threshold.
func (p *Pipeline) Feedback(id, label, who string, at time.Time) (Incident, error) {
	inc, err := p.updateIncident(id, func(inc *Incident) error { return inc.SetLabel(label, who, at) })
	if err != nil {
		return inc, err
	}
	cal := p.analyzer.Calibrator()
	cal.Record(inc.KPI, label == model.LabelTruePositive)
	if err := p.Store.PutCalibration(cal.Stats()); err != nil {
		p.storeFailed(err)
	}
	return inc, nil
}

// Calibration returns the feedback statistics per KPI. Safe for
// concurrent use.
func (p *Pipeline) Calibration() []CalibrationStats { return p.analyzer.Calibrator().Stats() }

func (p *Pipeline) updateIncident(id string, fn func(*Incident) error) (Incident, error) {
	inc, live := p.incidents.Get(id)
	if !live {
		stored, ok := p.Store.Incident(id)
		if !ok {
			return Incident{}, fmt.Errorf("incident %s: %w", id, ErrNotFound)
		}
		inc = &stored
	}
	if err := fn(inc); err != nil {
		return *inc, err
	}
	if live && !inc.Active() {
		p.incidents.Forget(id)
	}
	if err := p.Store.PutIncident(*inc); err != nil {
		p.storeFailed(err)
	}
	p.publishIncident(*inc)
	return *inc, nil
}

func (p *Pipeline) process(w *stream.Window) {
	defer p.windower.Recycle(w) // the analyzer keeps no references to w
	began := time.Now()
	br := p.analyzer.Process(w)
	p.breakdown.Store(p.analyzer.snap)
	var events []IncidentEvent
	br.Incidents, events = p.incidents.Observe(w.End, br.Anomalies)
	p.lastEnd = w.End
	for _, ev := range events {
		if ev.Kind == EventOpened {
			p.Metrics.Incidents.Add(1)
		}
		p.alert(ev)
	}
	p.Metrics.Windows.Add(1)
	p.Metrics.Anomalies.Add(int64(len(br.Anomalies)))
	p.Metrics.LastBucket.Store(w.Start.Unix())
	p.storeBucket(br)
	p.Metrics.BucketLatency.Observe(time.Since(began))
	if b, err := json.Marshal(br); err == nil { // cannot fail: floats are num.Float
		p.Hub.Publish("bucket", b)
	}
	if p.OnBucket != nil {
		p.OnBucket(br)
	}
}

func (p *Pipeline) storeBucket(br BucketResult) {
	if err := p.Store.ApplyBucket(br); err != nil {
		p.storeFailed(err)
	}
}

func (p *Pipeline) storeFailed(err error) {
	p.Metrics.StoreErrors.Add(1)
	p.log.Error("store write failed", "err", err)
}

func (p *Pipeline) publishIncident(inc Incident) {
	if b, err := json.Marshal(inc); err == nil {
		p.Hub.Publish("incident", b)
	}
}

func (p *Pipeline) alert(ev IncidentEvent) {
	if p.Alerts == nil {
		return
	}
	a := alert.Alert{Event: ev.Kind, Incident: ev.Incident}
	for _, k := range p.analyzer.KPIs() {
		if k.Name == ev.Incident.KPI {
			a.Owner, a.Tags = k.Owner, k.Tags
		}
	}
	if p.baseURL != "" {
		a.URL = p.baseURL + "/#/incidents/" + ev.Incident.ID
	}
	p.Alerts.Submit(a)
}

// ----------------------------------------------------------------- engine

// ErrBackpressure is returned by Engine.Ingest when the queue is full.
// Callers should retry later (HTTP 503 + Retry-After).
var ErrBackpressure = errors.New("engine: ingest queue is full")

// ErrNotRunning is returned by commands when Run is not active.
var ErrNotRunning = errors.New("engine: not running")

type command struct {
	fn   func(*Pipeline)
	done chan struct{}
}

// Engine runs a Pipeline on its own goroutine, fed by a bounded queue so
// that slow analysis never blocks HTTP handlers. Commands that mutate
// state (acknowledge, feedback, reload) run on the same goroutine, so the
// pipeline itself needs no locks.
type Engine struct {
	*Pipeline
	queue   chan stream.Event
	cmds    chan command
	running atomic.Bool
}

// New creates an engine with a queue of the given capacity.
func New(cfg Config, queueSize int) (*Engine, error) { return NewWith(cfg, queueSize, Options{}) }

// NewWith creates an engine with optional collaborators.
func NewWith(cfg Config, queueSize int, o Options) (*Engine, error) {
	p, err := NewPipelineWith(cfg, o)
	if err != nil {
		return nil, err
	}
	return &Engine{Pipeline: p, queue: make(chan stream.Event, max(queueSize, 1)), cmds: make(chan command)}, nil
}

// Ready reports whether Run is processing events.
func (e *Engine) Ready() bool { return e.running.Load() }

// Ingest validates and enqueues an event without blocking. It returns
// ErrBackpressure when the queue is full.
func (e *Engine) Ingest(ev stream.Event) error {
	if err := ev.Validate(); err != nil {
		e.Metrics.EventsRejected.Add(1)
		return fmt.Errorf("invalid event: %w", err)
	}
	select {
	case e.queue <- ev:
		e.Metrics.QueueLength.Store(int64(len(e.queue)))
		return nil
	default:
		e.Metrics.EventsRejected.Add(1)
		return ErrBackpressure
	}
}

// Do runs fn on the pipeline goroutine and waits for it to finish.
func (e *Engine) Do(ctx context.Context, fn func(*Pipeline)) error {
	if !e.running.Load() {
		return ErrNotRunning
	}
	c := command{fn: fn, done: make(chan struct{})}
	select {
	case e.cmds <- c:
	case <-ctx.Done():
		return ctx.Err()
	}
	<-c.done // the command is running; it is short and must finish
	return nil
}

// Acknowledge acknowledges an incident on the pipeline goroutine.
func (e *Engine) Acknowledge(ctx context.Context, id, who, note string) (inc Incident, err error) {
	if derr := e.Do(ctx, func(p *Pipeline) { inc, err = p.Acknowledge(id, who, note, time.Now().UTC()) }); derr != nil {
		return Incident{}, derr
	}
	return inc, err
}

// AddNote attaches a comment to an incident on the pipeline goroutine.
func (e *Engine) AddNote(ctx context.Context, id, who, text string) (inc Incident, err error) {
	if derr := e.Do(ctx, func(p *Pipeline) { inc, err = p.AddNote(id, who, text, time.Now().UTC()) }); derr != nil {
		return Incident{}, derr
	}
	return inc, err
}

// Feedback labels an incident on the pipeline goroutine.
func (e *Engine) Feedback(ctx context.Context, id, label, who string) (inc Incident, err error) {
	if derr := e.Do(ctx, func(p *Pipeline) { inc, err = p.Feedback(id, label, who, time.Now().UTC()) }); derr != nil {
		return Incident{}, derr
	}
	return inc, err
}

// Reconfigure swaps the configuration on the pipeline goroutine.
func (e *Engine) Reconfigure(ctx context.Context, cfg Config) (err error) {
	if derr := e.Do(ctx, func(p *Pipeline) { err = p.Reconfigure(cfg) }); derr != nil {
		return derr
	}
	return err
}

// Run processes events and commands until ctx is cancelled, then drains
// the queue, flushes open windows and returns ctx.Err().
func (e *Engine) Run(ctx context.Context) error {
	e.running.Store(true)
	defer e.running.Store(false)
	for {
		select {
		case ev := <-e.queue:
			_ = e.Pipeline.Ingest(ev) // already validated
			e.Metrics.QueueLength.Store(int64(len(e.queue)))
		case c := <-e.cmds:
			c.fn(e.Pipeline)
			close(c.done)
		case <-ctx.Done():
			for {
				select {
				case ev := <-e.queue:
					_ = e.Pipeline.Ingest(ev)
				default:
					e.Metrics.QueueLength.Store(0)
					e.Pipeline.Flush()
					return ctx.Err()
				}
			}
		}
	}
}

// Idle waits until the queue is empty or the timeout elapses. Useful in
// tests and demos; it does not guarantee the last event was processed.
func (e *Engine) Idle(timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for len(e.queue) > 0 {
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(time.Millisecond)
	}
	return true
}
