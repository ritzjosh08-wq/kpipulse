package stream

import (
	"math"
	"testing"
	"time"

	"github.com/ritzjosh08-wq/kpipulse/internal/expr"
)

var t0 = time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

func ev(at time.Time, device string, sessions, orders float64) Event {
	return Event{
		Time:     at,
		Dims:     map[string]string{"device": device},
		Measures: map[string]float64{"sessions": sessions, "orders": orders},
	}
}

// Compile-time check that *Agg satisfies expr.Env.
var _ expr.Env = (*Agg)(nil)

func TestWindowBreakdownSums(t *testing.T) {
	w := NewWindower(time.Minute, 0)
	w.Add(ev(t0.Add(5*time.Second), "ios", 100, 3))
	w.Add(ev(t0.Add(10*time.Second), "android", 200, 4))
	w.Add(ev(t0.Add(20*time.Second), "android", 50, 1))
	closed := w.Add(ev(t0.Add(61*time.Second), "ios", 1, 0)) // next minute advances watermark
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
	if android.Count() != 2 || android.Sum("sessions") != 250 {
		t.Fatalf("android = %+v", android)
	}
	conv := expr.MustParse("sum(orders)/sum(sessions)").Eval(win.Slices["device"]["ios"])
	if math.Abs(conv-0.03) > 1e-12 {
		t.Fatalf("ios conversion = %v", conv)
	}
}

func TestLatenessKeepsWindowOpen(t *testing.T) {
	w := NewWindower(time.Minute, 30*time.Second)
	w.Add(ev(t0.Add(10*time.Second), "ios", 1, 0))
	// 12:01:20 -> watermark 12:00:50, minute 12:00 must stay open.
	if got := w.Add(ev(t0.Add(80*time.Second), "ios", 1, 0)); len(got) != 0 {
		t.Fatalf("window closed too early: %d", len(got))
	}
	// An out-of-order event for 12:00 is still accepted.
	w.Add(ev(t0.Add(50*time.Second), "ios", 1, 0))
	if w.Late != 0 {
		t.Fatalf("Late = %d, want 0", w.Late)
	}
	// 12:01:31 -> watermark 12:01:01, minute 12:00 closes with 2 rows.
	got := w.Add(ev(t0.Add(91*time.Second), "ios", 1, 0))
	if len(got) != 1 || got[0].Total.N != 2 {
		t.Fatalf("got %d windows, first N=%v", len(got), got[0].Total.N)
	}
}

func TestLateEventsCounted(t *testing.T) {
	w := NewWindower(time.Minute, 0)
	w.Add(ev(t0, "ios", 1, 0))
	w.Add(ev(t0.Add(2*time.Minute), "ios", 1, 0)) // closes 12:00 and 12:01
	w.Add(ev(t0.Add(30*time.Second), "ios", 1, 0))
	w.Add(ev(t0.Add(90*time.Second), "ios", 1, 0)) // 12:01 was closed even though empty
	if w.Late != 2 {
		t.Fatalf("Late = %d, want 2", w.Late)
	}
}

func TestGapFilling(t *testing.T) {
	w := NewWindower(time.Minute, 0)
	var out []*Window
	out = append(out, w.Add(ev(t0, "ios", 10, 1))...)
	out = append(out, w.Add(ev(t0.Add(4*time.Minute), "ios", 10, 1))...) // 3 empty minutes between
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
	if w.OpenWindows() != 0 {
		t.Fatalf("open windows after flush: %d", w.OpenWindows())
	}
}

func TestFlushEmptyAndValidate(t *testing.T) {
	if got := NewWindower(time.Minute, 0).Flush(); got != nil {
		t.Fatalf("Flush on empty windower = %v", got)
	}
	if err := (Event{}).Validate(); err == nil {
		t.Fatal("zero event validated")
	}
	bad := Event{Time: t0, Measures: map[string]float64{"x": math.NaN()}}
	if err := bad.Validate(); err == nil {
		t.Fatal("NaN measure validated")
	}
	if err := ev(t0, "ios", 1, 1).Validate(); err != nil {
		t.Fatalf("valid event rejected: %v", err)
	}
}

func TestNonUTCTimesAreNormalised(t *testing.T) {
	loc := time.FixedZone("X", 5*3600+30*60) // +05:30, not minute-misaligned but hour-offset
	w := NewWindower(time.Hour, 0)
	w.Add(ev(t0.In(loc), "ios", 1, 0))
	got := w.Flush()
	if len(got) != 1 || !got[0].Start.Equal(t0) {
		t.Fatalf("window start = %v, want %v", got[0].Start, t0)
	}
}
