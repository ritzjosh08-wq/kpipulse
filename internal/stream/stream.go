// Package stream turns a stream of events into fixed-size, event-time
// windows. It handles out-of-order data with a watermark: a window is only
// closed (and analysed) once we are confident no more events will arrive
// for it.
package stream

import (
	"errors"
	"fmt"
	"math"
	"sort"
	"time"
)

// MaxGapFill caps how many empty windows are emitted to fill a gap in the
// data (one day of one-minute buckets). It protects memory if a clock jumps.
const MaxGapFill = 1440

// Event is one pre-aggregated row of business data, for example
// "at 12:01 in region=eu on device=ios we saw 120 sessions and 4 orders".
type Event struct {
	Time     time.Time          `json:"ts"`
	Dims     map[string]string  `json:"dims,omitempty"`
	Measures map[string]float64 `json:"measures"`
}

// Validate reports whether an event is usable: it needs a timestamp and
// only finite measure values.
func (e Event) Validate() error {
	if e.Time.IsZero() {
		return errors.New("event has no timestamp")
	}
	for k, v := range e.Measures {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return fmt.Errorf("measure %q is not a finite number", k)
		}
	}
	return nil
}

// Agg accumulates measures for a set of rows. It implements expr.Env so a
// KPI formula can be evaluated directly against it.
type Agg struct {
	N    float64            `json:"n"`
	Sums map[string]float64 `json:"sums"`
}

// NewAgg returns an empty aggregate.
func NewAgg() *Agg { return &Agg{Sums: map[string]float64{}} }

// Add folds one event into the aggregate.
func (a *Agg) Add(e Event) {
	a.N++
	for k, v := range e.Measures {
		a.Sums[k] += v
	}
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

// Window holds all data for one time bucket [Start, End): the grand total
// and a breakdown per dimension value (Slices["device"]["android"]).
type Window struct {
	Start  time.Time                  `json:"start"`
	End    time.Time                  `json:"end"`
	Total  *Agg                       `json:"total"`
	Slices map[string]map[string]*Agg `json:"slices"`
}

// NewWindow returns an empty window covering [start, start+size).
func NewWindow(start time.Time, size time.Duration) *Window {
	return &Window{
		Start:  start,
		End:    start.Add(size),
		Total:  NewAgg(),
		Slices: map[string]map[string]*Agg{},
	}
}

// Add folds one event into the total and into each of its dimension slices.
func (w *Window) Add(e Event) {
	w.Total.Add(e)
	for dim, val := range e.Dims {
		vals, ok := w.Slices[dim]
		if !ok {
			vals = map[string]*Agg{}
			w.Slices[dim] = vals
		}
		a, ok := vals[val]
		if !ok {
			a = NewAgg()
			vals[val] = a
		}
		a.Add(e)
	}
}

// Empty reports whether no events landed in the window.
func (w *Window) Empty() bool { return w.Total.N == 0 }

// Windower assigns events to tumbling windows by event time and closes them
// once the watermark (max event time seen minus allowed lateness) passes
// their end. It is not safe for concurrent use; the pipeline drives it from
// a single goroutine.
type Windower struct {
	size     time.Duration
	lateness time.Duration

	open        map[int64]*Window
	maxSeen     time.Time
	closedUntil time.Time // every window ending at or before this is closed
	lastEnd     time.Time // end of the last window emitted, for gap filling

	// Late counts events dropped because their window had already closed.
	Late int64
}

// NewWindower creates a windower with the given bucket size and allowed
// lateness. A non-positive size defaults to one minute.
func NewWindower(size, lateness time.Duration) *Windower {
	if size <= 0 {
		size = time.Minute
	}
	if lateness < 0 {
		lateness = 0
	}
	return &Windower{size: size, lateness: lateness, open: map[int64]*Window{}}
}

// Size returns the bucket size.
func (w *Windower) Size() time.Duration { return w.size }

// Watermark returns the current watermark: the time before which we assume
// all data has arrived. It is the zero time until the first event.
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
// dropped and counted in Late.
func (w *Windower) Add(e Event) []*Window {
	start := e.Time.UTC().Truncate(w.size)
	if !w.closedUntil.IsZero() && start.Before(w.closedUntil) {
		w.Late++
		return nil
	}
	key := start.UnixNano()
	win, ok := w.open[key]
	if !ok {
		win = NewWindow(start, w.size)
		w.open[key] = win
	}
	win.Add(e)

	if t := e.Time.UTC(); t.After(w.maxSeen) {
		w.maxSeen = t
	}
	return w.closeBefore(w.Watermark())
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
				out = append(out, NewWindow(gap, w.size))
				filled++
			}
		}
		out = append(out, win)
		w.lastEnd = win.End
	}
	return out
}
