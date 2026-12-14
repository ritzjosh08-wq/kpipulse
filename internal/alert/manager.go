// Package alert turns anomalies into incidents and notifications.
//
//   - Grouping: an anomaly joins the active incident whose time span it
//     overlaps (any metric), so a payment outage that moves revenue, orders
//     and checkout_errors at once is one incident, not three.
//   - Lifecycle: open -> acknowledged -> resolved. An incident resolves
//     automatically once all its metrics have been quiet for resolve_after
//     buckets; a later anomaly opens a new one.
//   - Rules decide which incidents notify: metric glob, minimum severity,
//     "for" (consecutive anomalous buckets) and a cooldown.
//   - Dedup: a notification is suppressed if the same incident or the same
//     fingerprint (metric + detector + top root-cause segment) was notified
//     within the rule's cooldown. Escalation to a higher severity always
//     notifies.
//   - Sinks run asynchronously behind bounded queues (see Dispatcher), so a
//     slow webhook never blocks detection.
package alert

import (
	"errors"
	"fmt"
	"math"
	"path"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ritzjosh08-wq/kpipulse/internal/config"
	"github.com/ritzjosh08-wq/kpipulse/internal/model"
	"github.com/ritzjosh08-wq/kpipulse/internal/summarize"
)

// ErrNotFound is returned for an unknown incident ID.
var ErrNotFound = errors.New("incident not found")

// ErrResolved is returned when acknowledging a resolved incident.
var ErrResolved = errors.New("incident already resolved")

// MaxAnomaliesPerIncident caps the anomalies kept in one incident; the
// incident's End and timeline keep advancing beyond it.
const MaxAnomaliesPerIncident = 200

// Event kinds passed to OnChange and to notifications.
const (
	KindOpened       = "opened"
	KindUpdated      = "updated"
	KindEscalated    = "escalated"
	KindAcknowledged = "acknowledged"
	KindResolved     = "resolved"
)

// Notification is what sinks receive.
type Notification struct {
	Kind     string         `json:"kind"` // opened, escalated, resolved
	Rule     string         `json:"rule"`
	Incident model.Incident `json:"incident"`
	Text     string         `json:"text"`
	SentAt   time.Time      `json:"sent_at"`
	// Summary is the incident summary at send time (AI or template).
	Summary *summarize.Summary `json:"summary,omitempty"`
	// Link opens the incident in the dashboard, when a public URL is set.
	Link string `json:"link,omitempty"`
}

// Options configure a Manager.
type Options struct {
	Step     time.Duration                        // bucket width
	OnChange func(kind string, in model.Incident) // incident changed (called with the lock released)
	Notify   func(Notification)                   // hands notifications to sinks (e.g. Dispatcher.Send)
	Now      func() time.Time
	// MaxIncidents bounds memory: once more are kept, the oldest resolved
	// incidents are dropped. 0 means unlimited.
	MaxIncidents int
}

// Manager owns incidents. It is safe for concurrent use: the pipeline sink
// calls Observe, HTTP handlers call Ack and the queries.
type Manager struct {
	mu         sync.Mutex
	cfg        config.AlertConfig
	opts       Options
	seq        int
	incidents  map[string]*model.Incident
	order      []string             // incident IDs, oldest first
	runs       map[string]int       // metric -> consecutive anomalous buckets
	lastSeen   map[string]time.Time // metric -> latest bucket observed
	lastAnom   map[string]time.Time // metric -> latest anomalous bucket
	notified   map[string]time.Time // "rule|incident" and "rule|fp:<fingerprint>" -> last notification
	sentSev    map[string]model.Severity
	Suppressed int // notifications dropped by dedup or cooldown
}

// NewManager returns a manager for cfg.
func NewManager(cfg config.AlertConfig, opts Options) *Manager {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Step <= 0 {
		opts.Step = time.Minute
	}
	return &Manager{cfg: cfg, opts: opts, incidents: map[string]*model.Incident{}, runs: map[string]int{},
		lastSeen: map[string]time.Time{}, lastAnom: map[string]time.Time{}, notified: map[string]time.Time{}, sentSev: map[string]model.Severity{}}
}

// Fingerprint identifies "the same problem": metric + detector + top
// root-cause segment. The detector part is the first voter in a fixed
// priority so an ensemble vote of "ewma+seasonal" and "seasonal" match.
func Fingerprint(a model.Anomaly, rc *model.RootCauseReport) string {
	det := a.Detector
	for _, d := range []string{config.DetectorSeasonal, config.DetectorEWMA, config.DetectorRobustZ, config.DetectorCUSUM} {
		if strings.Contains(a.Detector, d) {
			det = d
			break
		}
	}
	return a.Metric + "|" + det + "|" + rc.TopSegment()
}

type change struct {
	kind string
	in   model.Incident
}

// Observe is called for every closed bucket of every metric, in event-time
// order per metric. a is nil for a normal bucket. rc is the root-cause
// report of the anomaly (may be nil). It returns the incident the anomaly
// joined, if any.
func (m *Manager) Observe(metric string, ts time.Time, a *model.Anomaly, rc *model.RootCauseReport) *model.Incident {
	m.mu.Lock()
	var changes []change
	var notes []Notification
	if ts.After(m.lastSeen[metric]) {
		m.lastSeen[metric] = ts
	}
	var joined *model.Incident
	if a == nil {
		m.runs[metric] = 0
	} else {
		m.runs[metric]++
		m.lastAnom[metric] = ts
		joined, changes = m.attach(metric, ts, a, rc)
		notes = m.evaluateRules(joined, metric)
	}
	changes = append(changes, m.resolveQuiet()...)
	var out *model.Incident
	if joined != nil {
		c := clone(joined)
		out = &c
	}
	for _, c := range changes {
		if c.kind == KindResolved {
			notes = append(notes, m.resolutionNotes(c.in)...)
		}
	}
	m.mu.Unlock()
	m.emit(changes, notes)
	return out
}

func (m *Manager) emit(changes []change, notes []Notification) {
	if m.opts.OnChange != nil {
		for _, c := range changes {
			m.opts.OnChange(c.kind, c.in)
		}
	}
	if m.opts.Notify != nil {
		for _, n := range notes {
			m.opts.Notify(n)
		}
	}
}

// attach adds the anomaly to an overlapping active incident or opens one.
func (m *Manager) attach(metric string, ts time.Time, a *model.Anomaly, rc *model.RootCauseReport) (*model.Incident, []change) {
	gap := time.Duration(m.cfg.ResolveAfter) * m.opts.Step
	var in *model.Incident
	for i := len(m.order) - 1; i >= 0; i-- {
		c := m.incidents[m.order[i]]
		if c.Active() && !ts.Before(c.Start.Add(-gap)) && !ts.After(c.End.Add(gap)) {
			in = c
			break
		}
	}
	a.ID = fmt.Sprintf("%s@%d", metric, ts.Unix())
	kind := KindUpdated
	if in == nil {
		m.seq++
		in = &model.Incident{ID: fmt.Sprintf("INC-%04d", m.seq), State: model.StateOpen, Start: ts, End: ts,
			Severity: a.Severity, Fingerprint: Fingerprint(*a, rc)}
		m.incidents[in.ID] = in
		m.order = append(m.order, in.ID)
		in.Timeline = append(in.Timeline, model.TimelineEntry{TS: ts, Kind: KindOpened, Message: describe(a)})
		kind = KindOpened
		m.trim()
	} else {
		in.Timeline = append(in.Timeline, model.TimelineEntry{TS: ts, Kind: "anomaly", Message: describe(a)})
	}
	if len(in.Timeline) > 2*MaxAnomaliesPerIncident {
		in.Timeline = append(in.Timeline[:1], in.Timeline[len(in.Timeline)-MaxAnomaliesPerIncident:]...)
	}
	a.IncidentID = in.ID
	if ts.After(in.End) {
		in.End = ts
	}
	if ts.Before(in.Start) {
		in.Start = ts
	}
	if !in.HasMetric(metric) {
		in.Metrics = append(in.Metrics, metric)
	}
	if len(in.Anomalies) < MaxAnomaliesPerIncident {
		in.Anomalies = append(in.Anomalies, *a)
	}
	if a.Severity > in.Severity {
		in.Severity = a.Severity
		in.Timeline = append(in.Timeline, model.TimelineEntry{TS: ts, Kind: KindEscalated, Message: "severity raised to " + a.Severity.String()})
		if kind != KindOpened {
			kind = KindEscalated
		}
	}
	// The headline root cause is the most explanatory report seen so far
	// (a dimensional breakdown beats none; correlations add to it), and
	// among equally explanatory ones the most pronounced change: the
	// first bucket of an incident is often only partly affected.
	if rc != nil && (in.RootCause == nil || better(rc, in.RootCause)) {
		in.RootCause = rc
		in.Fingerprint = Fingerprint(*a, rc)
	}
	return in, []change{{kind, clone(in)}}
}

// better reports whether a should replace b as an incident's headline.
func better(a, b *model.RootCauseReport) bool {
	if ea, eb := explains(a), explains(b); ea != eb {
		return ea > eb
	}
	return relChange(a) > relChange(b)
}

// relChange is |actual-expected| / |expected| (0 when undefined).
func relChange(rc *model.RootCauseReport) float64 {
	if rc.Expected == 0 || math.IsNaN(rc.Delta) || math.IsNaN(rc.Expected) {
		return 0
	}
	return math.Abs(rc.Delta / rc.Expected)
}

// explains ranks how much a report explains: 2 for a dimensional path, 1
// for correlated metrics.
func explains(rc *model.RootCauseReport) int {
	n := 0
	if len(rc.TopPath) > 0 {
		n += 2
	}
	if len(rc.Correlations) > 0 {
		n++
	}
	return n
}

func describe(a *model.Anomaly) string {
	return fmt.Sprintf("%s %s: %.4g vs %.4g expected (score %+.1f, %s, %s)", a.Metric, a.Direction(), a.Value, a.Expected, a.Score, a.Detector, a.Severity)
}

// evaluateRules returns the notifications the matching rules allow.
func (m *Manager) evaluateRules(in *model.Incident, metric string) []Notification {
	now := m.opts.Now()
	var out []Notification
	for _, r := range m.cfg.Rules {
		if ok, _ := path.Match(r.Metric, metric); !ok {
			continue
		}
		if in.Severity < r.MinSeverity || m.runs[metric] < r.For {
			continue
		}
		incKey := r.Name + "|" + in.ID
		fpKey := r.Name + "|fp:" + in.Fingerprint
		prevSev, sentBefore := m.sentSev[incKey]
		kind := KindOpened
		switch {
		case sentBefore && in.Severity > prevSev:
			kind = KindEscalated // always notify
		case m.recent(incKey, r.Cooldown.D(), now) || m.recent(fpKey, r.Cooldown.D(), now):
			m.Suppressed++
			continue
		case sentBefore:
			kind = KindUpdated
		}
		m.notified[incKey], m.notified[fpKey] = now, now
		m.sentSev[incKey] = in.Severity
		in.Timeline = append(in.Timeline, model.TimelineEntry{TS: m.stamp(), Kind: "alert", Message: fmt.Sprintf("notified via rule %q (%s)", r.Name, kind)})
		out = append(out, Notification{Kind: kind, Rule: r.Name, Incident: clone(in), Text: Text(kind, in), SentAt: now})
	}
	return out
}

// stamp is the time for timeline entries: the wall clock, or the newest
// data time when data runs ahead of it (a compressed demo clock or a
// replay), so an incident's timeline stays in order. Callers hold m.mu.
func (m *Manager) stamp() time.Time {
	t := m.opts.Now()
	for _, seen := range m.lastSeen {
		if seen.After(t) {
			t = seen
		}
	}
	return t
}

func (m *Manager) recent(key string, cooldown time.Duration, now time.Time) bool {
	t, ok := m.notified[key]
	return ok && now.Sub(t) < cooldown
}

// resolutionNotes tells the rules that notified about an incident that it
// resolved.
func (m *Manager) resolutionNotes(in model.Incident) []Notification {
	var out []Notification
	for _, r := range m.cfg.Rules {
		if _, sent := m.sentSev[r.Name+"|"+in.ID]; sent {
			out = append(out, Notification{Kind: KindResolved, Rule: r.Name, Incident: in, Text: Text(KindResolved, &in), SentAt: m.opts.Now()})
		}
	}
	return out
}

// resolveQuiet resolves active incidents whose metrics have all been quiet
// for resolve_after buckets.
func (m *Manager) resolveQuiet() []change {
	quiet := time.Duration(m.cfg.ResolveAfter) * m.opts.Step
	var out []change
	for _, id := range m.order {
		in := m.incidents[id]
		if !in.Active() {
			continue
		}
		done := true
		for _, metric := range in.Metrics {
			if m.lastSeen[metric].Sub(m.lastAnom[metric]) < quiet {
				done = false
				break
			}
		}
		if done {
			// Stamp the moment the incident went quiet, not the newest
			// bucket seen: shards (and so metrics) may run ahead of each
			// other, by far during a replay.
			m.resolve(in, in.End.Add(quiet), "all metrics back to normal")
			out = append(out, change{KindResolved, clone(in)})
		}
	}
	return out
}

// resolve marks in resolved at event time at.
func (m *Manager) resolve(in *model.Incident, at time.Time, why string) {
	in.State = model.StateResolved
	in.Timeline = append(in.Timeline, model.TimelineEntry{TS: at, Kind: KindResolved, Message: why})
}

// Ack acknowledges an incident.
func (m *Manager) Ack(id, by, note string) (model.Incident, error) {
	m.mu.Lock()
	in, ok := m.incidents[id]
	if !ok {
		m.mu.Unlock()
		return model.Incident{}, ErrNotFound
	}
	if in.State == model.StateResolved {
		m.mu.Unlock()
		return clone(in), ErrResolved
	}
	if by == "" {
		by = "anonymous"
	}
	msg := "acknowledged by " + by
	if note != "" {
		msg += ": " + note
	}
	in.State, in.AckedBy = model.StateAcknowledged, by
	in.Timeline = append(in.Timeline, model.TimelineEntry{TS: m.stamp(), Kind: KindAcknowledged, Message: msg})
	c := clone(in)
	m.mu.Unlock()
	m.emit([]change{{KindAcknowledged, c}}, nil)
	return c, nil
}

// Resolve closes an incident manually.
func (m *Manager) Resolve(id, by string) (model.Incident, error) {
	m.mu.Lock()
	in, ok := m.incidents[id]
	if !ok {
		m.mu.Unlock()
		return model.Incident{}, ErrNotFound
	}
	if in.State != model.StateResolved {
		at := in.End
		for _, metric := range in.Metrics {
			if t := m.lastSeen[metric]; t.After(at) {
				at = t
			}
		}
		m.resolve(in, at, "resolved by "+by)
	}
	c := clone(in)
	notes := m.resolutionNotes(c)
	m.mu.Unlock()
	m.emit([]change{{KindResolved, c}}, notes)
	return c, nil
}

// Get returns one incident.
func (m *Manager) Get(id string) (model.Incident, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	in, ok := m.incidents[id]
	if !ok {
		return model.Incident{}, false
	}
	return clone(in), true
}

// List returns incidents, active first, then newest first. state filters
// by state ("" for all, "active" for open+acknowledged).
func (m *Manager) List(state string, limit int) []model.Incident {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []model.Incident
	for i := len(m.order) - 1; i >= 0; i-- {
		in := m.incidents[m.order[i]]
		switch {
		case state == "", state == "active" && in.Active(), string(in.State) == state:
			out = append(out, clone(in))
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Active() && !out[j].Active() })
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}

// Restore loads incidents (for example from a snapshot) and continues the
// ID sequence after the highest one.
func (m *Manager) Restore(incidents []model.Incident) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, in := range incidents {
		in := in
		if _, ok := m.incidents[in.ID]; !ok {
			m.order = append(m.order, in.ID)
		}
		m.incidents[in.ID] = &in
		var n int
		if _, err := fmt.Sscanf(in.ID, "INC-%d", &n); err == nil && n > m.seq {
			m.seq = n
		}
		for _, metric := range in.Metrics {
			if in.End.After(m.lastAnom[metric]) {
				m.lastAnom[metric] = in.End
			}
			if in.End.After(m.lastSeen[metric]) {
				m.lastSeen[metric] = in.End
			}
		}
	}
	sort.SliceStable(m.order, func(i, j int) bool { return m.incidents[m.order[i]].Start.Before(m.incidents[m.order[j]].Start) })
}

// trim drops the oldest resolved incidents beyond MaxIncidents. Active
// ones are never dropped. Callers hold m.mu.
func (m *Manager) trim() {
	excess := len(m.order) - m.opts.MaxIncidents
	if m.opts.MaxIncidents <= 0 || excess <= 0 {
		return
	}
	kept := m.order[:0]
	for _, id := range m.order {
		if excess > 0 && !m.incidents[id].Active() {
			delete(m.incidents, id)
			excess--
			continue
		}
		kept = append(kept, id)
	}
	m.order = kept
}

// Prune drops resolved incidents that ended before cutoff (retention).
func (m *Manager) Prune(cutoff time.Time) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	kept := m.order[:0]
	n := 0
	for _, id := range m.order {
		in := m.incidents[id]
		if !in.Active() && in.End.Before(cutoff) {
			delete(m.incidents, id)
			n++
			continue
		}
		kept = append(kept, id)
	}
	m.order = kept
	return n
}

// Text renders a one-line human summary for notifications.
func Text(kind string, in *model.Incident) string {
	var b strings.Builder
	fmt.Fprintf(&b, "[%s] %s %s: %s", strings.ToUpper(in.Severity.String()), in.ID, kind, strings.Join(in.Metrics, ", "))
	if in.RootCause != nil && in.RootCause.Summary != "" {
		b.WriteString(" — ")
		b.WriteString(in.RootCause.Summary)
	}
	return b.String()
}

// clone deep-copies the slices so callers can hold the value safely.
func clone(in *model.Incident) model.Incident {
	c := *in
	c.Metrics = append([]string(nil), in.Metrics...)
	c.Anomalies = append([]model.Anomaly(nil), in.Anomalies...)
	c.Timeline = append([]model.TimelineEntry(nil), in.Timeline...)
	return c // RootCause reports are immutable once built, so sharing the pointer is safe
}
