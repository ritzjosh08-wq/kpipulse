package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ritzjosh08-wq/kpipulse/internal/stream"
)

// ---------------------------------------------------------------- metrics

// Metrics holds operational counters, exported in Prometheus text format.
// All fields are safe for concurrent use.
type Metrics struct {
	EventsIngested atomic.Int64
	EventsLate     atomic.Int64
	EventsRejected atomic.Int64
	Windows        atomic.Int64
	Anomalies      atomic.Int64
	Incidents      atomic.Int64 // incidents opened
	LastBucket     atomic.Int64 // unix seconds of the last analysed bucket
	QueueLength    atomic.Int64
	StreamDropped  atomic.Int64 // SSE messages dropped for slow clients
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
		{"kpipulse_incidents_total", "counter", "Incidents opened.", m.Incidents.Load()},
		{"kpipulse_last_bucket_seconds", "gauge", "Start of the last analysed bucket (unix seconds).", m.LastBucket.Load()},
		{"kpipulse_queue_length", "gauge", "Events waiting in the ingest queue.", m.QueueLength.Load()},
		{"kpipulse_stream_dropped_total", "counter", "Live-stream messages dropped for slow clients.", m.StreamDropped.Load()},
	}
	for _, r := range rows {
		if _, err := fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s %s\n%s %d\n", r.name, r.help, r.name, r.kind, r.name, r.v); err != nil {
			return err
		}
	}
	return nil
}

// -------------------------------------------------------------------- hub

// Message is one server-sent event: a name and a JSON payload.
type Message struct {
	Event string
	Data  []byte
}

// Hub fans messages out to subscribers. Publish never blocks: a
// subscriber whose buffer is full misses the message, and it is counted.
type Hub struct {
	mu      sync.Mutex
	subs    map[chan Message]struct{}
	dropped *atomic.Int64
}

// NewHub creates a hub that counts dropped messages in dropped (may be nil).
func NewHub(dropped *atomic.Int64) *Hub {
	if dropped == nil {
		dropped = new(atomic.Int64)
	}
	return &Hub{subs: map[chan Message]struct{}{}, dropped: dropped}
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

// Publish sends msg to every subscriber without blocking.
func (h *Hub) Publish(msg Message) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for ch := range h.subs {
		select {
		case ch <- msg:
		default:
			h.dropped.Add(1)
		}
	}
}

// Subscribers returns the number of active subscribers.
func (h *Hub) Subscribers() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.subs)
}

// Dropped returns how many messages were dropped.
func (h *Hub) Dropped() int64 { return h.dropped.Load() }

// ------------------------------------------------------------------ store

// maxAnomalies is how many recent anomalies the store keeps.
const maxAnomalies = 500

// KPISeries is a KPI's definition plus its recent history.
type KPISeries struct {
	Name        string  `json:"name"`
	Expr        string  `json:"expr"`
	Description string  `json:"description,omitempty"`
	Unit        string  `json:"unit,omitempty"`
	Direction   string  `json:"direction"`
	Points      []Point `json:"points"`
}

// Store keeps recent results in memory for the API. Readers (HTTP
// handlers) and the single writer (pipeline) are synchronised by an RWMutex.
type Store struct {
	mu        sync.RWMutex
	history   int
	kpis      []KPI
	points    map[string][]Point
	anomalies []Anomaly
	incidents map[string]Incident
}

// NewStore creates a store keeping history points per KPI.
func NewStore(kpis []KPI, history int) *Store {
	return &Store{history: max(history, 1), kpis: kpis, points: map[string][]Point{}, incidents: map[string]Incident{}}
}

// Apply records one bucket result.
func (s *Store) Apply(br BucketResult) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for name, p := range br.Points {
		pts := append(s.points[name], p)
		if over := len(pts) - s.history; over > 0 {
			pts = append(pts[:0:0], pts[over:]...)
		}
		s.points[name] = pts
	}
	s.anomalies = append(s.anomalies, br.Anomalies...)
	if over := len(s.anomalies) - maxAnomalies; over > 0 {
		s.anomalies = append(s.anomalies[:0:0], s.anomalies[over:]...)
	}
	for _, inc := range br.Incidents {
		s.incidents[inc.ID] = inc
	}
}

// SetKPIs replaces the KPI definitions after a config reload. History of
// KPIs that still exist is kept.
func (s *Store) SetKPIs(kpis []KPI) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.kpis = kpis
}

// KPIs returns every KPI with at most n recent points (n <= 0 means all).
func (s *Store) KPIs(n int) []KPISeries {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]KPISeries, 0, len(s.kpis))
	for _, k := range s.kpis {
		pts := s.points[k.Name]
		if n > 0 && len(pts) > n {
			pts = pts[len(pts)-n:]
		}
		out = append(out, KPISeries{Name: k.Name, Expr: k.Expr, Description: k.Description, Unit: k.Unit,
			Direction: string(k.Dir), Points: append([]Point{}, pts...)})
	}
	return out
}

// Anomalies returns at most limit anomalies, newest first.
func (s *Store) Anomalies(limit int) []Anomaly {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if limit <= 0 || limit > len(s.anomalies) {
		limit = len(s.anomalies)
	}
	out := make([]Anomaly, 0, limit)
	for i := len(s.anomalies) - 1; i >= 0 && len(out) < limit; i-- {
		out = append(out, s.anomalies[i])
	}
	return out
}

// Incidents returns all incidents: open first, then most recent first.
func (s *Store) Incidents() []Incident {
	s.mu.RLock()
	out := make([]Incident, 0, len(s.incidents))
	for _, inc := range s.incidents {
		out = append(out, inc)
	}
	s.mu.RUnlock()
	sort.Slice(out, func(i, j int) bool {
		oi, oj := out[i].Status == StatusOpen, out[j].Status == StatusOpen
		if oi != oj {
			return oi
		}
		if !out[i].Start.Equal(out[j].Start) {
			return out[i].Start.After(out[j].Start)
		}
		return out[i].ID > out[j].ID
	})
	return out
}

// --------------------------------------------------------------- pipeline

// Pipeline is the synchronous heart of KPI Pulse:
// windower → analyzer → incident tracker → store → hub.
// Its Ingest and Flush methods must be called from one goroutine; Store,
// Hub and Metrics are safe to read concurrently.
type Pipeline struct {
	Config  Config
	Store   *Store
	Hub     *Hub
	Metrics *Metrics
	// OnBucket, if set, is called after every analysed bucket (e.g. logging).
	OnBucket func(BucketResult)

	windower  *stream.Windower
	analyzer  *Analyzer
	incidents *IncidentTracker
}

// NewPipeline builds a pipeline from a configuration.
func NewPipeline(cfg Config) (*Pipeline, error) {
	an, err := NewAnalyzer(cfg)
	if err != nil {
		return nil, err
	}
	cfg = an.cfg // validated copy with defaults
	m := &Metrics{}
	return &Pipeline{
		Config:    cfg,
		Store:     NewStore(an.KPIs(), cfg.History),
		Hub:       NewHub(&m.StreamDropped),
		Metrics:   m,
		windower:  stream.NewWindower(cfg.Bucket.D(), cfg.AllowedLateness.D()),
		analyzer:  an,
		incidents: NewIncidentTracker(cfg.IncidentGap, cfg.MinIncidentBuckets),
	}, nil
}

// Ingest validates one event, adds it to its window and analyses any
// windows that closed as a result.
func (p *Pipeline) Ingest(e stream.Event) error {
	if err := e.Validate(); err != nil {
		p.Metrics.EventsRejected.Add(1)
		return err
	}
	closed, added := p.windower.Add(e)
	if !added {
		p.Metrics.EventsLate.Add(1)
	} else {
		p.Metrics.EventsIngested.Add(1)
	}
	for _, w := range closed {
		p.process(w)
	}
	return nil
}

// Flush analyses every open window and closes open incidents. Use it at
// the end of a replay or on shutdown.
func (p *Pipeline) Flush() {
	for _, w := range p.windower.Flush() {
		p.process(w)
	}
	if closed := p.incidents.Flush(); len(closed) > 0 {
		br := BucketResult{Points: map[string]Point{}, Anomalies: []Anomaly{}, Incidents: closed}
		p.Store.Apply(br)
		p.publish(br)
	}
}

// Reconfigure applies a new configuration (see Analyzer.Reconfigure). Like
// Ingest it must be called from the pipeline goroutine.
func (p *Pipeline) Reconfigure(cfg Config) error {
	if err := p.analyzer.Reconfigure(cfg); err != nil {
		return err
	}
	p.Config = p.analyzer.Config()
	p.Store.SetKPIs(p.analyzer.KPIs())
	return nil
}

func (p *Pipeline) process(w *stream.Window) {
	defer p.windower.Recycle(w) // the analyzer keeps no references to w
	br := p.analyzer.Process(w)
	br.Incidents = p.incidents.Observe(w.End, br.Anomalies)
	for _, inc := range br.Incidents {
		if inc.Status == StatusOpen && inc.Buckets == 1 {
			p.Metrics.Incidents.Add(1)
		}
	}
	p.Metrics.Windows.Add(1)
	p.Metrics.Anomalies.Add(int64(len(br.Anomalies)))
	p.Metrics.LastBucket.Store(w.Start.Unix())
	p.Store.Apply(br)
	p.publish(br)
	if p.OnBucket != nil {
		p.OnBucket(br)
	}
}

func (p *Pipeline) publish(br BucketResult) {
	if p.Hub.Subscribers() == 0 {
		return
	}
	b, err := json.Marshal(br)
	if err != nil {
		return // cannot happen: every float is a num.Float
	}
	p.Hub.Publish(Message{Event: "bucket", Data: b})
}

// ----------------------------------------------------------------- engine

// ErrBackpressure is returned by Engine.Ingest when the queue is full.
// Callers should retry later (HTTP 503 + Retry-After).
var ErrBackpressure = errors.New("engine: ingest queue is full")

// Engine runs a Pipeline on its own goroutine, fed by a bounded queue so
// that slow analysis never blocks HTTP handlers.
type Engine struct {
	*Pipeline
	queue chan stream.Event
}

// New creates an engine with a queue of the given capacity.
func New(cfg Config, queueSize int) (*Engine, error) {
	p, err := NewPipeline(cfg)
	if err != nil {
		return nil, err
	}
	return &Engine{Pipeline: p, queue: make(chan stream.Event, max(queueSize, 1))}, nil
}

// Ingest validates and enqueues an event without blocking. It returns
// ErrBackpressure when the queue is full.
func (e *Engine) Ingest(ev stream.Event) error {
	if err := ev.Validate(); err != nil {
		e.Metrics.EventsRejected.Add(1)
		return err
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

// Run processes events until ctx is cancelled, then drains the queue,
// flushes open windows and returns.
func (e *Engine) Run(ctx context.Context) error {
	for {
		select {
		case ev := <-e.queue:
			_ = e.Pipeline.Ingest(ev) // already validated
			e.Metrics.QueueLength.Store(int64(len(e.queue)))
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
