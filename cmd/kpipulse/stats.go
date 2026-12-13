package main

import (
	"net/http"
	"runtime"
	"strings"
	"time"

	"github.com/ritzjosh08-wq/kpipulse/internal/metrics"
	"github.com/ritzjosh08-wq/kpipulse/internal/model"
)

// Stats is the application's Prometheus instrumentation. The sink
// updates Latency and the anomaly counters; everything else is read from
// the components' own atomic counters at scrape time.
type Stats struct {
	Reg       *metrics.Registry
	Latency   *metrics.Histogram  // newest point received -> bucket detected, seconds
	Anomalies *metrics.CounterVec // by firing detector
	Severity  *metrics.CounterVec // by ensemble severity
	start     time.Time
}

// NewStats registers the metrics the sink writes.
func NewStats() *Stats {
	r := metrics.NewRegistry()
	return &Stats{
		Reg:       r,
		Latency:   r.NewHistogram("kpipulse_pipeline_latency_seconds", "Time from receiving a bucket's newest point to the end of detection for that bucket.", metrics.DefBuckets),
		Anomalies: r.NewCounterVec("kpipulse_anomalies_total", "Anomalous buckets, counted once per detector that voted for them.", "detector"),
		Severity:  r.NewCounterVec("kpipulse_anomalies_by_severity_total", "Anomalous buckets flagged by the ensemble, by severity.", "severity"),
		start:     time.Now(),
	}
}

// CountAnomaly records one ensemble anomaly.
func (s *Stats) CountAnomaly(a *model.Anomaly) {
	for _, d := range strings.Split(a.Detector, "+") {
		if d != "" {
			s.Anomalies.With(d).Add(1)
		}
	}
	s.Severity.With(a.Severity.String()).Add(1)
}

// bindMetrics registers scrape-time metrics read from the components.
func (a *App) bindMetrics(version string) {
	r := a.Stats.Reg
	ps := a.Pipe.Stats()
	r.NewCounterFunc("kpipulse_points_ingested_total", "Points accepted into the pipeline.", func() float64 { return float64(ps.Accepted.Load()) })
	r.NewLabelledCounterFunc("kpipulse_points_dropped_total", "Points not processed, by reason.", []string{"reason"}, func(emit func(float64, ...string)) {
		var overflow, refused uint64
		for _, p := range a.procs {
			overflow += p.Overflow.Load()
			refused += p.Refused.Load()
		}
		emit(float64(ps.Dropped.Load()), "backpressure")
		emit(float64(ps.Invalid.Load()), "invalid")
		emit(float64(ps.Late.Load()), "late")
		emit(float64(overflow), "cardinality")
		emit(float64(refused), "bucket_closed")
	})
	r.NewCounterFunc("kpipulse_buckets_emitted_total", "Closed buckets delivered by the detectors.", func() float64 { return float64(ps.Emitted.Load()) })
	r.NewGaugeFunc("kpipulse_ingest_queue_length", "Points waiting in the pipeline queues.", func() float64 { return float64(a.Pipe.QueueLen()) })
	r.NewGaugeFunc("kpipulse_watermark_seconds", "Event-time watermark as a unix timestamp.", func() float64 {
		wm := a.Pipe.Watermark()
		if wm.IsZero() {
			return 0
		}
		return float64(wm.UnixNano()) / 1e9
	})
	r.NewGaugeFunc("kpipulse_incidents_active", "Incidents that are open or acknowledged.", func() float64 { return float64(len(a.Alerts.List("active", 0))) })
	ds := &a.Disp.Stats
	r.NewLabelledCounterFunc("kpipulse_notifications_total", "Notifications by delivery result.", []string{"result"}, func(emit func(float64, ...string)) {
		emit(float64(ds.Sent.Load()), "sent")
		emit(float64(ds.Failed.Load()), "failed")
		emit(float64(ds.Dropped.Load()), "dropped")
	})
	r.NewGaugeFunc("kpipulse_stream_subscribers", "Connected Server-Sent Events clients.", func() float64 { return float64(a.Hub.Subscribers()) })
	r.NewCounterFunc("kpipulse_stream_dropped_total", "Events a slow stream client missed.", func() float64 { return float64(a.Hub.Dropped()) })
	r.NewGaugeFunc("go_goroutines", "Number of goroutines that currently exist.", func() float64 { return float64(runtime.NumGoroutine()) })
	r.NewGaugeFunc("go_memstats_heap_alloc_bytes", "Bytes of allocated heap objects.", func() float64 {
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		return float64(m.HeapAlloc)
	})
	r.NewGaugeFunc("process_start_time_seconds", "Start time of the process since unix epoch in seconds.", func() float64 { return float64(a.Stats.start.Unix()) })
	r.NewLabelledCounterFunc("kpipulse_build_info", "Build information; always 1.", []string{"version", "goversion"}, func(emit func(float64, ...string)) {
		emit(1, version, runtime.Version())
	})
}

func (a *App) metricsHandler() http.Handler { return a.Stats.Reg.Handler() }
