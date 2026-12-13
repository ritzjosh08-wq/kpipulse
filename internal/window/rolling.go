// Package window turns raw events into regular series and keeps rolling
// statistics over them: O(1) windowed mean/variance (Welford), a sorted
// window for median and MAD, and time bucketing with gap filling.
package window

import (
	"math"
	"sort"

	"github.com/ritzjosh08-wq/kpipulse/internal/window/ring"
)

// Rolling keeps the mean and variance of the last N values in O(1) per
// update using Welford's algorithm, extended to remove the value that
// leaves the window:
//
//	add x:    n++; d := x-mean; mean += d/n; m2 += d*(x-mean)
//	remove y: n--; d := y-mean; mean -= d/n; m2 -= d*(y-mean)
//
// Removal can accumulate floating-point error over millions of updates,
// so the sums are recomputed from the window every N*64 updates
// (amortised O(1)).
type Rolling struct {
	win     *ring.Buffer[float64]
	mean    float64
	m2      float64
	updates int
}

// NewRolling returns a window over the last n values (n >= 2).
func NewRolling(n int) *Rolling {
	if n < 2 {
		n = 2
	}
	return &Rolling{win: ring.New[float64](n)}
}

// Add pushes x, evicting the oldest value when full.
func (r *Rolling) Add(x float64) {
	old, evicted := r.win.Push(x)
	if evicted {
		k := float64(r.win.Len()) // after eviction+insert the size is unchanged
		// remove old from a window of size k, then add x back to size k
		d := old - r.mean
		r.mean -= d / (k - 1)
		r.m2 -= d * (old - r.mean)
		d = x - r.mean
		r.mean += d / k
		r.m2 += d * (x - r.mean)
	} else {
		k := float64(r.win.Len())
		d := x - r.mean
		r.mean += d / k
		r.m2 += d * (x - r.mean)
	}
	if r.updates++; r.updates >= r.win.Cap()*64 {
		r.recompute()
	}
}

func (r *Rolling) recompute() {
	r.updates = 0
	var mean, m2 float64
	k := 0.0
	r.win.Do(func(x float64) {
		k++
		d := x - mean
		mean += d / k
		m2 += d * (x - mean)
	})
	r.mean, r.m2 = mean, m2
}

// Len returns the number of values in the window.
func (r *Rolling) Len() int { return r.win.Len() }

// Cap returns the window size.
func (r *Rolling) Cap() int { return r.win.Cap() }

// Full reports whether the window holds n values.
func (r *Rolling) Full() bool { return r.win.Full() }

// Mean returns the mean, NaN when empty.
func (r *Rolling) Mean() float64 {
	if r.win.Len() == 0 {
		return math.NaN()
	}
	return r.mean
}

// Var returns the sample variance, NaN with fewer than two values.
func (r *Rolling) Var() float64 {
	n := r.win.Len()
	if n < 2 {
		return math.NaN()
	}
	return math.Max(r.m2/float64(n-1), 0)
}

// Std returns the sample standard deviation.
func (r *Rolling) Std() float64 { return math.Sqrt(r.Var()) }

// Values appends the window, oldest first, to dst.
func (r *Rolling) Values(dst []float64) []float64 { return r.win.AppendTo(dst) }

// Sorted keeps the last N values both in arrival order (to know what to
// evict) and in sorted order (for order statistics).
//
// Cost per Add: two binary searches, O(log n), to find the slot to remove
// and the slot to insert, plus one copy() that shifts at most n floats.
// The shift is O(n) in theory but is a single memmove of contiguous memory,
// which for the window sizes used here (tens to a few hundred values) is
// faster than the pointer chasing of a balanced tree or skip list, and it
// never allocates. Median is O(1); MAD is O(n) by merging the two sorted
// runs of distances on either side of the median.
type Sorted struct {
	order  *ring.Buffer[float64]
	sorted []float64
	devs   []float64 // scratch for MAD
}

// NewSorted returns a sorted window of the last n values (n >= 1).
func NewSorted(n int) *Sorted {
	if n < 1 {
		n = 1
	}
	return &Sorted{order: ring.New[float64](n), sorted: make([]float64, 0, n), devs: make([]float64, 0, n)}
}

// Add inserts x, evicting the oldest value when full. NaN is ignored.
func (s *Sorted) Add(x float64) {
	if math.IsNaN(x) {
		return
	}
	if old, evicted := s.order.Push(x); evicted {
		i := sort.SearchFloat64s(s.sorted, old)
		s.sorted = append(s.sorted[:i], s.sorted[i+1:]...)
	}
	i := sort.SearchFloat64s(s.sorted, x)
	s.sorted = append(s.sorted, 0)
	copy(s.sorted[i+1:], s.sorted[i:])
	s.sorted[i] = x
}

// Len returns the number of values.
func (s *Sorted) Len() int { return len(s.sorted) }

// Values returns the values in sorted order. The slice is owned by s and
// valid until the next Add.
func (s *Sorted) Values() []float64 { return s.sorted }

// Ordered appends the values in arrival order, oldest first, to dst.
func (s *Sorted) Ordered(dst []float64) []float64 { return s.order.AppendTo(dst) }

// Full reports whether the window is full.
func (s *Sorted) Full() bool { return s.order.Full() }

// Median returns the median, NaN when empty.
func (s *Sorted) Median() float64 { return median(s.sorted) }

// Quantile returns the q-quantile (0..1) with linear interpolation.
func (s *Sorted) Quantile(q float64) float64 {
	n := len(s.sorted)
	if n == 0 {
		return math.NaN()
	}
	pos := q * float64(n-1)
	lo := int(math.Floor(pos))
	if lo >= n-1 {
		return s.sorted[n-1]
	}
	frac := pos - float64(lo)
	return s.sorted[lo]*(1-frac) + s.sorted[lo+1]*frac
}

// MAD returns the median absolute deviation from the median (unscaled).
// Distances to the left of the median decrease towards it and distances to
// the right increase, so the two runs are merged in O(n) without sorting.
func (s *Sorted) MAD() float64 {
	n := len(s.sorted)
	if n == 0 {
		return math.NaN()
	}
	m := median(s.sorted)
	split := sort.SearchFloat64s(s.sorted, m)
	l, r := split-1, split
	s.devs = s.devs[:0]
	for l >= 0 || r < n {
		switch {
		case l < 0:
			s.devs = append(s.devs, s.sorted[r]-m)
			r++
		case r >= n:
			s.devs = append(s.devs, m-s.sorted[l])
			l--
		case m-s.sorted[l] <= s.sorted[r]-m:
			s.devs = append(s.devs, m-s.sorted[l])
			l--
		default:
			s.devs = append(s.devs, s.sorted[r]-m)
			r++
		}
	}
	return median(s.devs)
}

func median(sorted []float64) float64 {
	n := len(sorted)
	switch {
	case n == 0:
		return math.NaN()
	case n%2 == 1:
		return sorted[n/2]
	default:
		return (sorted[n/2-1] + sorted[n/2]) / 2
	}
}
