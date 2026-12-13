// Package metrics is a small, dependency-free Prometheus instrumentation
// library: counters, labelled counters, gauges read at scrape time and
// fixed-bucket histograms, written in the text exposition format 0.0.4.
//
// Hot-path operations (Counter.Add, Histogram.Observe) are lock-free
// atomic updates with no allocation.
package metrics

import (
	"bufio"
	"fmt"
	"io"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// collector writes one metric family.
type collector interface {
	name() string
	write(w *bufio.Writer)
}

// Registry holds metric families and serves them.
type Registry struct {
	mu   sync.Mutex
	cols map[string]collector
}

// NewRegistry returns an empty registry.
func NewRegistry() *Registry { return &Registry{cols: map[string]collector{}} }

func (r *Registry) add(c collector) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, dup := r.cols[c.name()]; dup {
		panic("metrics: duplicate metric " + c.name())
	}
	r.cols[c.name()] = c
}

// WriteTo writes every family in name order.
func (r *Registry) WriteTo(w io.Writer) (int64, error) {
	r.mu.Lock()
	cols := make([]collector, 0, len(r.cols))
	for _, c := range r.cols {
		cols = append(cols, c)
	}
	r.mu.Unlock()
	sort.Slice(cols, func(i, j int) bool { return cols[i].name() < cols[j].name() })
	cw := &countWriter{w: w}
	bw := bufio.NewWriter(cw)
	for _, c := range cols {
		c.write(bw)
	}
	err := bw.Flush()
	return cw.n, err
}

type countWriter struct {
	w io.Writer
	n int64
}

func (c *countWriter) Write(b []byte) (int, error) {
	n, err := c.w.Write(b)
	c.n += int64(n)
	return n, err
}

// Handler serves the registry at /metrics.
func (r *Registry) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		_, _ = r.WriteTo(w)
	})
}

func header(w *bufio.Writer, name, help, typ string) {
	w.WriteString("# HELP ")
	w.WriteString(name)
	w.WriteByte(' ')
	w.WriteString(escapeHelp(help))
	w.WriteString("\n# TYPE ")
	w.WriteString(name)
	w.WriteByte(' ')
	w.WriteString(typ)
	w.WriteByte('\n')
}

func sample(w *bufio.Writer, name, labels string, v float64) {
	w.WriteString(name)
	if labels != "" {
		w.WriteByte('{')
		w.WriteString(labels)
		w.WriteByte('}')
	}
	w.WriteByte(' ')
	w.WriteString(formatFloat(v))
	w.WriteByte('\n')
}

func formatFloat(v float64) string {
	switch {
	case math.IsInf(v, 1):
		return "+Inf"
	case math.IsInf(v, -1):
		return "-Inf"
	case math.IsNaN(v):
		return "NaN"
	}
	return strconv.FormatFloat(v, 'g', -1, 64)
}

var helpEscaper = strings.NewReplacer(`\`, `\\`, "\n", `\n`)
var labelEscaper = strings.NewReplacer(`\`, `\\`, "\n", `\n`, `"`, `\"`)

func escapeHelp(s string) string { return helpEscaper.Replace(s) }

// labelPairs renders name="value" pairs.
func labelPairs(names, values []string) string {
	var b strings.Builder
	for i, n := range names {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(n)
		b.WriteString(`="`)
		b.WriteString(labelEscaper.Replace(values[i]))
		b.WriteByte('"')
	}
	return b.String()
}

// ------------------------------------------------------------------ counter

// Counter is a monotonically increasing count.
type Counter struct {
	n, help string
	v       atomic.Uint64
}

// NewCounter registers a counter.
func (r *Registry) NewCounter(name, help string) *Counter {
	c := &Counter{n: name, help: help}
	r.add(c)
	return c
}

// Inc adds one.
func (c *Counter) Inc() { c.v.Add(1) }

// Add adds n.
func (c *Counter) Add(n uint64) { c.v.Add(n) }

// Value returns the count.
func (c *Counter) Value() uint64 { return c.v.Load() }

func (c *Counter) name() string { return c.n }
func (c *Counter) write(w *bufio.Writer) {
	header(w, c.n, c.help, "counter")
	sample(w, c.n, "", float64(c.v.Load()))
}

// CounterVec is a counter partitioned by label values.
type CounterVec struct {
	n, help string
	labels  []string
	mu      sync.RWMutex
	vals    map[string]*labelled
}

type labelled struct {
	values []string
	v      atomic.Uint64
}

// NewCounterVec registers a labelled counter.
func (r *Registry) NewCounterVec(name, help string, labels ...string) *CounterVec {
	c := &CounterVec{n: name, help: help, labels: labels, vals: map[string]*labelled{}}
	r.add(c)
	return c
}

// With returns the counter for the label values (in label order),
// creating it on first use.
func (c *CounterVec) With(values ...string) *atomic.Uint64 {
	if len(values) != len(c.labels) {
		panic(fmt.Sprintf("metrics: %s wants %d label values, got %d", c.n, len(c.labels), len(values)))
	}
	key := strings.Join(values, "\xff")
	c.mu.RLock()
	l, ok := c.vals[key]
	c.mu.RUnlock()
	if ok {
		return &l.v
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if l, ok = c.vals[key]; !ok {
		l = &labelled{values: append([]string(nil), values...)}
		c.vals[key] = l
	}
	return &l.v
}

func (c *CounterVec) name() string { return c.n }
func (c *CounterVec) write(w *bufio.Writer) {
	header(w, c.n, c.help, "counter")
	c.mu.RLock()
	keys := make([]string, 0, len(c.vals))
	for k := range c.vals {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		l := c.vals[k]
		sample(w, c.n, labelPairs(c.labels, l.values), float64(l.v.Load()))
	}
	c.mu.RUnlock()
}

// ------------------------------------------------------------------ funcs

// funcMetric is a gauge or counter whose value is read at scrape time.
type funcMetric struct {
	n, help, typ string
	fn           func() float64
}

// NewGaugeFunc registers a gauge computed by fn at scrape time.
func (r *Registry) NewGaugeFunc(name, help string, fn func() float64) {
	r.add(&funcMetric{name, help, "gauge", fn})
}

// NewCounterFunc registers a counter read from fn at scrape time, for
// counts kept elsewhere (such as atomic stats structs).
func (r *Registry) NewCounterFunc(name, help string, fn func() float64) {
	r.add(&funcMetric{name, help, "counter", fn})
}

func (f *funcMetric) name() string { return f.n }
func (f *funcMetric) write(w *bufio.Writer) {
	header(w, f.n, f.help, f.typ)
	sample(w, f.n, "", f.fn())
}

// LabelledFunc reports several label combinations from one callback.
type LabelledFunc struct {
	n, help, typ string
	labels       []string
	fn           func(emit func(v float64, values ...string))
}

// NewLabelledCounterFunc registers a counter family whose samples fn
// emits at scrape time.
func (r *Registry) NewLabelledCounterFunc(name, help string, labels []string, fn func(emit func(v float64, values ...string))) {
	r.add(&LabelledFunc{name, help, "counter", labels, fn})
}

func (f *LabelledFunc) name() string { return f.n }
func (f *LabelledFunc) write(w *bufio.Writer) {
	header(w, f.n, f.help, f.typ)
	f.fn(func(v float64, values ...string) { sample(w, f.n, labelPairs(f.labels, values), v) })
}

// ------------------------------------------------------------------ histogram

// Histogram counts observations in fixed cumulative buckets.
type Histogram struct {
	n, help string
	bounds  []float64 // upper bounds, ascending, in the observed unit
	counts  []atomic.Uint64
	count   atomic.Uint64
	sumBits atomic.Uint64 // float64 sum, updated by CAS
}

// DefBuckets suits latencies in seconds from 50µs to 10s.
var DefBuckets = []float64{.00005, .0001, .00025, .0005, .001, .0025, .005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10}

// NewHistogram registers a histogram with the given ascending bucket
// upper bounds.
func (r *Registry) NewHistogram(name, help string, bounds []float64) *Histogram {
	if !sort.Float64sAreSorted(bounds) {
		panic("metrics: histogram bounds must be ascending")
	}
	h := &Histogram{n: name, help: help, bounds: bounds, counts: make([]atomic.Uint64, len(bounds))}
	r.add(h)
	return h
}

// Observe records v.
func (h *Histogram) Observe(v float64) {
	// Linear search beats binary search for ~20 buckets and keeps the
	// common small values cheapest.
	for i, b := range h.bounds {
		if v <= b {
			h.counts[i].Add(1)
			break
		}
	}
	h.count.Add(1)
	for {
		old := h.sumBits.Load()
		if h.sumBits.CompareAndSwap(old, math.Float64bits(math.Float64frombits(old)+v)) {
			return
		}
	}
}

// ObserveDuration records d in seconds.
func (h *Histogram) ObserveDuration(d time.Duration) { h.Observe(d.Seconds()) }

// Count returns the number of observations.
func (h *Histogram) Count() uint64 { return h.count.Load() }

// Quantile estimates the q-quantile by linear interpolation inside the
// bucket that contains it, as Prometheus' histogram_quantile does.
func (h *Histogram) Quantile(q float64) float64 {
	total := h.count.Load()
	if total == 0 {
		return math.NaN()
	}
	rank := q * float64(total)
	var cum uint64
	lower := 0.0
	for i, b := range h.bounds {
		c := h.counts[i].Load()
		if float64(cum+c) >= rank && c > 0 {
			return lower + (b-lower)*(rank-float64(cum))/float64(c)
		}
		cum += c
		lower = b
	}
	return h.bounds[len(h.bounds)-1] // in the +Inf bucket
}

func (h *Histogram) name() string { return h.n }
func (h *Histogram) write(w *bufio.Writer) {
	header(w, h.n, h.help, "histogram")
	var cum uint64
	for i, b := range h.bounds {
		cum += h.counts[i].Load()
		sample(w, h.n+"_bucket", `le="`+formatFloat(b)+`"`, float64(cum))
	}
	count := h.count.Load()
	sample(w, h.n+"_bucket", `le="+Inf"`, float64(count))
	sample(w, h.n+"_sum", "", math.Float64frombits(h.sumBits.Load()))
	sample(w, h.n+"_count", "", float64(count))
}
