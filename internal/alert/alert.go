// Package alert decides which incident changes notify whom, suppresses
// duplicates, and delivers notifications to webhooks (generic JSON or
// Slack-compatible) with retries. Delivery is asynchronous: the pipeline
// submits alerts without blocking, and a dispatcher goroutine sends them.
package alert

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"math/rand"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ritzjosh08-wq/kpipulse/internal/model"
)

// Alert events.
const (
	// EventOpened fires once an incident is confirmed (min_incident_buckets).
	EventOpened = "opened"
	// EventEscalated fires when an incident's severity rises.
	EventEscalated = "escalated"
	// EventResolved fires when a confirmed incident ends.
	EventResolved = "resolved"
)

// Alert is one notification about an incident.
type Alert struct {
	Event    string         `json:"event"`
	Incident model.Incident `json:"incident"`
	Owner    string         `json:"owner,omitempty"`
	Tags     []string       `json:"tags,omitempty"`
	URL      string         `json:"url,omitempty"` // link to the incident in the dashboard
}

// key identifies an alert for deduplication.
func (a Alert) key() string { return a.Incident.ID + "|" + a.Event + "|" + a.Incident.Severity }

// QuietHours mutes non-critical alerts during a daily window such as
// 22:00–07:00 (the window may wrap midnight) in a time zone.
type QuietHours struct {
	Start    string `json:"start"`              // "22:00"
	End      string `json:"end"`                // "07:00"
	Timezone string `json:"timezone,omitempty"` // IANA name; default UTC
}

// Contains reports whether t falls inside the quiet window.
func (q QuietHours) Contains(t time.Time) (bool, error) {
	start, err := clock(q.Start)
	if err != nil {
		return false, err
	}
	end, err := clock(q.End)
	if err != nil {
		return false, err
	}
	loc := time.UTC
	if q.Timezone != "" {
		if loc, err = time.LoadLocation(q.Timezone); err != nil {
			return false, fmt.Errorf("quiet hours timezone: %w", err)
		}
	}
	lt := t.In(loc)
	now := lt.Hour()*60 + lt.Minute()
	if start <= end {
		return now >= start && now < end, nil
	}
	return now >= start || now < end, nil
}

func clock(s string) (int, error) {
	t, err := time.Parse("15:04", s)
	if err != nil {
		return 0, fmt.Errorf("invalid clock time %q (want HH:MM): %w", s, err)
	}
	return t.Hour()*60 + t.Minute(), nil
}

// Rule routes matching alerts to a notifier.
type Rule struct {
	Name        string      `json:"name"`
	Notifier    string      `json:"notifier"`               // name of a registered notifier
	MinSeverity string      `json:"min_severity,omitempty"` // minor | major | critical
	Tags        []string    `json:"tags,omitempty"`         // KPI must carry one of these
	Events      []string    `json:"events,omitempty"`       // default: all events
	QuietHours  *QuietHours `json:"quiet_hours,omitempty"`  // critical alerts ignore quiet hours
}

// Matches reports whether the rule applies to a at time now.
func (r Rule) Matches(a Alert, now time.Time) bool {
	if model.SeverityRank(a.Incident.Severity) < model.SeverityRank(r.MinSeverity) {
		return false
	}
	if len(r.Events) > 0 && !contains(r.Events, a.Event) {
		return false
	}
	if len(r.Tags) > 0 {
		hit := false
		for _, t := range a.Tags {
			hit = hit || contains(r.Tags, t)
		}
		if !hit {
			return false
		}
	}
	if r.QuietHours != nil && a.Incident.Severity != "critical" {
		if quiet, err := r.QuietHours.Contains(now); err == nil && quiet {
			return false
		}
	}
	return true
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// Notifier delivers alerts somewhere.
type Notifier interface {
	Name() string
	Notify(ctx context.Context, a Alert) error
}

// ------------------------------------------------------------ dispatcher

// Stats counts dispatcher outcomes.
type Stats struct {
	Sent       atomic.Int64
	Failed     atomic.Int64
	Suppressed atomic.Int64 // duplicates and quiet hours
	Dropped    atomic.Int64 // queue full
}

// Options configure a Dispatcher.
type Options struct {
	DedupTTL  time.Duration // identical alerts within this window are sent once; default 30m
	QueueSize int           // default 256
	Timeout   time.Duration // per notification, including retries; default 30s
	Logger    *slog.Logger
	Now       func() time.Time // for tests
}

type job struct {
	n Notifier
	a Alert
}

// Dispatcher matches alerts to rules, deduplicates and delivers them.
type Dispatcher struct {
	rules     []Rule
	notifiers map[string]Notifier
	opts      Options
	log       *slog.Logger
	queue     chan job
	Stats     Stats

	mu   sync.Mutex
	seen map[string]time.Time // dedup key → last sent
}

// NewDispatcher validates rules against the notifiers.
func NewDispatcher(rules []Rule, notifiers []Notifier, o Options) (*Dispatcher, error) {
	if o.DedupTTL <= 0 {
		o.DedupTTL = 30 * time.Minute
	}
	if o.QueueSize <= 0 {
		o.QueueSize = 256
	}
	if o.Timeout <= 0 {
		o.Timeout = 30 * time.Second
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Logger == nil {
		o.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	d := &Dispatcher{rules: rules, notifiers: map[string]Notifier{}, opts: o, log: o.Logger,
		queue: make(chan job, o.QueueSize), seen: map[string]time.Time{}}
	for _, n := range notifiers {
		d.notifiers[n.Name()] = n
	}
	var errs []error
	for _, r := range rules {
		if _, ok := d.notifiers[r.Notifier]; !ok {
			errs = append(errs, fmt.Errorf("rule %q: unknown notifier %q", r.Name, r.Notifier))
		}
		if r.QuietHours != nil {
			if _, err := r.QuietHours.Contains(time.Time{}); err != nil {
				errs = append(errs, fmt.Errorf("rule %q: %w", r.Name, err))
			}
		}
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return d, nil
}

// Submit routes an alert without blocking. It returns how many deliveries
// were queued.
func (d *Dispatcher) Submit(a Alert) int {
	now := d.opts.Now()
	d.mu.Lock()
	if last, ok := d.seen[a.key()]; ok && now.Sub(last) < d.opts.DedupTTL {
		d.mu.Unlock()
		d.Stats.Suppressed.Add(1)
		return 0
	}
	d.seen[a.key()] = now
	for k, t := range d.seen { // keep the dedup map bounded
		if now.Sub(t) >= d.opts.DedupTTL {
			delete(d.seen, k)
		}
	}
	d.mu.Unlock()

	queued := 0
	sent := map[string]bool{}
	for _, r := range d.rules {
		if sent[r.Notifier] {
			continue
		}
		if !r.Matches(a, now) {
			continue
		}
		sent[r.Notifier] = true
		select {
		case d.queue <- job{n: d.notifiers[r.Notifier], a: a}:
			queued++
		default:
			d.Stats.Dropped.Add(1)
		}
	}
	if queued == 0 && len(sent) == 0 {
		d.Stats.Suppressed.Add(1)
	}
	return queued
}

// Run delivers queued alerts until ctx is done, then drains what is left
// with a short grace period.
func (d *Dispatcher) Run(ctx context.Context) {
	for {
		select {
		case j := <-d.queue:
			d.deliver(ctx, j)
		case <-ctx.Done():
			grace, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			for {
				select {
				case j := <-d.queue:
					d.deliver(grace, j)
				default:
					return
				}
			}
		}
	}
}

func (d *Dispatcher) deliver(ctx context.Context, j job) {
	ctx, cancel := context.WithTimeout(ctx, d.opts.Timeout)
	defer cancel()
	if err := j.n.Notify(ctx, j.a); err != nil {
		d.Stats.Failed.Add(1)
		d.log.Error("alert delivery failed", "notifier", j.n.Name(), "incident", j.a.Incident.ID, "err", err)
		return
	}
	d.Stats.Sent.Add(1)
	d.log.Info("alert sent", "notifier", j.n.Name(), "incident", j.a.Incident.ID, "event", j.a.Event)
}

// --------------------------------------------------------------- webhook

// Webhook posts alerts as JSON. With Format "slack" the body is a Slack
// incoming-webhook message; otherwise it is the Alert itself.
type Webhook struct {
	ID         string
	URL        string
	Format     string // "json" (default) or "slack"
	Client     *http.Client
	MaxRetries int           // default 4
	BaseDelay  time.Duration // first retry delay, doubled each time; default 500ms
}

// Name implements Notifier.
func (w *Webhook) Name() string { return w.ID }

// Notify implements Notifier. 5xx, 429 and network errors are retried with
// exponential backoff and full jitter; other 4xx responses are not.
func (w *Webhook) Notify(ctx context.Context, a Alert) error {
	body, err := w.body(a)
	if err != nil {
		return err
	}
	client := w.Client
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	retries := w.MaxRetries
	if retries <= 0 {
		retries = 4
	}
	delay := w.BaseDelay
	if delay <= 0 {
		delay = 500 * time.Millisecond
	}
	var last error
	for attempt := 0; attempt <= retries; attempt++ {
		if attempt > 0 {
			// Full jitter: sleep a random time in [0, base·2^attempt).
			backoff := time.Duration(rand.Int63n(int64(float64(delay) * math.Pow(2, float64(attempt-1)))))
			select {
			case <-ctx.Done():
				return fmt.Errorf("webhook %s: %w (last error: %v)", w.ID, ctx.Err(), last)
			case <-time.After(backoff):
			}
		}
		retry, err := w.post(ctx, client, body)
		if err == nil {
			return nil
		}
		last = err
		if !retry {
			break
		}
	}
	return fmt.Errorf("webhook %s: %w", w.ID, last)
}

func (w *Webhook) post(ctx context.Context, client *http.Client, body []byte) (retry bool, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, w.URL, bytes.NewReader(body))
	if err != nil {
		return false, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "kpipulse-alerts")
	resp, err := client.Do(req)
	if err != nil {
		return true, err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	resp.Body.Close()
	switch {
	case resp.StatusCode < 300:
		return false, nil
	case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500:
		return true, fmt.Errorf("status %d", resp.StatusCode)
	default:
		return false, fmt.Errorf("status %d (not retried)", resp.StatusCode)
	}
}

func (w *Webhook) body(a Alert) ([]byte, error) {
	if w.Format != "slack" {
		return json.Marshal(a)
	}
	return json.Marshal(map[string]string{"text": SlackText(a)})
}

// SlackText renders an alert as a Slack mrkdwn message.
func SlackText(a Alert) string {
	inc := a.Incident
	icon := map[string]string{EventOpened: ":rotating_light:", EventEscalated: ":arrow_double_up:", EventResolved: ":white_check_mark:"}[a.Event]
	var b strings.Builder
	fmt.Fprintf(&b, "%s *%s* %s — %s %s (%s)", icon, strings.ToUpper(inc.Severity), inc.ID, inc.KPI, inc.Direction, a.Event)
	if inc.TopCause != "" {
		fmt.Fprintf(&b, "\nCause: %s", inc.TopCause)
	}
	if inc.ImpactMeasure != "" && inc.Impact.Valid() {
		fmt.Fprintf(&b, "\nImpact: %+.0f %s", float64(inc.Impact), inc.ImpactMeasure)
	}
	if a.Owner != "" {
		fmt.Fprintf(&b, "\nOwner: %s", a.Owner)
	}
	if a.URL != "" {
		fmt.Fprintf(&b, "\n<%s|Open in KPI Pulse>", a.URL)
	}
	return b.String()
}

// ------------------------------------------------------------------ fake

// Fake records alerts in memory; it can be told to fail. For tests.
type Fake struct {
	ID   string
	Fail error

	mu     sync.Mutex
	alerts []Alert
}

// Name implements Notifier.
func (f *Fake) Name() string { return f.ID }

// Notify implements Notifier.
func (f *Fake) Notify(_ context.Context, a Alert) error {
	if f.Fail != nil {
		return f.Fail
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.alerts = append(f.alerts, a)
	return nil
}

// Alerts returns a copy of the alerts received.
func (f *Fake) Alerts() []Alert {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]Alert(nil), f.alerts...)
}
