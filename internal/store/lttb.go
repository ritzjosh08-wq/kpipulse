package store

import (
	"math"

	"github.com/ritzjosh08-wq/kpipulse/internal/model"
)

// LTTB reduces pts to about n points with Largest-Triangle-Three-Buckets
// (Steinarsson, 2013): it keeps the first and last points and, from each
// bucket in between, the point that makes the largest triangle with the
// previously kept point and the next bucket's average, so peaks and dips
// survive. Anomalous points are always kept as well, so the result can be
// slightly longer than n. Points must be sorted by time.
func LTTB(pts []model.SeriesPoint, n int) []model.SeriesPoint {
	if n < 3 || n >= len(pts) {
		return pts
	}
	x := func(i int) float64 { return float64(pts[i].TS.UnixMilli()) }
	y := func(i int) float64 {
		if v := pts[i].Value; v.Valid() {
			return float64(v)
		}
		return math.NaN()
	}
	keep := make([]bool, len(pts))
	keep[0], keep[len(pts)-1] = true, true
	every := float64(len(pts)-2) / float64(n-2)
	a := 0
	for i := 0; i < n-2; i++ {
		start, end := int(float64(i)*every)+1, int(float64(i+1)*every)+1
		ns, ne := end, min(int(float64(i+2)*every)+1, len(pts))
		if i == n-3 {
			ns, ne = len(pts)-1, len(pts)
		}
		var ax, ay float64
		var cnt int
		for j := ns; j < ne; j++ {
			if v := y(j); !math.IsNaN(v) {
				ax += x(j)
				ay += v
				cnt++
			}
		}
		if cnt > 0 {
			ax /= float64(cnt)
			ay /= float64(cnt)
		} else {
			ax, ay = x(ne-1), y(a)
		}
		best, bestArea := -1, -1.0
		for j := start; j < end; j++ {
			if math.IsNaN(y(j)) {
				continue
			}
			ya := y(a)
			if math.IsNaN(ya) {
				ya = ay
			}
			area := math.Abs((x(a)-ax)*(y(j)-ya) - (x(a)-x(j))*(ay-ya))
			if area > bestArea {
				best, bestArea = j, area
			}
		}
		if best < 0 { // a bucket of gaps: keep one so the gap shows
			best = start
		}
		keep[best] = true
		a = best
	}
	out := make([]model.SeriesPoint, 0, n+8)
	for i, p := range pts {
		if keep[i] || p.Anomaly {
			out = append(out, p)
		}
	}
	return out
}
