package store

import (
	"math"
	"sort"
	"sync"
	"time"

	"github.com/ritzjosh08-wq/kpipulse/internal/model"
	"github.com/ritzjosh08-wq/kpipulse/internal/window/ring"
)

// MetricInfo summarises one metric for listings.
type MetricInfo struct {
	Name        string            `json:"name"`
	Description string            `json:"description,omitempty"`
	Unit        string            `json:"unit,omitempty"`
	Agg         string            `json:"agg"`
	Points      int               `json:"points"`
	Last        model.SeriesPoint `json:"last"`
	Anomalies   int               `json:"anomalies"` // in the kept history
}

// Memory holds the recent history of every metric and the latest
// anomalies. It is safe for concurrent use.
type Memory struct {
	mu        sync.RWMutex
	history   int
	series    map[string]*ring.Buffer[model.SeriesPoint]
	anomalies *ring.Buffer[model.Anomaly]
	info      map[string]MetricInfo
}

// NewMemory keeps history points per metric and maxAnomalies anomalies.
func NewMemory(history, maxAnomalies int) *Memory {
	return &Memory{history: history, series: map[string]*ring.Buffer[model.SeriesPoint]{},
		anomalies: ring.New[model.Anomaly](maxAnomalies), info: map[string]MetricInfo{}}
}

// Describe sets a metric's static metadata.
func (m *Memory) Describe(name, desc, unit, agg string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	i := m.info[name]
	i.Name, i.Description, i.Unit, i.Agg = name, desc, unit, agg
	m.info[name] = i
}

// AddPoint appends a closed bucket. Points must arrive in time order per
// metric; an older or duplicate timestamp replaces nothing and is ignored.
func (m *Memory) AddPoint(metric string, p model.SeriesPoint) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r := m.series[metric]
	if r == nil {
		r = ring.New[model.SeriesPoint](m.history)
		m.series[metric] = r
	}
	if last, ok := r.Last(); ok && !p.TS.After(last.TS) {
		return
	}
	r.Push(p)
	i := m.info[metric]
	if i.Name == "" {
		i.Name, i.Agg = metric, "sum"
	}
	i.Last = p
	m.info[metric] = i
}

// AddAnomaly records an anomaly.
func (m *Memory) AddAnomaly(a model.Anomaly) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.anomalies.Push(a)
}

// Metrics lists every metric, sorted by name.
func (m *Memory) Metrics() []MetricInfo {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]MetricInfo, 0, len(m.info))
	for name, i := range m.info {
		if r := m.series[name]; r != nil {
			i.Points = r.Len()
			r.Do(func(p model.SeriesPoint) {
				if p.Anomaly {
					i.Anomalies++
				}
			})
		}
		out = append(out, i)
	}
	sort.Slice(out, func(a, b int) bool { return out[a].Name < out[b].Name })
	return out
}

// Info returns one metric's summary.
func (m *Memory) Info(name string) (MetricInfo, bool) {
	for _, i := range m.Metrics() {
		if i.Name == name {
			return i, true
		}
	}
	return MetricInfo{}, false
}

// SeriesQuery selects part of a series.
type SeriesQuery struct {
	From, To time.Time     // zero: unbounded
	Step     time.Duration // 0: native resolution; otherwise downsample
	Detector string        // "": ensemble band; else that detector's band
	Limit    int           // keep the newest Limit points (after downsampling)
	// MaxPoints caps the points returned with largest-triangle-three-
	// buckets downsampling, which keeps the visual shape (peaks and dips)
	// and every anomalous point. 0: no cap.
	MaxPoints int
}

// Series returns a metric's history. With a Step larger than the bucket
// width points are merged: values and expected values are summed for
// additive metrics and averaged otherwise, the band is widened to cover
// its members, and a merged point is anomalous if any member was.
func (m *Memory) Series(metric string, q SeriesQuery) (model.Series, bool) {
	m.mu.RLock()
	r := m.series[metric]
	if r == nil {
		// A described metric that has no data yet is known and empty.
		_, known := m.info[metric]
		m.mu.RUnlock()
		return model.Series{Metric: metric, Points: []model.SeriesPoint{}}, known
	}
	pts := make([]model.SeriesPoint, 0, r.Len())
	r.Do(func(p model.SeriesPoint) {
		if (!q.From.IsZero() && p.TS.Before(q.From)) || (!q.To.IsZero() && p.TS.After(q.To)) {
			return
		}
		pts = append(pts, p)
	})
	additive := m.info[metric].Agg == "sum" || m.info[metric].Agg == "count" || m.info[metric].Agg == ""
	m.mu.RUnlock()

	if q.Detector != "" {
		for i := range pts {
			pts[i] = withDetector(pts[i], q.Detector)
		}
	}
	step := q.Step
	if len(pts) > 1 {
		native := pts[1].TS.Sub(pts[0].TS)
		if step <= native {
			step = 0
		}
	}
	if step > 0 {
		pts = downsample(pts, step, additive)
	}
	for i := range pts {
		pts[i].Detectors = nil // the per-detector detail is only for the band above
	}
	if q.Limit > 0 && len(pts) > q.Limit {
		pts = pts[len(pts)-q.Limit:]
	}
	if len(pts) > 1 && step == 0 {
		step = pts[1].TS.Sub(pts[0].TS)
	}
	if q.MaxPoints > 0 {
		pts = LTTB(pts, q.MaxPoints)
	}
	s := model.Series{Metric: metric, Points: pts}
	s.Step = model.Duration(step)
	return s, true
}

func withDetector(p model.SeriesPoint, name string) model.SeriesPoint {
	for _, d := range p.Detectors {
		if d.Name == name {
			p.Expected, p.Lower, p.Upper, p.Anomaly = d.Expected, d.Lower, d.Upper, d.Fired
			return p
		}
	}
	p.Expected, p.Lower, p.Upper, p.Anomaly = model.NaN(), model.NaN(), model.NaN(), false
	return p
}

func downsample(pts []model.SeriesPoint, step time.Duration, additive bool) []model.SeriesPoint {
	var out []model.SeriesPoint
	var cur model.SeriesPoint
	var n, nv, ne int
	flush := func() {
		if n == 0 {
			return
		}
		if !additive {
			if nv > 0 {
				cur.Value /= model.Num(nv)
			}
			if ne > 0 {
				cur.Expected /= model.Num(ne)
			}
		}
		if nv == 0 {
			cur.Value = model.NaN()
		}
		if ne == 0 {
			cur.Expected, cur.Lower, cur.Upper = model.NaN(), model.NaN(), model.NaN()
		}
		out = append(out, cur)
		n, nv, ne = 0, 0, 0
	}
	var bucket time.Time
	for _, p := range pts {
		b := p.TS.Truncate(step)
		if n > 0 && !b.Equal(bucket) {
			flush()
		}
		if n == 0 {
			bucket = b
			cur = model.SeriesPoint{TS: b, Lower: model.Num(math.Inf(1)), Upper: model.Num(math.Inf(-1))}
		}
		n++
		cur.Count += p.Count
		cur.Anomaly = cur.Anomaly || p.Anomaly
		if p.Value.Valid() {
			cur.Value += p.Value
			nv++
		}
		if p.Expected.Valid() {
			cur.Expected += p.Expected
			ne++
			if additive { // the band of a sum is the sum of the bands' offsets
				cur.Lower = addOrSet(cur.Lower, p.Lower, ne)
				cur.Upper = addOrSet(cur.Upper, p.Upper, ne)
			} else {
				cur.Lower = model.Num(math.Min(float64(cur.Lower), float64(p.Lower)))
				cur.Upper = model.Num(math.Max(float64(cur.Upper), float64(p.Upper)))
			}
		}
	}
	flush()
	return out
}

func addOrSet(acc, v model.Num, n int) model.Num {
	if n == 1 {
		return v
	}
	return acc + v
}

// Values returns the last n bucket values of metric ending at end
// (inclusive), aligned to step; missing buckets are NaN. Root cause uses it
// to correlate metrics over the same buckets.
func (m *Memory) Values(metric string, end time.Time, step time.Duration, n int) []float64 {
	return m.window(metric, end, step, n, func(p model.SeriesPoint) float64 { return float64(p.Value) })
}

// Residuals is like Values but returns actual − expected (NaN where
// either is missing): the part of each bucket the detectors did not
// expect.
func (m *Memory) Residuals(metric string, end time.Time, step time.Duration, n int) []float64 {
	return m.window(metric, end, step, n, func(p model.SeriesPoint) float64 { return float64(p.Value - p.Expected) })
}

func (m *Memory) window(metric string, end time.Time, step time.Duration, n int, get func(model.SeriesPoint) float64) []float64 {
	out := make([]float64, n)
	for i := range out {
		out[i] = math.NaN()
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	r := m.series[metric]
	if r == nil || step <= 0 {
		return out
	}
	start := end.Add(-time.Duration(n-1) * step)
	r.Do(func(p model.SeriesPoint) {
		if p.TS.Before(start) || p.TS.After(end) {
			return
		}
		i := int(p.TS.Sub(start) / step)
		if i >= 0 && i < n {
			out[i] = get(p)
		}
	})
	return out
}

// AnomalyQuery filters anomalies.
type AnomalyQuery struct {
	Metric      string
	MinSeverity model.Severity
	Since       time.Time
	Limit       int
}

// Anomalies returns matching anomalies, newest first.
func (m *Memory) Anomalies(q AnomalyQuery) []model.Anomaly {
	m.mu.RLock()
	defer m.mu.RUnlock()
	all := m.anomalies.AppendTo(nil)
	var out []model.Anomaly
	for i := len(all) - 1; i >= 0; i-- {
		a := all[i]
		if (q.Metric != "" && a.Metric != q.Metric) || a.Severity < q.MinSeverity || (!q.Since.IsZero() && a.TS.Before(q.Since)) {
			continue
		}
		out = append(out, a)
		if q.Limit > 0 && len(out) >= q.Limit {
			break
		}
	}
	return out
}

// dump copies the whole store for a snapshot.
func (m *Memory) dump() (map[string][]model.SeriesPoint, []model.Anomaly, map[string]MetricInfo) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	series := make(map[string][]model.SeriesPoint, len(m.series))
	for k, r := range m.series {
		series[k] = r.AppendTo(nil)
	}
	info := make(map[string]MetricInfo, len(m.info))
	for k, v := range m.info {
		info[k] = v
	}
	return series, m.anomalies.AppendTo(nil), info
}

// load replaces the contents from a snapshot.
func (m *Memory) load(series map[string][]model.SeriesPoint, anomalies []model.Anomaly, info map[string]MetricInfo) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for k, pts := range series {
		r := ring.New[model.SeriesPoint](m.history)
		for _, p := range pts {
			r.Push(p)
		}
		m.series[k] = r
	}
	for _, a := range anomalies {
		m.anomalies.Push(a)
	}
	for k, v := range info {
		m.info[k] = v
	}
}

// pruneBefore drops anomalies older than cutoff (retention).
func (m *Memory) pruneBefore(cutoff time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	kept := m.anomalies.AppendTo(nil)
	m.anomalies.Reset()
	for _, a := range kept {
		if !a.TS.Before(cutoff) {
			m.anomalies.Push(a)
		}
	}
}
