package detect

import (
	"github.com/ritzjosh08-wq/kpipulse/internal/window"
)

// SegmentBaseline learns what each dimension segment normally contributes
// to a metric: an exponential average of every segment's sum and count
// over recent normal buckets (anomalous buckets are not learned). Root
// cause compares an anomalous bucket's segments against it.
type SegmentBaseline struct {
	alpha float64
	Segs  map[string]window.Stat // exported for snapshots
	N     int
}

// NewSegmentBaseline averages over roughly the last n normal buckets.
func NewSegmentBaseline(n int) *SegmentBaseline {
	return &SegmentBaseline{alpha: 2 / float64(max(n, 1)+1), Segs: map[string]window.Stat{}}
}

// Learn folds a normal bucket into the baseline.
func (s *SegmentBaseline) Learn(b *window.Bucket) {
	alpha := s.alpha
	if s.N < int(2/s.alpha) { // running mean until the window has filled once
		alpha = 1 / float64(s.N+1)
	}
	s.N++
	for k, cur := range s.Segs {
		var sum, cnt float64
		if a := b.Segs[k]; a != nil {
			sum, cnt = a.Sum, float64(a.Count)
		}
		cur.Sum += alpha * (sum - cur.Sum)
		cur.Count += alpha * (cnt - cur.Count)
		s.Segs[k] = cur
	}
	for k, a := range b.Segs {
		if _, ok := s.Segs[k]; ok || len(s.Segs) >= window.MaxSegments {
			continue
		}
		// a segment seen for the first time starts from this bucket, weighted
		s.Segs[k] = window.Stat{Sum: a.Sum * alpha, Count: float64(a.Count) * alpha}
	}
}

// Expected returns, for every segment in the bucket or the baseline, the
// value that segment would have had if the metric had matched expected:
//
//	sum metrics:   expected_seg = expected × baseline share of the sum
//	count metrics: expected_seg = expected × baseline share of the count
//	avg/min/max:   count_seg = actual count × baseline count share,
//	               sum_seg   = count_seg × the segment's usual average
//
// For sum and count the segment values add up to the expected total, so
// contributions to the delta add up to one.
func (s *SegmentBaseline) Expected(b *window.Bucket, kind window.AggKind, expected float64) map[string]window.Stat {
	var totSum, totCnt float64
	for _, a := range s.Segs {
		totSum += a.Sum
		totCnt += a.Count
	}
	out := make(map[string]window.Stat, len(s.Segs)+len(b.Segs))
	add := func(k string) {
		if _, done := out[k]; done {
			return
		}
		base := s.Segs[k]
		var sumShare, cntShare float64
		if totSum != 0 {
			sumShare = base.Sum / totSum
		}
		if totCnt != 0 {
			cntShare = base.Count / totCnt
		}
		var e window.Stat
		switch {
		case kind == window.AggCount:
			e.Count = expected * cntShare
			e.Sum = e.Count
		case kind == window.AggSum:
			e.Sum = expected * sumShare
			e.Count = float64(b.Total.Count) * cntShare
		default:
			e.Count = float64(b.Total.Count) * cntShare
			if base.Count > 0 {
				e.Sum = e.Count * base.Sum / base.Count
			}
		}
		out[k] = e
	}
	for k := range s.Segs {
		add(k)
	}
	for k := range b.Segs {
		add(k)
	}
	return out
}
