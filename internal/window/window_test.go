package window

import (
	"math"
	"math/rand"
	"sort"
	"testing"
	"time"
)

func naiveStats(xs []float64) (mean, variance float64) {
	for _, x := range xs {
		mean += x
	}
	mean /= float64(len(xs))
	for _, x := range xs {
		variance += (x - mean) * (x - mean)
	}
	return mean, variance / float64(len(xs)-1)
}

func TestRollingMatchesTwoPass(t *testing.T) {
	tests := []struct {
		name string
		win  int
		n    int
		gen  func(i int, r *rand.Rand) float64
	}{
		{"constant", 10, 50, func(int, *rand.Rand) float64 { return 7 }},
		{"noise", 30, 5000, func(_ int, r *rand.Rand) float64 { return r.NormFloat64()*3 + 100 }},
		{"large offset", 20, 20000, func(_ int, r *rand.Rand) float64 { return 1e9 + r.Float64() }},
		{"trend", 15, 1000, func(i int, _ *rand.Rand) float64 { return float64(i) }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := rand.New(rand.NewSource(1))
			roll := NewRolling(tt.win)
			var all []float64
			for i := 0; i < tt.n; i++ {
				x := tt.gen(i, r)
				all = append(all, x)
				roll.Add(x)
			}
			wantMean, wantVar := naiveStats(all[len(all)-tt.win:])
			if math.Abs(roll.Mean()-wantMean) > 1e-6*math.Max(1, math.Abs(wantMean)) {
				t.Errorf("mean = %v, want %v", roll.Mean(), wantMean)
			}
			if math.Abs(roll.Var()-wantVar) > 1e-6*math.Max(1, wantVar) {
				t.Errorf("var = %v, want %v", roll.Var(), wantVar)
			}
			if !roll.Full() || roll.Len() != tt.win || len(roll.Values(nil)) != tt.win {
				t.Error("window size")
			}
		})
	}
	empty := NewRolling(1)
	if !math.IsNaN(empty.Mean()) || !math.IsNaN(empty.Var()) {
		t.Error("empty rolling should be NaN")
	}
	empty.Add(1)
	if !math.IsNaN(empty.Std()) {
		t.Error("one value has no variance")
	}
}

func bruteMedianMAD(xs []float64) (float64, float64) {
	s := append([]float64(nil), xs...)
	sort.Float64s(s)
	m := median(s)
	d := make([]float64, len(s))
	for i, x := range s {
		d[i] = math.Abs(x - m)
	}
	sort.Float64s(d)
	return m, median(d)
}

func TestSortedMedianMAD(t *testing.T) {
	tests := []struct {
		name string
		win  int
		xs   []float64
	}{
		{"odd", 5, []float64{5, 1, 4, 2, 3}},
		{"even", 4, []float64{10, 1, 1, 2}},
		{"duplicates", 6, []float64{2, 2, 2, 2, 9, 2, 2}},
		{"outlier", 7, []float64{10, 11, 9, 10, 1000, 10, 11}},
		{"single", 1, []float64{3, 4}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := NewSorted(tt.win)
			for _, x := range tt.xs {
				s.Add(x)
			}
			start := max(0, len(tt.xs)-tt.win)
			wm, wmad := bruteMedianMAD(tt.xs[start:])
			if s.Median() != wm || s.MAD() != wmad {
				t.Fatalf("median,MAD = %v,%v want %v,%v", s.Median(), s.MAD(), wm, wmad)
			}
		})
	}
	r := rand.New(rand.NewSource(2))
	s := NewSorted(41)
	var all []float64
	for i := 0; i < 3000; i++ {
		x := math.Round(r.NormFloat64() * 10)
		all = append(all, x)
		s.Add(x)
		wm, wmad := bruteMedianMAD(all[max(0, len(all)-41):])
		if s.Median() != wm || s.MAD() != wmad {
			t.Fatalf("step %d: %v,%v want %v,%v", i, s.Median(), s.MAD(), wm, wmad)
		}
	}
	if q := s.Quantile(1); q != s.sorted[len(s.sorted)-1] {
		t.Error("q1 should be max")
	}
	empty := NewSorted(3)
	empty.Add(math.NaN())
	if !math.IsNaN(empty.Median()) || !math.IsNaN(empty.MAD()) || !math.IsNaN(empty.Quantile(.5)) || empty.Len() != 0 {
		t.Error("empty / NaN handling")
	}
}

func TestAgg(t *testing.T) {
	tests := []struct {
		kind AggKind
		vals []float64
		want float64
	}{
		{AggSum, []float64{1, 2, 3}, 6},
		{AggAvg, []float64{1, 2, 3}, 2},
		{AggMin, []float64{3, -1, 2}, -1},
		{AggMax, []float64{3, -1, 2}, 3},
		{AggCount, []float64{5, 5}, 2},
		{AggSum, nil, 0},
		{AggCount, nil, 0},
		{AggAvg, nil, math.NaN()},
		{AggMax, nil, math.NaN()},
	}
	for _, tt := range tests {
		var a Agg
		for _, v := range tt.vals {
			a.Add(v)
		}
		got := a.Value(tt.kind)
		if got != tt.want && !(math.IsNaN(got) && math.IsNaN(tt.want)) {
			t.Errorf("kind %d of %v = %v, want %v", tt.kind, tt.vals, got, tt.want)
		}
	}
	var a, b Agg
	a.Add(1)
	b.Add(-5)
	b.Add(9)
	a.Merge(b)
	a.Merge(Agg{})
	if a.Sum != 5 || a.Count != 3 || a.Min != -5 || a.Max != 9 {
		t.Errorf("merge = %+v", a)
	}
	for _, s := range []string{"sum", "avg", "min", "max", "count", ""} {
		if _, err := ParseAgg(s); err != nil {
			t.Error(err)
		}
	}
	if _, err := ParseAgg("p99"); err == nil {
		t.Error("expected error")
	}
	if !AggSum.Additive() || AggAvg.Additive() {
		t.Error("additive")
	}
}

var base = time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC).UnixNano()

func TestBucketer(t *testing.T) {
	min := int64(time.Minute)
	type add struct {
		off int64
		seg string
		v   float64
	}
	tests := []struct {
		name   string
		adds   []add
		wm     int64 // offset from base
		starts []int64
		counts []int64
	}{
		{"nothing closes before wm", []add{{0, "", 1}}, 30 * int64(time.Second), nil, nil},
		{"closes at end", []add{{0, "", 1}, {59 * int64(time.Second), "", 1}}, min, []int64{0}, []int64{2}},
		{"gap filled", []add{{0, "", 1}, {3 * min, "", 1}}, 4 * min, []int64{0, min, 2 * min, 3 * min}, []int64{1, 0, 0, 1}},
		{"idle filled to wm", []add{{0, "", 1}}, 3*min + 1, []int64{0, min, 2 * min}, []int64{1, 0, 0}},
		{"out of order", []add{{min + 5, "", 1}, {10, "", 1}}, 2 * min, []int64{0, min}, []int64{1, 1}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := NewBucketer(time.Minute)
			for _, a := range tt.adds {
				if !b.Add(base+a.off, a.seg, a.v, 0) {
					t.Fatal("add refused")
				}
			}
			var starts, counts []int64
			b.Close(base+tt.wm, func(bk *Bucket) {
				starts = append(starts, bk.Start-base)
				counts = append(counts, bk.Total.Count)
				Release(bk)
			})
			if len(starts) != len(tt.starts) {
				t.Fatalf("starts %v, want %v", starts, tt.starts)
			}
			for i := range starts {
				if starts[i] != tt.starts[i] || counts[i] != tt.counts[i] {
					t.Fatalf("starts %v counts %v; want %v %v", starts, counts, tt.starts, tt.counts)
				}
			}
		})
	}
}

func TestBucketerSegmentsLateAndFlush(t *testing.T) {
	b := NewBucketer(time.Minute)
	b.Add(base, "region=eu", 2, 5)
	b.Add(base+1, "region=eu", 3, 9)
	b.Add(base+2, "region=us", 10, 7)
	var got *Bucket
	b.Close(base+int64(time.Minute), func(bk *Bucket) { got = bk })
	if got == nil || got.Segs["region=eu"].Sum != 5 || got.Segs["region=us"].Count != 1 || got.Last != 9 {
		t.Fatalf("bucket %+v", got)
	}
	if keys := got.SegmentKeys(); len(keys) != 2 || keys[0] != "region=eu" {
		t.Fatalf("keys %v", keys)
	}
	if !got.Time().Equal(time.Unix(0, base).UTC()) {
		t.Fatal("time")
	}
	Release(got)
	if b.Add(base+10, "", 1, 0) {
		t.Fatal("late point accepted into an emitted bucket")
	}
	b.Add(base+5*int64(time.Minute), "", 1, 0)
	b.Add(base+7*int64(time.Minute), "", 1, 0)
	n := 0
	b.Flush(func(bk *Bucket) { n++; Release(bk) })
	// buckets 1..7 emitted (3 gaps before 5, one gap at 6); no trailing fill
	if n != 7 || b.Pending() != 0 || b.NextClose() != base+8*int64(time.Minute) {
		t.Fatalf("flush emitted %d, pending %d, next %d", n, b.Pending(), b.NextClose()-base)
	}
	if b.Step() != time.Minute {
		t.Fatal("step")
	}
	b2 := NewBucketer(time.Minute)
	b2.SetNextClose(b.NextClose())
	if b2.Add(base, "", 1, 0) {
		t.Fatal("restored bucketer accepted an old point")
	}
	if b2.Align(-1) != -int64(time.Minute) {
		t.Fatal("align negative")
	}
}

func TestBucketerCardinalityCapAndGapCap(t *testing.T) {
	b := NewBucketer(time.Second)
	b.maxSegs = 3
	for i := 0; i < 10; i++ {
		b.Add(base, string(rune('a'+i)), 1, 0)
	}
	var bk *Bucket
	b.Close(base+int64(time.Second), func(x *Bucket) { bk = x })
	if len(bk.Segs) != 4 || bk.Segs[OtherSegment].Count != 7 {
		t.Fatalf("segs = %d, other = %+v", len(bk.Segs), bk.Segs[OtherSegment])
	}
	n := 0
	b.Close(base+int64(time.Hour)*24, func(*Bucket) { n++ })
	if n != MaxGapFill {
		t.Fatalf("gap fill emitted %d, want cap %d", n, MaxGapFill)
	}
}

func BenchmarkRollingAdd(b *testing.B) {
	r := NewRolling(60)
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		r.Add(float64(i % 97))
	}
}

func BenchmarkSortedAddMAD(b *testing.B) {
	s := NewSorted(60)
	rnd := rand.New(rand.NewSource(1))
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		s.Add(rnd.Float64())
		_ = s.MAD()
	}
}

func BenchmarkBucketerAdd(b *testing.B) {
	bk := NewBucketer(time.Minute)
	segs := []string{"channel=mobile,region=eu", "channel=web,region=us", "channel=web,region=eu"}
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		ts := base + int64(i)*int64(time.Millisecond)
		bk.Add(ts, segs[i%3], 1, 0)
		if i%60000 == 0 {
			bk.Close(ts, Release)
		}
	}
}
