package detect

import "math"

// madMinPoints is the fewest points MAD needs before it will score.
const madMinPoints = 5

// MAD scores points against the median of a sliding window, using the
// median absolute deviation scaled by 1.4826 to match a normal std.
// Medians use quickselect (O(n) average) on a scratch copy, not a sort.
type MAD struct {
	buf      []float64
	next     int
	relFloor float64
	scratch  []float64
}

// NewMAD creates a MAD detector with the given window size (minimum 5).
func NewMAD(window int, relFloor float64) *MAD {
	window = max(window, madMinPoints)
	return &MAD{buf: make([]float64, 0, window), scratch: make([]float64, window), relFloor: relFloor}
}

// Update pushes x into the ring buffer. Non-finite values are ignored.
func (m *MAD) Update(x float64) {
	if !finite(x) {
		return
	}
	if len(m.buf) < cap(m.buf) {
		m.buf = append(m.buf, x)
		return
	}
	m.buf[m.next] = x
	m.next = (m.next + 1) % len(m.buf)
}

// Median returns the window median (NaN when empty).
func (m *MAD) Median() float64 {
	med, _ := m.stats()
	return med
}

func (m *MAD) stats() (median, mad float64) {
	n := len(m.buf)
	if n == 0 {
		return math.NaN(), math.NaN()
	}
	s := m.scratch[:n]
	copy(s, m.buf)
	median = medianInPlace(s)
	for i, v := range m.buf {
		s[i] = math.Abs(v - median)
	}
	return median, medianInPlace(s)
}

// Score returns (x − median) / (1.4826 × MAD), with the scale floored at
// relFloor × |median|. It is NaN until the window holds 5 values.
func (m *MAD) Score(x float64) float64 {
	if len(m.buf) < madMinPoints {
		return math.NaN()
	}
	med, mad := m.stats()
	scale := 1.4826 * mad
	if f := m.relFloor * math.Abs(med); scale < f {
		scale = f
	}
	if scale < minStd {
		scale = minStd
	}
	return (x - med) / scale
}

// medianInPlace returns the median of v, reordering v.
func medianInPlace(v []float64) float64 {
	n := len(v)
	k := n / 2
	hi := selectK(v, k)
	if n%2 == 1 {
		return hi
	}
	// After selectK, v[:k] holds the k smallest values; the lower middle
	// value is their maximum.
	lo := v[0]
	for _, x := range v[1:k] {
		lo = math.Max(lo, x)
	}
	return (lo + hi) / 2
}

// selectK partially orders a so that a[k] is the k-th smallest value,
// everything before it is <= a[k] and everything after is >= a[k]
// (Hoare partition with a median-of-three pivot).
func selectK(a []float64, k int) float64 {
	lo, hi := 0, len(a)-1
	for lo < hi {
		mid := lo + (hi-lo)/2
		if a[mid] < a[lo] {
			a[mid], a[lo] = a[lo], a[mid]
		}
		if a[hi] < a[lo] {
			a[hi], a[lo] = a[lo], a[hi]
		}
		if a[hi] < a[mid] {
			a[hi], a[mid] = a[mid], a[hi]
		}
		pivot := a[mid]
		i, j := lo, hi
		for i <= j {
			for a[i] < pivot {
				i++
			}
			for a[j] > pivot {
				j--
			}
			if i <= j {
				a[i], a[j] = a[j], a[i]
				i++
				j--
			}
		}
		switch {
		case k <= j:
			hi = j
		case k >= i:
			lo = i
		default:
			return a[k]
		}
	}
	return a[k]
}
