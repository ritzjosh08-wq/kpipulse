package summarize

import (
	"github.com/ritzjosh08-wq/kpipulse/internal/metrics"
)

// Metrics are the summarizer's Prometheus metrics.
type Metrics struct {
	Requests *metrics.CounterVec // kpipulse_llm_requests_total{outcome}
	Tokens   *metrics.CounterVec // kpipulse_llm_tokens_total{direction}
	Latency  *metrics.Histogram  // kpipulse_llm_latency_seconds
	Rejected *metrics.Counter    // kpipulse_summaries_rejected_total
}

// NewMetrics registers the metrics on r (a private registry when nil).
func NewMetrics(r *metrics.Registry) *Metrics {
	if r == nil {
		r = metrics.NewRegistry()
	}
	return &Metrics{
		Requests: r.NewCounterVec("kpipulse_llm_requests_total", "Claude API summary requests by outcome (ok, refusal, max_tokens, invalid, ungrounded, http_error, retry_limit, timeout, network, budget_exhausted).", "outcome"),
		Tokens:   r.NewCounterVec("kpipulse_llm_tokens_total", "Claude API tokens by direction (input, output).", "direction"),
		Latency:  r.NewHistogram("kpipulse_llm_latency_seconds", "Claude API request latency, per attempt.", []float64{0.5, 1, 2, 4, 8, 15, 30}),
		Rejected: r.NewCounter("kpipulse_summaries_rejected_total", "AI summaries discarded because their numbers were not in the incident facts."),
	}
}

func (m *Metrics) request(outcome string) { m.Requests.With(outcome).Add(1) }

func (m *Metrics) tokens(in, out int) {
	if in > 0 {
		m.Tokens.With("input").Add(uint64(in))
	}
	if out > 0 {
		m.Tokens.With("output").Add(uint64(out))
	}
}
