package summarize

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strings"
	"sync"
	"time"
)

// New picks the summarizer: Claude when apiKey is set, the template
// otherwise. It logs one info line saying which; the key itself is never
// logged.
func New(apiKey string, cfg ClaudeConfig, log *slog.Logger) Summarizer {
	if log == nil {
		log = slog.Default()
	}
	if apiKey == "" {
		log.Info("ai summaries off: ANTHROPIC_API_KEY is not set; incidents get template summaries")
		return TemplateSummarizer{Now: cfg.Now}
	}
	cfg.APIKey = apiKey
	cfg.Logger = log
	c := NewClaude(cfg)
	log.Info("ai summaries on", "model", c.cfg.Model, "effort", c.cfg.Effort, "max_calls_per_hour", c.cfg.MaxCallsPerHour)
	return c
}

// ServiceOptions configures a Service.
type ServiceOptions struct {
	Summarizer Summarizer // from New
	Workers    int        // AI calls in flight; default 2
	Queue      int        // waiting AI requests; default 64
	// Refresh is the least time between automatic AI summaries of one
	// incident while its facts keep changing; default 5m. Regenerate
	// ignores it.
	Refresh    time.Duration
	MaxEntries int // incidents remembered; default 1000
	// OnReady is called from a worker when an AI summary (or its template
	// fallback) is ready.
	OnReady func(incidentID string, s Summary)
	Logger  *slog.Logger
	Now     func() time.Time
}

// Service serves summaries without waiting on the network: it answers
// with the cached summary or the template at once and, when an AI
// summarizer is configured, asks for an AI summary in the background.
type Service struct {
	o        ServiceOptions
	ai       Summarizer // nil: template only
	model    string
	template TemplateSummarizer
	jobs     chan IncidentFacts
	ctx      context.Context
	cancel   context.CancelFunc
	wg       sync.WaitGroup

	mu      sync.Mutex
	entries map[string]*entry
}

type entry struct {
	summary  Summary   // last summary served, AI or template
	material string    // headline facts the last AI request described
	lastAI   time.Time // when an AI summary was last requested
	pending  bool
	lastSeen time.Time
}

// Errors from Regenerate.
var (
	ErrNoAI      = errors.New("ai summaries are off: ANTHROPIC_API_KEY is not set")
	ErrQueueFull = errors.New("summary queue is full; try again shortly")
	ErrPending   = errors.New("a summary for this incident is already being written")
)

// NewService starts the worker pool.
func NewService(o ServiceOptions) *Service {
	if o.Summarizer == nil {
		o.Summarizer = TemplateSummarizer{Now: o.Now}
	}
	if o.Workers <= 0 {
		o.Workers = 2
	}
	if o.Queue <= 0 {
		o.Queue = 64
	}
	if o.Refresh <= 0 {
		o.Refresh = 5 * time.Minute
	}
	if o.MaxEntries <= 0 {
		o.MaxEntries = 1000
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	s := &Service{o: o, template: TemplateSummarizer{Now: o.Now}, entries: map[string]*entry{}}
	if c, ok := o.Summarizer.(*ClaudeSummarizer); ok {
		s.ai, s.model = c, c.Model()
	}
	s.ctx, s.cancel = context.WithCancel(context.Background())
	s.jobs = make(chan IncidentFacts, o.Queue)
	if s.ai != nil {
		for i := 0; i < o.Workers; i++ {
			s.wg.Add(1)
			go s.worker()
		}
	}
	return s
}

// AIEnabled reports whether AI summaries are configured.
func (s *Service) AIEnabled() bool { return s.ai != nil }

// Model is the AI model id, or "" when AI summaries are off.
func (s *Service) Model() string { return s.model }

// Summary returns the best summary available now and whether an AI
// summary is on its way.
func (s *Service) Summary(f IncidentFacts) (Summary, bool) {
	hash := f.Hash()
	now := s.o.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.entries[f.IncidentID]
	if e == nil {
		e = &entry{lastSeen: now}
		s.entries[f.IncidentID] = e
		s.evict()
	}
	e.lastSeen = now
	if e.summary.FactsHash == hash {
		return e.summary, e.pending
	}
	// A new headline (other metric or segment, or a status change) is
	// worth a fresh summary at once; smaller changes wait for Refresh.
	changed := e.material != "" && e.material != material(f)
	if s.ai != nil && !e.pending && (e.lastAI.IsZero() || changed || now.Sub(e.lastAI) >= s.o.Refresh) {
		s.enqueue(e, f, now)
	}
	// Within the refresh window an AI summary of slightly older facts is
	// still the better read; otherwise the template of the current facts.
	if e.summary.Source == SourceClaude {
		return e.summary, e.pending
	}
	t, _ := s.template.Summarize(context.Background(), f)
	e.summary = t
	return t, e.pending
}

// Peek returns the best summary available now without asking for an AI
// summary: the cached one if any, else the template.
func (s *Service) Peek(f IncidentFacts) Summary {
	s.mu.Lock()
	e := s.entries[f.IncidentID]
	var cached Summary
	if e != nil && (e.summary.FactsHash == f.Hash() || e.summary.Source == SourceClaude) {
		cached = e.summary
	}
	s.mu.Unlock()
	if cached.Source != "" {
		return cached
	}
	t, _ := s.template.Summarize(context.Background(), f)
	return t
}

// Remaining is the AI calls left this hour, or -1 when unlimited or off.
func (s *Service) Remaining() int {
	if c, ok := s.ai.(*ClaudeSummarizer); ok {
		return c.Remaining()
	}
	return -1
}

// Regenerate asks for a fresh AI summary now.
func (s *Service) Regenerate(f IncidentFacts) error {
	if s.ai == nil {
		return ErrNoAI
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.entries[f.IncidentID]
	if e == nil {
		e = &entry{lastSeen: s.o.Now()}
		s.entries[f.IncidentID] = e
		s.evict()
	}
	if e.pending {
		return ErrPending
	}
	if !s.enqueue(e, f, s.o.Now()) {
		return ErrQueueFull
	}
	return nil
}

// enqueue must be called with mu held.
func (s *Service) enqueue(e *entry, f IncidentFacts, now time.Time) bool {
	select {
	case s.jobs <- f:
		e.pending, e.lastAI, e.material = true, now, material(f)
		return true
	default:
		s.o.Logger.Warn("summary queue full; keeping the template", "incident", f.IncidentID)
		return false
	}
}

func (s *Service) worker() {
	defer s.wg.Done()
	for {
		select {
		case <-s.ctx.Done():
			return
		case f := <-s.jobs:
			sum, err := s.ai.Summarize(s.ctx, f)
			if err != nil { // Claude falls back itself; be safe anyway
				sum, _ = s.template.Summarize(s.ctx, f)
			}
			s.mu.Lock()
			if e := s.entries[f.IncidentID]; e != nil {
				e.pending = false
				e.summary = sum
			}
			s.mu.Unlock()
			if s.o.OnReady != nil && s.ctx.Err() == nil {
				s.o.OnReady(f.IncidentID, sum)
			}
		}
	}
}

// evict drops the least recently seen incidents; mu held.
func (s *Service) evict() {
	for len(s.entries) > s.o.MaxEntries {
		var oldest string
		var at time.Time
		for id, e := range s.entries {
			if !e.pending && (oldest == "" || e.lastSeen.Before(at)) {
				oldest, at = id, e.lastSeen
			}
		}
		if oldest == "" {
			return
		}
		delete(s.entries, oldest)
	}
}

// material is what makes a summary's headline: the explained metric and
// direction, the segment it points to, severity, status, and the size of
// the change to within a factor of two (so 160% -> 400% is new, 160% ->
// 170% is not).
func material(f IncidentFacts) string {
	size := int(math.Log2(math.Abs(f.DeviationPct) + 1))
	return fmt.Sprintf("%s|%s|%s|%s|%s|%d", f.Metric, f.Direction, strings.Join(f.DrillDown, ","), f.Severity, f.Status, size)
}

// Close stops the workers; calls in flight are cancelled.
func (s *Service) Close() {
	s.cancel()
	s.wg.Wait()
}
