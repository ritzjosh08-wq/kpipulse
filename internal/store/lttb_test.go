package store

import (
	"math"
	"testing"
	"time"

	"github.com/ritzjosh08-wq/kpipulse/internal/model"
)

func TestLTTB(t *testing.T) {
	t0 := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	pts := make([]model.SeriesPoint, 10000)
	for i := range pts {
		pts[i] = model.SeriesPoint{TS: t0.Add(time.Duration(i) * time.Minute), Value: model.Num(math.Sin(float64(i) / 300))}
	}
	pts[4321].Value = 50 // a spike LTTB must keep
	pts[777].Anomaly = true
	pts[778].Anomaly = true
	pts[9000].Value = model.NaN()

	got := LTTB(pts, 500)
	if len(got) < 500 || len(got) > 503 {
		t.Fatalf("len %d", len(got))
	}
	if !got[0].TS.Equal(pts[0].TS) || !got[len(got)-1].TS.Equal(pts[len(pts)-1].TS) {
		t.Fatal("first and last points must be kept")
	}
	var spike, anomalies int
	for i, p := range got {
		if i > 0 && !p.TS.After(got[i-1].TS) {
			t.Fatalf("not sorted at %d", i)
		}
		if p.Value == 50 {
			spike++
		}
		if p.Anomaly {
			anomalies++
		}
	}
	if spike != 1 || anomalies != 2 {
		t.Fatalf("spike %d anomalies %d", spike, anomalies)
	}
	if len(LTTB(pts[:10], 500)) != 10 || len(LTTB(pts, 2)) != len(pts) {
		t.Fatal("short inputs and tiny targets are returned as is")
	}
}

func BenchmarkLTTB(b *testing.B) {
	pts := make([]model.SeriesPoint, 2880)
	for i := range pts {
		pts[i] = model.SeriesPoint{TS: time.Unix(int64(i)*60, 0), Value: model.Num(i % 97)}
	}
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		LTTB(pts, 400)
	}
}
