package alert

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand"
	"net/http"
	"sync"
	"sync/atomic"
	"time"
)

// Sink delivers notifications somewhere.
type Sink interface {
	Name() string
	Send(ctx context.Context, n Notification) error
}

// LogSink writes notifications as structured slog records.
type LogSink struct{ Log *slog.Logger }

// Name implements Sink.
func (s LogSink) Name() string { return "log" }

// Send implements Sink.
func (s LogSink) Send(_ context.Context, n Notification) error {
	lvl := slog.LevelWarn
	if n.Kind == KindResolved {
		lvl = slog.LevelInfo
	}
	attrs := []any{"incident", n.Incident.ID, "kind", n.Kind, "rule", n.Rule, "severity", n.Incident.Severity.String(), "metrics", n.Incident.Metrics}
	if rc := n.Incident.RootCause; rc != nil {
		attrs = append(attrs, "top_segment", rc.TopSegment())
	}
	s.Log.Log(context.Background(), lvl, n.Text, attrs...)
	return nil
}

// FuncSink adapts a function, e.g. the in-app feed that publishes to SSE.
type FuncSink struct {
	SinkName string
	Fn       func(Notification)
}

// Name implements Sink.
func (s FuncSink) Name() string { return s.SinkName }

// Send implements Sink.
func (s FuncSink) Send(_ context.Context, n Notification) error { s.Fn(n); return nil }

// WebhookSink POSTs the notification as JSON. Failed attempts (network
// errors, 429 and 5xx) are retried with exponential backoff and full
// jitter; other 4xx are permanent.
type WebhookSink struct {
	SinkName   string
	URL        string
	Client     *http.Client
	MaxRetries int
	Format     string        // "json" (default) or "slack"
	BaseDelay  time.Duration // default 500ms
	MaxDelay   time.Duration // default 30s
	sleep      func(context.Context, time.Duration) error
}

// Name implements Sink.
func (s *WebhookSink) Name() string {
	if s.SinkName != "" {
		return s.SinkName
	}
	return "webhook"
}

// errPermanent marks a failure that retrying cannot fix.
type errPermanent struct{ error }

// Send implements Sink.
func (s *WebhookSink) Send(ctx context.Context, n Notification) error {
	var body []byte
	var err error
	if s.Format == "slack" {
		body, err = SlackPayload(n)
	} else {
		body, err = json.Marshal(n)
	}
	if err != nil {
		return err
	}
	client := s.Client
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	base, maxD := s.BaseDelay, s.MaxDelay
	if base <= 0 {
		base = 500 * time.Millisecond
	}
	if maxD <= 0 {
		maxD = 30 * time.Second
	}
	sleep := s.sleep
	if sleep == nil {
		sleep = sleepCtx
	}
	var last error
	for attempt := 0; attempt <= s.MaxRetries; attempt++ {
		if attempt > 0 {
			backoff := min(base<<(attempt-1), maxD)
			if err := sleep(ctx, time.Duration(rand.Int63n(int64(backoff)+1))); err != nil {
				return err
			}
		}
		last = s.post(ctx, client, body)
		var perm errPermanent
		if last == nil || errors.As(last, &perm) {
			return last
		}
	}
	return fmt.Errorf("webhook %s: giving up after %d attempts: %w", s.Name(), s.MaxRetries+1, last)
}

func (s *WebhookSink) post(ctx context.Context, client *http.Client, body []byte) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.URL, bytes.NewReader(body))
	if err != nil {
		return errPermanent{err}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "kpipulse-alert/1")
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	resp.Body.Close()
	switch {
	case resp.StatusCode < 300:
		return nil
	case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500:
		return fmt.Errorf("webhook %s: %s", s.Name(), resp.Status)
	}
	return errPermanent{fmt.Errorf("webhook %s: %s", s.Name(), resp.Status)}
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// DispatcherStats counts deliveries per dispatcher.
type DispatcherStats struct {
	Sent    atomic.Uint64
	Failed  atomic.Uint64
	Dropped atomic.Uint64 // queue full
}

// Dispatcher fans notifications out to sinks. Each sink has its own
// bounded queue and goroutine, so one slow sink delays neither detection
// nor the other sinks. Send never blocks.
type Dispatcher struct {
	Stats  DispatcherStats
	log    *slog.Logger
	queues []chan Notification
	sinks  []Sink
	wg     sync.WaitGroup
	mu     sync.RWMutex
	closed bool
	ctx    context.Context
	cancel context.CancelFunc
}

// NewDispatcher starts one worker per sink with a queue of size queue.
func NewDispatcher(sinks []Sink, queue int, log *slog.Logger) *Dispatcher {
	if queue < 1 {
		queue = 256
	}
	if log == nil {
		log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	ctx, cancel := context.WithCancel(context.Background())
	d := &Dispatcher{log: log, sinks: sinks, ctx: ctx, cancel: cancel}
	for _, s := range sinks {
		q := make(chan Notification, queue)
		d.queues = append(d.queues, q)
		d.wg.Add(1)
		go d.worker(s, q)
	}
	return d
}

func (d *Dispatcher) worker(s Sink, q chan Notification) {
	defer d.wg.Done()
	for n := range q {
		if err := s.Send(d.ctx, n); err != nil {
			d.Stats.Failed.Add(1)
			d.log.Warn("alert delivery failed", "sink", s.Name(), "incident", n.Incident.ID, "err", err)
			continue
		}
		d.Stats.Sent.Add(1)
	}
}

// Send queues n for every sink without blocking.
func (d *Dispatcher) Send(n Notification) {
	d.mu.RLock()
	defer d.mu.RUnlock()
	if d.closed {
		return
	}
	for i, q := range d.queues {
		select {
		case q <- n:
		default:
			d.Stats.Dropped.Add(1)
			d.log.Warn("alert queue full; notification dropped", "sink", d.sinks[i].Name(), "incident", n.Incident.ID)
		}
	}
}

// Close stops accepting notifications and waits for queued ones to be
// delivered, until ctx ends; then in-flight retries are cancelled.
func (d *Dispatcher) Close(ctx context.Context) error {
	d.mu.Lock()
	if !d.closed {
		d.closed = true
		for _, q := range d.queues {
			close(q)
		}
	}
	d.mu.Unlock()
	done := make(chan struct{})
	go func() { d.wg.Wait(); close(done) }()
	select {
	case <-done:
		d.cancel()
		return nil
	case <-ctx.Done():
		d.cancel()
		<-done
		return ctx.Err()
	}
}
