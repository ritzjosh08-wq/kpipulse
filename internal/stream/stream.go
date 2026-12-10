// Package stream turns a stream of events into fixed-size, event-time
// windows. It handles out-of-order data with a watermark: a window is only
// closed (and analysed) once we are confident no more events will arrive
// for it. Windows and aggregates are recycled through sync.Pool so that
// steady-state ingestion allocates almost nothing.
package stream

import (
	"errors"
	"fmt"
	"math"
	"sort"
	"sync"
	"time"
)

// Limits applied by Event.Validate and the Windower.
const (
	// MaxGapFill caps how many empty windows fill a gap (one day of minutes).
	MaxGapFill = 1440
	// MaxDims is the most dimensions one event may carry.
	MaxDims = 32
	// MaxMeasures is the most measures one event may carry.
	MaxMeasures = 64
	// MaxKeyLen is the longest dimension or measure name.
	MaxKeyLen = 128
	// MaxValueLen is the longest dimension value.
	MaxValueLen = 256
	// MaxCrossCells caps two-dimensional cells per window (for drill-down).
	MaxCrossCells = 4096
)

// Event is one row of business data, raw or pre-aggregated, for example
// "at 12:01 in region=eu on device=ios we saw 120 sessions and 4 orders".
type Event struct {
	Time     time.Time          `json:"ts"`
	Dims     map[string]string  `json:"dims,omitempty"`
	Measures map[string]float64 `json:"measures"`
}

// Validate reports whether an event is usable: a timestamp, finite measure
// values and dimension/measure maps within the size limits.
func (e Event) Validate() error {
	if e.Time.IsZero() {
		return errors.New("event has no timestamp")
	}
	if len(e.Dims) > MaxDims {
		return fmt.Errorf("event has %d dimensions, limit is %d", len(e.Dims), MaxDims)
	}
	if len(e.Measures) > MaxMeasures {
		return fmt.Errorf("event has %d measures, limit is %d", len(e.Measures), MaxMeasures)
	}
	for k, v := range e.Dims {
		if k == "" || len(k) > MaxKeyLen {
			return fmt.Errorf("dimension name %q must be 1-%d bytes", k, MaxKeyLen)
		}
		if len(v) > MaxValueLen {
			return fmt.Errorf("dimension %q value longer than %d bytes", k, MaxValueLen)
		}
	}
	for k, v := range e.Measures {
		if k == "" || len(k) > MaxKeyLen {
			return fmt.Errorf("measure name %q must be 1-%d bytes", k, MaxKeyLen)
		}
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return fmt.Errorf("measure %q is not a finite number", k)
		}
	}
	return nil
}

// Agg accumulates measures for a set of rows. It implements expr.Env and
// expr.Extremes so KPI formulas can be evaluated directly against it.
type Agg struct {
	N    float64            `json:"n"`
	Sums map[string]float64 `json:"sums"`
	// Mins and Maxs track extremes per measure. They are nil after Sub,
	// because a minimum cannot be "un-merged".
	Mins map[string]float64 `json:"mins,omitempty"`
	Maxs map[string]float64 `json:"maxs,omitempty"`
}

// NewAgg returns an empty aggregate.
func NewAgg() *Agg {
	return &Agg{Sums: map[string]float64{}, Mins: map[string]float64{}, Maxs: map[string]float64{}}
}

// Add folds one event into the aggregate.
func (a *Agg) Add(e Event) {
	a.N++
	for k, v := range e.Measures {
		a.Sums[k] += v
		if a.Mins != nil {
			if cur, ok := a.Mins[k]; !ok || v < cur {
				a.Mins[k] = v
			}
			if cur, ok := a.Maxs[k]; !ok || v > cur {
				a.Maxs[k] = v
			}
		}
	}
}

// Merge adds another aggregate into a (a = a + b).
func (a *Agg) Merge(b *Agg) {
	if b == nil {
		return
	}
	a.N += b.N
	for k, v := range b.Sums {
		a.Sums[k] += v
	}
	if a.Mins == nil || b.Mins == nil {
		a.Mins, a.Maxs = nil, nil
		return
	}
	for k, v := range b.Mins {
		if cur, ok := a.Mins[k]; !ok || v < cur {
			a.Mins[k] = v
		}
	}
	for k, v := range b.Maxs {
		if cur, ok := a.Maxs[k]; !ok || v > cur {
			a.Maxs[k] = v
		}
	}
}

// Sub removes another aggregate from a (a = a − b). Sums and counts are
// exact; extremes become unknown, so Min and Max return NaN afterwards.
func (a *Agg) Sub(b *Agg) {
	if b == nil {
		return
	}
	a.N -= b.N
	for k, v := range b.Sums {
		a.Sums[k] -= v
	}
	a.Mins, a.Maxs = nil, nil
}

// Clone returns a deep copy.
func (a *Agg) Clone() *Agg {
	c := &Agg{N: a.N, Sums: make(map[string]float64, len(a.Sums))}
	for k, v := range a.Sums {
		c.Sums[k] = v
	}
	if a.Mins != nil {
		c.Mins = make(map[string]float64, len(a.Mins))
		c.Maxs = make(map[string]float64, len(a.Maxs))
		for k, v := range a.Mins {
			c.Mins[k] = v
		}
		for k, v := range a.Maxs {
			c.Maxs[k] = v
		}
	}
	return c
}

// Sum returns the total of a measure (0 if never seen). It implements expr.Env.
func (a *Agg) Sum(measure string) float64 {
	if a == nil {
		return 0
	}
	return a.Sums[measure]
}

// Count returns the number of rows added. It implements expr.Env.
func (a *Agg) Count() float64 {
	if a == nil {
		return 0
	}
	return a.N
}

// Min returns the smallest value of a measure, or NaN if unknown.
func (a *Agg) Min(measure string) float64 {
	if a == nil || a.Mins == nil {
		return math.NaN()
	}
	if v, ok := a.Mins[measure]; ok {
		return v
	}
	return math.NaN()
}

// Max returns the largest value of a measure, or NaN if unknown.
func (a *Agg) Max(measure string) float64 {
	if a == nil || a.Maxs == nil {
		return math.NaN()
	}
	if v, ok := a.Maxs[measure]; ok {
		return v
	}
	return math.NaN()
}

func (a *Agg) reset() {
	a.N = 0
	clear(a.Sums)
	if a.Mins == nil {
		a.Mins, a.Maxs = map[string]float64{}, map[string]float64{}
	}
	clear(a.Mins)
	clear(a.Maxs)
}

// CrossKey identifies a two-dimensional cell such as device=android ×
// region=eu. Dim is always alphabetically before Dim2.
type CrossKey struct {
	Dim, Value, Dim2, Value2 string
}

// Window holds all data for one time bucket [Start, End): the grand total,
// a breakdown per dimension value (Slices["device"]["android"]) and
// two-dimensional cells for drill-down root cause.
type Window struct {
	Start  time.Time                  `json:"start"`
	End    time.Time                  `json:"end"`
	Total  *Agg                       `json:"total"`
	Slices map[string]map[string]*Agg `json:"slices"`
	Cross  map[CrossKey]*Agg          `json:"-"`
	// CrossDropped counts cell updates skipped because of MaxCrossCells.
	CrossDropped int `json:"-"`

	pool *pools // nil for windows not owned by a Windower
}

// NewWindow returns an empty, unpooled window covering [start, start+size).
func NewWindow(start time.Time, size time.Duration) *Window {
	return &Window{Start: start, End: start.Add(size), Total: NewAgg(),
		Slices: map[string]map[string]*Agg{}, Cross: map[CrossKey]*Agg{}}
}

func (w *Window) newAgg() *Agg {
	if w.pool != nil {
		return w.pool.agg()
	}
	return NewAgg()
}

// Add folds one event into the total, its dimension slices and the
// two-dimensional cells of every pair of its dimensions.
func (w *Window) Add(e Event) {
	w.Total.Add(e)
	var buf [MaxDims]string
	dims := buf[:0]
	for dim, val := range e.Dims {
		vals, ok := w.Slices[dim]
		if !ok {
			vals = map[string]*Agg{}
			w.Slices[dim] = vals
		}
		a, ok := vals[val]
		if !ok {
			a = w.newAgg()
			vals[val] = a
		}
		a.Add(e)
		if len(dims) < MaxDims {
			dims = append(dims, dim)
		}
	}
	// Insertion sort: tiny slices, and it keeps buf on the stack.
	for i := 1; i < len(dims); i++ {
		for j := i; j > 0 && dims[j] < dims[j-1]; j-- {
			dims[j], dims[j-1] = dims[j-1], dims[j]
		}
	}
	for i := 0; i < len(dims); i++ {
		for j := i + 1; j < len(dims); j++ {
			k := CrossKey{Dim: dims[i], Value: e.Dims[dims[i]], Dim2: dims[j], Value2: e.Dims[dims[j]]}
			a, ok := w.Cross[k]
			if !ok {
				if len(w.Cross) >= MaxCrossCells {
					w.CrossDropped++
					continue
				}
				a = w.newAgg()
				w.Cross[k] = a
			}
			a.Add(e)
		}
	}
}

// Within returns the breakdown of dim2 inside the segment dim=value, read
// from the two-dimensional cells (e.g. regions within device=android).
func (w *Window) Within(dim, value, dim2 string) map[string]*Agg {
	out := map[string]*Agg{}
	for k, a := range w.Cross {
		switch {
		case k.Dim == dim && k.Value == value && k.Dim2 == dim2:
			out[k.Value2] = a
		case k.Dim2 == dim && k.Value2 == value && k.Dim == dim2:
			out[k.Value] = a
		}
	}
	return out
}

// Empty reports whether no events landed in the window.
func (w *Window) Empty() bool { return w.Total.N == 0 }

// pools recycles aggregates and windows for one Windower.
type pools struct {
	aggs sync.Pool
	wins sync.Pool
}

func (p *pools) agg() *Agg {
	if a, ok := p.aggs.Get().(*Agg); ok {
		a.reset()
		return a
	}
	return NewAgg()
}

// Windower assigns events to tumbling windows by event time and closes them
// once the watermark (max event time seen minus allowed lateness) passes
// their end. It is not safe for concurrent use; the pipeline drives it from
// a single goroutine.
type Windower struct {
	size     time.Duration
	lateness time.Duration
	pool     *pools

	open        map[int64]*Window
	maxSeen     time.Time
	closedUntil time.Time // every window ending at or before this is closed
	lastEnd     time.Time // end of the last window emitted, for gap filling
	late        int64
}

// NewWindower creates a windower with the given bucket size and allowed
// lateness. A non-positive size defaults to one minute.
func NewWindower(size, lateness time.Duration) *Windower {
	if size <= 0 {
		size = time.Minute
	}
	return &Windower{size: size, lateness: max(lateness, 0), pool: &pools{}, open: map[int64]*Window{}}
}

// Size returns the bucket size.
func (w *Windower) Size() time.Duration { return w.size }

// Late returns how many events were dropped because their window had closed.
func (w *Windower) Late() int64 { return w.late }

// Watermark returns the time before which all data is assumed to have
// arrived. It is the zero time until the first event.
func (w *Windower) Watermark() time.Time {
	if w.maxSeen.IsZero() {
		return time.Time{}
	}
	return w.maxSeen.Add(-w.lateness)
}

// OpenWindows returns how many windows are currently accumulating data.
func (w *Windower) OpenWindows() int { return len(w.open) }

// Add assigns an event to its window and returns any windows that the
// advancing watermark has closed, sorted by start time. Late events are
// dropped, counted, and reported with added == false.
func (w *Windower) Add(e Event) (closed []*Window, added bool) {
	start := e.Time.UTC().Truncate(w.size)
	if !w.closedUntil.IsZero() && start.Before(w.closedUntil) {
		w.late++
		return nil, false
	}
	key := start.UnixNano()
	win, ok := w.open[key]
	if !ok {
		win = w.newWindow(start)
		w.open[key] = win
	}
	win.Add(e)
	if t := e.Time.UTC(); t.After(w.maxSeen) {
		w.maxSeen = t
	}
	return w.closeBefore(w.Watermark()), true
}

// Flush closes every open window regardless of the watermark, e.g. at the
// end of a replay or on shutdown.
func (w *Windower) Flush() []*Window {
	var last time.Time
	for _, win := range w.open {
		if win.End.After(last) {
			last = win.End
		}
	}
	if last.IsZero() {
		return nil
	}
	return w.closeBefore(last)
}

// Recycle hands a closed window back for reuse. Call it only when nothing
// holds references to the window or its aggregates any more.
func (w *Windower) Recycle(win *Window) {
	if win == nil || win.pool != w.pool {
		return
	}
	w.pool.aggs.Put(win.Total)
	for _, vals := range win.Slices {
		for v, a := range vals {
			w.pool.aggs.Put(a)
			delete(vals, v)
		}
	}
	for k, a := range win.Cross {
		w.pool.aggs.Put(a)
		delete(win.Cross, k)
	}
	win.Total = nil
	win.CrossDropped = 0
	w.pool.wins.Put(win)
}

func (w *Windower) newWindow(start time.Time) *Window {
	win, ok := w.pool.wins.Get().(*Window)
	if !ok {
		win = &Window{Slices: map[string]map[string]*Agg{}, Cross: map[CrossKey]*Agg{}, pool: w.pool}
	}
	win.Start, win.End, win.Total = start, start.Add(w.size), w.pool.agg()
	return win
}

// closeBefore emits all open windows with End <= wm, filling gaps between
// consecutive emitted windows with empty windows.
func (w *Windower) closeBefore(wm time.Time) []*Window {
	if wm.IsZero() {
		return nil
	}
	var ready []*Window
	for k, win := range w.open {
		if !win.End.After(wm) {
			ready = append(ready, win)
			delete(w.open, k)
		}
	}
	if until := wm.Truncate(w.size); until.After(w.closedUntil) {
		w.closedUntil = until
	}
	if len(ready) == 0 {
		return nil
	}
	sort.Slice(ready, func(i, j int) bool { return ready[i].Start.Before(ready[j].Start) })

	out := make([]*Window, 0, len(ready))
	for _, win := range ready {
		if !w.lastEnd.IsZero() {
			filled := 0
			for gap := w.lastEnd; gap.Before(win.Start) && filled < MaxGapFill; gap = gap.Add(w.size) {
				out = append(out, w.newWindow(gap))
				filled++
			}
		}
		out = append(out, win)
		w.lastEnd = win.End
	}
	return out
}
