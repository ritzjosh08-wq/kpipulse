package main

import (
	"net/http"
	"sort"
	"sync"
	"time"
)

// Stats collects the application's own measurements.
type Stats struct {
	mu        sync.Mutex
	anomalies map[string]uint64 // by detector combination
	Latency   *latency
}

// NewStats returns empty stats.
func NewStats() *Stats { return &Stats{anomalies: map[string]uint64{}, Latency: &latency{}} }

// CountAnomaly records an anomaly flagged by the given detector set.
func (s *Stats) CountAnomaly(detectors string) {
	s.mu.Lock()
	s.anomalies[detectors]++
	s.mu.Unlock()
}

// latency keeps recent detection latencies.
type latency struct {
	mu   sync.Mutex
	vals []time.Duration
}

// Observe records one latency.
func (l *latency) Observe(d time.Duration) {
	l.mu.Lock()
	if len(l.vals) >= 10000 {
		l.vals = l.vals[1:]
	}
	l.vals = append(l.vals, d)
	l.mu.Unlock()
}

// Quantile returns the q-quantile of the recorded latencies.
func (l *latency) Quantile(q float64) time.Duration {
	l.mu.Lock()
	v := append([]time.Duration(nil), l.vals...)
	l.mu.Unlock()
	if len(v) == 0 {
		return 0
	}
	sort.Slice(v, func(i, j int) bool { return v[i] < v[j] })
	return v[int(q*float64(len(v)-1))]
}

func (a *App) metricsHandler() http.Handler { return nil }
