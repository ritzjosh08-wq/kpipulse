package stream

import (
	"math"
	"math/rand"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/ritzjosh08-wq/kpipulse/internal/expr"
)

var t0 = time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

// Compile-time checks that *Agg satisfies the formula interfaces.
var (
	_ expr.Env      = (*Agg)(nil)
	_ expr.Extremes = (*Agg)(nil)
)

func ev(at time.Time, device string, sessions, orders float64) Event {
	return Event{
		Time:     at,
		Dims:     map[string]string{"device": device, "region": "eu"},
		Measures: map[string]float64{"sessions": sessions, "orders": orders},
	}
}

func add(t *testing.T, w *Windower, e Event) []*Window {
	t.Helper()
	closed, _ := w.Add(e)
	return closed
}

func TestWindowBreakdownSums(t *testing.T) {
	w := NewWindower(time.Minute, 0)
	add(t, w, ev(t0.Add(5*time.Second), "ios", 100, 3))
	add(t, w, ev(t0.Add(10*time.Second), "android", 200, 4))
	add(t, w, ev(t0.Add(20*time.Second), "android", 50, 1))
	closed := add(t, w, ev(t0.Add(61*time.Second), "ios", 1, 0)) // next minute advances watermark
	if len(closed) != 1 {
		t.Fatalf("closed %d windows, want 1", len(closed))
	}
	win := closed[0]
	if !win.Start.Equal(t0) || !win.End.Equal(t0.Add(time.Minute)) {
		t.Fatalf("window = [%v, %v)", win.Start, win.End)
	}
	if win.Total.N != 3 || win.Total.Sum("sessions") != 350 || win.Total.Sum("orders") != 8 {
		t.Fatalf("total = %+v", win.Total)
	}
	android := win.Slices["device"]["android"]
	if android.Count() != 2 || android.Sum("sessions") != 250 || android.Min("sessions") != 50 || android.Max("sessions") != 200 {
		t.Fatalf("android = %+v", android)
	}
	conv := expr.MustParse("sum(orders)/sum(sessions)").Eval(win.Slices["device"]["ios"])
	if math.Abs(conv-0.03) > 1e-12 {
		t.Fatalf("ios conversion = %v", conv)
	}
	cell := win.Within("device", "android", "region")["eu"]
	if cell == nil || cell.Sum("sessions") != 250 {
		t.Fatalf("android x eu cell = %+v", cell)
	}
	if got := win.Within("region", "eu", "device"); len(got) != 2 {
		t.Fatalf("devices within eu = %d, want 2", len(got))
	}
}

func TestAggMergeSubClone(t *testing.T) {
	a, b := NewAgg(), NewAgg()
	a.Add(Event{Measures: map[string]float64{"x": 5}})
	b.Add(Event{Measures: map[string]float64{"x": 1, "y": 7}})
	c := a.Clone()
	c.Merge(b)
	if c.N != 2 || c.Sum("x") != 6 || c.Min("x") != 1 || c.Max("y") != 7 {
		t.Fatalf("merge = %+v", c)
	}
	if a.Sum("x") != 5 {
		t.Fatal("Clone shares state with the original")
	}
	c.Sub(b)
	if c.N != 1 || c.Sum("x") != 5 || c.Sum("y") != 0 || !math.IsNaN(c.Min("x")) {
		t.Fatalf("sub = %+v", c)
	}
	var nilAgg *Agg
	if nilAgg.Sum("x") != 0 || nilAgg.Count() != 0 || !math.IsNaN(nilAgg.Max("x")) {
		t.Fatal("nil Agg must read as empty")
	}
}

func TestLatenessKeepsWindowOpen(t *testing.T) {
	w := NewWindower(time.Minute, 30*time.Second)
	add(t, w, ev(t0.Add(10*time.Second), "ios", 1, 0))
	// 12:01:20 -> watermark 12:00:50, minute 12:00 must stay open.
	if got := add(t, w, ev(t0.Add(80*time.Second), "ios", 1, 0)); len(got) != 0 {
		t.Fatalf("window closed too early: %d", len(got))
	}
	add(t, w, ev(t0.Add(50*time.Second), "ios", 1, 0)) // out of order but in time
	if w.Late() != 0 {
		t.Fatalf("Late = %d, want 0", w.Late())
	}
	got := add(t, w, ev(t0.Add(91*time.Second), "ios", 1, 0))
	if len(got) != 1 || got[0].Total.N != 2 {
		t.Fatalf("got %d windows", len(got))
	}
	if wm := w.Watermark(); !wm.Equal(t0.Add(61 * time.Second)) {
		t.Fatalf("watermark = %v", wm)
	}
}

func TestLateEventsCounted(t *testing.T) {
	w := NewWindower(time.Minute, 0)
	add(t, w, ev(t0, "ios", 1, 0))
	add(t, w, ev(t0.Add(2*time.Minute), "ios", 1, 0)) // closes 12:00 and 12:01
	for _, at := range []time.Duration{30 * time.Second, 90 * time.Second} {
		if _, added := w.Add(ev(t0.Add(at), "ios", 1, 0)); added {
			t.Fatalf("event at +%v accepted into a closed window", at)
		}
	}
	if w.Late() != 2 {
		t.Fatalf("Late = %d, want 2", w.Late())
	}
}

func TestGapFilling(t *testing.T) {
	w := NewWindower(time.Minute, 0)
	var out []*Window
	out = append(out, add(t, w, ev(t0, "ios", 10, 1))...)
	out = append(out, add(t, w, ev(t0.Add(4*time.Minute), "ios", 10, 1))...) // 3 empty minutes
	out = append(out, w.Flush()...)
	if len(out) != 5 {
		t.Fatalf("got %d windows, want 5", len(out))
	}
	for i, win := range out {
		if want := t0.Add(time.Duration(i) * time.Minute); !win.Start.Equal(want) {
			t.Fatalf("window %d starts %v, want %v", i, win.Start, want)
		}
		if empty := i >= 1 && i <= 3; win.Empty() != empty {
			t.Fatalf("window %d Empty() = %v", i, win.Empty())
		}
	}
	if w.OpenWindows() != 0 || w.Flush() != nil {
		t.Fatal("windows left open after flush")
	}
}

func TestOutOfOrderInput(t *testing.T) {
	// 10 minutes of events, shuffled within a 45 s jitter, lateness 1 min:
	// nothing is late and every minute sums to its expected total.
	rng := rand.New(rand.NewSource(1))
	var events []Event
	for m := 0; m < 10; m++ {
		for s := 0; s < 60; s += 5 {
			events = append(events, ev(t0.Add(time.Duration(m)*time.Minute+time.Duration(s)*time.Second), "ios", 1, 0))
		}
	}
	// Arrival order = event time + random delay of up to 45 s.
	arrival := make(map[*Event]time.Time, len(events))
	for i := range events {
		arrival[&events[i]] = events[i].Time.Add(time.Duration(rng.Intn(45)) * time.Second)
	}
	ptrs := make([]*Event, len(events))
	for i := range events {
		ptrs[i] = &events[i]
	}
	sort.Slice(ptrs, func(i, j int) bool { return arrival[ptrs[i]].Before(arrival[ptrs[j]]) })
	shuffled := make([]Event, len(ptrs))
	for i, p := range ptrs {
		shuffled[i] = *p
	}
	events = shuffled
	w := NewWindower(time.Minute, time.Minute)
	var out []*Window
	for _, e := range events {
		out = append(out, add(t, w, e)...)
	}
	out = append(out, w.Flush()...)
	if w.Late() != 0 || len(out) != 10 {
		t.Fatalf("late=%d windows=%d", w.Late(), len(out))
	}
	for i, win := range out {
		if win.Total.Sum("sessions") != 12 || (i > 0 && !win.Start.After(out[i-1].Start)) {
			t.Fatalf("window %d: sessions=%v start=%v", i, win.Total.Sum("sessions"), win.Start)
		}
	}
}

func TestRecycleReusesWindows(t *testing.T) {
	w := NewWindower(time.Minute, 0)
	add(t, w, ev(t0, "ios", 5, 1))
	win := w.Flush()[0]
	w.Recycle(win)
	w.Recycle(NewWindow(t0, time.Minute)) // foreign windows are ignored
	add(t, w, ev(t0.Add(time.Hour), "web", 2, 0))
	next := w.Flush()
	last := next[len(next)-1]
	if last.Total.Sum("sessions") != 2 || last.Slices["device"]["ios"] != nil || last.Slices["device"]["web"] == nil {
		t.Fatalf("recycled window leaked old data: %+v", last.Slices)
	}
}

func TestValidate(t *testing.T) {
	big := map[string]float64{}
	for i := 0; i <= MaxMeasures; i++ {
		big[strings.Repeat("m", i+1)] = 1
	}
	tests := []struct {
		name string
		e    Event
		ok   bool
	}{
		{"valid", ev(t0, "ios", 1, 1), true},
		{"no time", Event{Measures: map[string]float64{"x": 1}}, false},
		{"NaN", Event{Time: t0, Measures: map[string]float64{"x": math.NaN()}}, false},
		{"Inf", Event{Time: t0, Measures: map[string]float64{"x": math.Inf(1)}}, false},
		{"too many measures", Event{Time: t0, Measures: big}, false},
		{"empty dim name", Event{Time: t0, Dims: map[string]string{"": "x"}}, false},
		{"long value", Event{Time: t0, Dims: map[string]string{"d": strings.Repeat("v", MaxValueLen+1)}}, false},
	}
	for _, tt := range tests {
		if err := tt.e.Validate(); (err == nil) != tt.ok {
			t.Errorf("%s: Validate() = %v", tt.name, err)
		}
	}
}

func TestCrossCellCap(t *testing.T) {
	win := NewWindow(t0, time.Minute)
	for i := 0; i < MaxCrossCells+10; i++ {
		win.Add(Event{Time: t0, Dims: map[string]string{"a": "x", "user": string(rune(0x4e00 + i))}})
	}
	if len(win.Cross) != MaxCrossCells || win.CrossDropped != 10 {
		t.Fatalf("cells=%d dropped=%d", len(win.Cross), win.CrossDropped)
	}
}

func TestNonUTCTimesAreNormalised(t *testing.T) {
	loc := time.FixedZone("X", 5*3600+30*60)
	w := NewWindower(time.Hour, 0)
	add(t, w, ev(t0.In(loc), "ios", 1, 0))
	if got := w.Flush(); len(got) != 1 || !got[0].Start.Equal(t0) {
		t.Fatalf("window start = %v, want %v", got[0].Start, t0)
	}
}

// BenchmarkWindowerAdd measures steady-state cost per event with window
// recycling, as the pipeline runs it (36 rows per minute, 3 dimensions).
func BenchmarkWindowerAdd(b *testing.B) {
	dims := []map[string]string{}
	for _, r := range []string{"us", "eu", "apac", "latam"} {
		for _, d := range []string{"ios", "android", "web"} {
			for _, c := range []string{"organic", "paid", "email"} {
				dims = append(dims, map[string]string{"region": r, "device": d, "channel": c})
			}
		}
	}
	m := map[string]float64{"sessions": 100, "orders": 3, "revenue": 240}
	w := NewWindower(time.Minute, 0)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		e := Event{Time: t0.Add(time.Duration(i/36) * time.Minute), Dims: dims[i%36], Measures: m}
		closed, _ := w.Add(e)
		for _, win := range closed {
			w.Recycle(win)
		}
	}
}
