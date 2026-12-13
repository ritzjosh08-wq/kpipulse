package metrics

import (
	"math"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func TestExposition(t *testing.T) {
	r := NewRegistry()
	c := r.NewCounter("kp_points_total", "Points ingested.")
	cv := r.NewCounterVec("kp_anomalies_total", "Anomalies by detector.", "detector")
	h := r.NewHistogram("kp_latency_seconds", "Latency.", []float64{0.001, 0.01, 0.1})
	r.NewGaugeFunc("kp_goroutines", "Goroutines.\nSecond line", func() float64 { return 7 })
	r.NewLabelledCounterFunc("kp_dropped_total", "Dropped points.", []string{"reason"}, func(emit func(float64, ...string)) {
		emit(3, "late")
		emit(1, `queue "full"`)
	})
	c.Add(41)
	c.Inc()
	cv.With("ewma").Add(2)
	cv.With("cusum").Add(1)
	for _, v := range []float64{0.0005, 0.002, 0.05, 3} {
		h.Observe(v)
	}
	rec := httptest.NewRecorder()
	r.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	out := rec.Body.String()
	tests := []string{
		"# HELP kp_points_total Points ingested.\n# TYPE kp_points_total counter\nkp_points_total 42\n",
		"kp_anomalies_total{detector=\"cusum\"} 1\nkp_anomalies_total{detector=\"ewma\"} 2\n",
		"# HELP kp_goroutines Goroutines.\\nSecond line\n# TYPE kp_goroutines gauge\nkp_goroutines 7\n",
		`kp_dropped_total{reason="queue \"full\""} 1`,
		"kp_latency_seconds_bucket{le=\"0.001\"} 1\nkp_latency_seconds_bucket{le=\"0.01\"} 2\nkp_latency_seconds_bucket{le=\"0.1\"} 3\nkp_latency_seconds_bucket{le=\"+Inf\"} 4\nkp_latency_seconds_sum 3.0525\nkp_latency_seconds_count 4\n",
	}
	for _, want := range tests {
		if !strings.Contains(out, want) {
			t.Errorf("missing:\n%s\nin:\n%s", want, out)
		}
	}
	if !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/plain; version=0.0.4") {
		t.Fatal(rec.Header().Get("Content-Type"))
	}
	// families sorted by name
	if strings.Index(out, "kp_anomalies_total") > strings.Index(out, "kp_dropped_total") {
		t.Fatal("not sorted")
	}
}

func TestHistogramQuantile(t *testing.T) {
	tests := []struct {
		name string
		obs  []float64
		q    float64
		want float64
	}{
		{"empty", nil, 0.5, math.NaN()},
		{"single bucket interpolates", []float64{0.5, 0.5, 0.5, 0.5}, 0.5, 0.5},
		{"p99 in top bucket", []float64{0.1, 0.1, 0.1, 0.1, 0.1, 0.1, 0.1, 0.1, 0.1, 5}, 0.99, 1 + (10-1)*0.9},
		{"overflow clamps", []float64{100}, 0.5, 10},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := NewRegistry().NewHistogram("h", "", []float64{1, 10})
			for _, v := range tt.obs {
				h.Observe(v)
			}
			got := h.Quantile(tt.q)
			if !(math.IsNaN(tt.want) && math.IsNaN(got)) && math.Abs(got-tt.want) > 1e-9 {
				t.Fatalf("got %v want %v", got, tt.want)
			}
		})
	}
}

func TestConcurrentUpdates(t *testing.T) {
	r := NewRegistry()
	c := r.NewCounter("c", "")
	cv := r.NewCounterVec("cv", "", "k")
	h := r.NewHistogram("h", "", DefBuckets)
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 1000; i++ {
				c.Inc()
				cv.With([]string{"a", "b"}[i%2]).Add(1)
				h.Observe(0.001)
			}
		}()
	}
	go func() { _, _ = r.WriteTo(&strings.Builder{}) }()
	wg.Wait()
	if c.Value() != 8000 || h.Count() != 8000 || cv.With("a").Load() != 4000 {
		t.Fatalf("c=%d h=%d a=%d", c.Value(), h.Count(), cv.With("a").Load())
	}
	if s := math.Float64frombits(h.sumBits.Load()); math.Abs(s-8) > 1e-9 {
		t.Fatalf("sum %v", s)
	}
}

func TestMisuse(t *testing.T) {
	tests := []struct {
		name string
		fn   func()
	}{
		{"duplicate", func() { r := NewRegistry(); r.NewCounter("x", ""); r.NewCounter("x", "") }},
		{"label count", func() { NewRegistry().NewCounterVec("x", "", "a", "b").With("only") }},
		{"unsorted buckets", func() { NewRegistry().NewHistogram("x", "", []float64{2, 1}) }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Fatal("no panic")
				}
			}()
			tt.fn()
		})
	}
}

func BenchmarkCounterInc(b *testing.B) {
	c := NewRegistry().NewCounter("c", "")
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		c.Inc()
	}
}

func BenchmarkHistogramObserve(b *testing.B) {
	h := NewRegistry().NewHistogram("h", "", DefBuckets)
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		h.Observe(0.0003)
	}
}

func BenchmarkCounterVecWith(b *testing.B) {
	cv := NewRegistry().NewCounterVec("cv", "", "detector")
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		cv.With("seasonal").Add(1)
	}
}
