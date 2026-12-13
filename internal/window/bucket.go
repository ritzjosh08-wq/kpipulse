package window

import (
	"fmt"
	"math"
	"sort"
	"sync"
	"time"
)

// AggKind selects how raw values in a bucket become the bucket's value.
type AggKind uint8

// Aggregations.
const (
	AggSum AggKind = iota
	AggAvg
	AggMin
	AggMax
	AggCount
)

// ParseAgg parses "sum", "avg", "min", "max" or "count".
func ParseAgg(s string) (AggKind, error) {
	switch s {
	case "", "sum":
		return AggSum, nil
	case "avg":
		return AggAvg, nil
	case "min":
		return AggMin, nil
	case "max":
		return AggMax, nil
	case "count":
		return AggCount, nil
	}
	return 0, fmt.Errorf("unknown aggregation %q", s)
}

// Additive reports whether segment values add up to the total (sum and
// count). Root cause decomposes additive metrics directly and averages by
// weight.
func (k AggKind) Additive() bool { return k == AggSum || k == AggCount }

// Agg accumulates sum, count, min and max of a set of values.
type Agg struct {
	Sum   float64
	Count int64
	Min   float64
	Max   float64
}

// Add folds x into a.
func (a *Agg) Add(x float64) {
	if a.Count == 0 || x < a.Min {
		a.Min = x
	}
	if a.Count == 0 || x > a.Max {
		a.Max = x
	}
	a.Sum += x
	a.Count++
}

// Merge folds b into a.
func (a *Agg) Merge(b Agg) {
	if b.Count == 0 {
		return
	}
	if a.Count == 0 || b.Min < a.Min {
		a.Min = b.Min
	}
	if a.Count == 0 || b.Max > a.Max {
		a.Max = b.Max
	}
	a.Sum += b.Sum
	a.Count += b.Count
}

// Avg returns Sum/Count, NaN for an empty aggregate.
func (a Agg) Avg() float64 {
	if a.Count == 0 {
		return math.NaN()
	}
	return a.Sum / float64(a.Count)
}

// Value returns the aggregate for kind. An empty bucket is 0 for sum and
// count (nothing happened) and NaN for avg/min/max (no data).
func (a Agg) Value(kind AggKind) float64 {
	switch kind {
	case AggSum:
		return a.Sum
	case AggCount:
		return float64(a.Count)
	}
	if a.Count == 0 {
		return math.NaN()
	}
	switch kind {
	case AggAvg:
		return a.Avg()
	case AggMin:
		return a.Min
	default:
		return a.Max
	}
}

// Bucket is one closed time bucket of one metric.
type Bucket struct {
	Start int64 // unix nanoseconds, aligned to the step
	Total Agg
	Segs  map[string]*Agg // by canonical segment key ("" for no dimensions)
	Last  int64           // wall-clock receive time of the newest point (latency metrics)
}

// Time returns the bucket start as a UTC time.
func (b *Bucket) Time() time.Time { return time.Unix(0, b.Start).UTC() }

// SegmentKeys returns the segment keys in sorted order.
func (b *Bucket) SegmentKeys() []string {
	keys := make([]string, 0, len(b.Segs))
	for k := range b.Segs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// MaxSegments caps distinct segments per bucket; further segments are
// folded into "other" so a cardinality explosion cannot exhaust memory.
const MaxSegments = 1000

// OtherSegment is the key used once MaxSegments is reached.
const OtherSegment = "other=other"

// MaxGapFill caps the empty buckets emitted in one Close call.
const MaxGapFill = 1440

var bucketPool = sync.Pool{New: func() any { return &Bucket{Segs: make(map[string]*Agg, 16)} }}
var aggPool = sync.Pool{New: func() any { return new(Agg) }}

// Release returns b and its segment aggregates to the pool. Call it once
// the consumer no longer needs the bucket.
func Release(b *Bucket) {
	for k, a := range b.Segs {
		*a = Agg{}
		aggPool.Put(a)
		delete(b.Segs, k)
	}
	b.Total, b.Start, b.Last = Agg{}, 0, 0
	bucketPool.Put(b)
}

func getBucket(start int64) *Bucket {
	b := bucketPool.Get().(*Bucket)
	b.Start = start
	return b
}

// Bucketer turns the raw points of one metric into a regular series of
// fixed-step buckets. Buckets close when the watermark passes their end;
// missing buckets between two closed ones are emitted empty, so a total
// outage shows up as zeros instead of disappearing. Not safe for
// concurrent use: one shard owns it.
type Bucketer struct {
	step      int64
	open      map[int64]*Bucket
	nextClose int64 // start of the next bucket to emit; 0 before the first
	maxSegs   int
	starts    []int64 // scratch
}

// NewBucketer returns a bucketer with the given step.
func NewBucketer(step time.Duration) *Bucketer {
	return &Bucketer{step: int64(step), open: make(map[int64]*Bucket, 4), maxSegs: MaxSegments}
}

// Step returns the bucket width.
func (b *Bucketer) Step() time.Duration { return time.Duration(b.step) }

// Align returns the start of the bucket containing ts.
func (b *Bucketer) Align(ts int64) int64 {
	r := ts % b.step
	if r < 0 {
		r += b.step
	}
	return ts - r
}

// Add folds a value into its bucket. It returns false if that bucket was
// already emitted (the point is too late).
func (b *Bucketer) Add(ts int64, seg string, v float64, recv int64) bool {
	start := b.Align(ts)
	if b.nextClose != 0 && start < b.nextClose {
		return false
	}
	bk := b.open[start]
	if bk == nil {
		bk = getBucket(start)
		b.open[start] = bk
	}
	bk.Total.Add(v)
	if recv > bk.Last {
		bk.Last = recv
	}
	a := bk.Segs[seg]
	if a == nil {
		if len(bk.Segs) >= b.maxSegs {
			seg = OtherSegment
			a = bk.Segs[seg]
		}
		if a == nil {
			a = aggPool.Get().(*Agg)
			bk.Segs[seg] = a
		}
	}
	a.Add(v)
	return true
}

// Close emits, in time order, every bucket whose end is at or before wm,
// including empty buckets for gaps. Ownership of each bucket passes to fn;
// call Release when done with it.
func (b *Bucketer) Close(wm int64, fn func(*Bucket)) {
	b.closeOpen(wm, fn)
	// idle metric: emit empty buckets up to the watermark
	if b.nextClose != 0 {
		b.fillTo(min(b.Align(wm), b.nextOpen()), fn)
	}
}

func (b *Bucketer) closeOpen(wm int64, fn func(*Bucket)) {
	b.starts = b.starts[:0]
	for s := range b.open {
		if s+b.step <= wm {
			b.starts = append(b.starts, s)
		}
	}
	sort.Slice(b.starts, func(i, j int) bool { return b.starts[i] < b.starts[j] })
	for _, s := range b.starts {
		b.fillTo(s, fn)
		fn(b.open[s])
		delete(b.open, s)
		b.nextClose = s + b.step
	}
}

// nextOpen returns the earliest open bucket start, or MaxInt64.
func (b *Bucketer) nextOpen() int64 {
	m := int64(math.MaxInt64)
	for s := range b.open {
		m = min(m, s)
	}
	return m
}

// fillTo emits empty buckets from nextClose up to (not including) start.
func (b *Bucketer) fillTo(start int64, fn func(*Bucket)) {
	if b.nextClose == 0 {
		return
	}
	if gap := (start - b.nextClose) / b.step; gap > MaxGapFill {
		b.nextClose = start - MaxGapFill*b.step
	}
	for s := b.nextClose; s < start; s += b.step {
		fn(getBucket(s))
		b.nextClose = s + b.step
	}
}

// Flush emits every open bucket (and the gaps between them) regardless of
// the watermark, without trailing empty buckets.
func (b *Bucketer) Flush(fn func(*Bucket)) {
	b.closeOpen(math.MaxInt64-b.step, fn)
}

// Pending returns the number of open buckets.
func (b *Bucketer) Pending() int { return len(b.open) }

// NextClose returns the start of the next bucket to be emitted (0 before
// the first). It is part of a processor snapshot.
func (b *Bucketer) NextClose() int64 { return b.nextClose }

// SetNextClose restores NextClose from a snapshot.
func (b *Bucketer) SetNextClose(ts int64) { b.nextClose = ts }

// Stat is a real-valued sum and count, used for averaged or expected
// segment values where Agg's integral Count does not fit.
type Stat struct {
	Sum   float64
	Count float64
}
