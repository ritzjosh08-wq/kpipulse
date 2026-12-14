package eval

import (
	"context"
	"strings"
	"time"

	"github.com/ritzjosh08-wq/kpipulse/internal/metrics"
	"github.com/ritzjosh08-wq/kpipulse/internal/summarize"
)

// Price per million tokens used for the cost estimate (Claude Opus 5.5
// list price; other models report the same token counts).
const (
	PriceInputPerMTok  = 4.0
	PriceOutputPerMTok = 20.0
)

// LLMResult scores incident summaries on the localized anomalies the
// pipeline explained.
type LLMResult struct {
	Model     string            `json:"model"`
	Incidents int               `json:"incidents"`
	Outcomes  map[string]uint64 `json:"outcomes"` // API calls by outcome
	// GroundedRate: of the model's parsed answers, the share that passed
	// the grounding check (every number, time and segment in the facts).
	GroundedRate float64 `json:"grounded_rate"`
	// NamesTruth: share of the summaries shown (AI, or the template when
	// the AI answer was discarded) naming the true root segment;
	// TemplateNamesTruth is the same for the template alone.
	NamesTruth         float64 `json:"names_true_segment"`
	TemplateNamesTruth float64 `json:"template_names_true_segment"`
	InputTokens        uint64  `json:"input_tokens"`
	OutputTokens       uint64  `json:"output_tokens"`
	TokensPerSummary   float64 `json:"tokens_per_summary"`
	CostUSD            float64 `json:"cost_usd"`
	LatencyP50         float64 `json:"latency_p50_seconds"`
}

// Summarize runs the summarizer built by newSum (given a metrics
// registry) over every explained localized anomaly in r.
func Summarize(ctx context.Context, m Manifest, r *Result, newSum func(*summarize.Metrics) (summarize.Summarizer, string)) LLMResult {
	reg := metrics.NewRegistry()
	sm := summarize.NewMetrics(reg)
	sum, model := newSum(sm)
	tmpl := summarize.TemplateSummarizer{}
	out := LLMResult{Model: model, Outcomes: map[string]uint64{}}
	var named, tnamed int
	var lat []float64
	for _, s := range m.Seeds {
		incs, ok := r.Incidents[s.Seed]
		if !ok {
			continue
		}
		for _, e := range s.Events {
			if !e.IsAnomaly || e.Root == "" {
				continue
			}
			in := incidentFor(e, incs)
			if in == nil || in.RootCause == nil {
				continue
			}
			out.Incidents++
			f := summarize.FactsFrom(in, Step)
			began := time.Now()
			got, _ := sum.Summarize(ctx, f)
			lat = append(lat, time.Since(began).Seconds())
			if namesSegment(got, e.Root) {
				named++
			}
			if t, _ := tmpl.Summarize(ctx, f); namesSegment(t, e.Root) {
				tnamed++
			}
		}
	}
	for _, o := range summarize.Outcomes {
		if n := sm.Requests.With(o).Load(); n > 0 {
			out.Outcomes[o] = n
		}
	}
	ok, ungrounded := out.Outcomes[summarize.OutcomeOK], out.Outcomes[summarize.OutcomeUngrounded]
	if ok+ungrounded > 0 {
		out.GroundedRate = round3(float64(ok) / float64(ok+ungrounded))
	}
	out.InputTokens, out.OutputTokens = sm.Tokens.With("input").Load(), sm.Tokens.With("output").Load()
	if calls := ok + ungrounded + out.Outcomes[summarize.OutcomeRefusal] + out.Outcomes[summarize.OutcomeMaxTokens] + out.Outcomes[summarize.OutcomeInvalid]; calls > 0 {
		out.TokensPerSummary = float64((out.InputTokens+out.OutputTokens)*10/calls) / 10
	}
	out.CostUSD = float64(int((float64(out.InputTokens)*PriceInputPerMTok+float64(out.OutputTokens)*PriceOutputPerMTok)/1e6*10000+0.5)) / 10000
	if out.Incidents > 0 {
		out.NamesTruth = round3(float64(named) / float64(out.Incidents))
		out.TemplateNamesTruth = round3(float64(tnamed) / float64(out.Incidents))
	}
	out.LatencyP50 = quantile(lat, 0.5)
	return out
}

// namesSegment reports whether a summary's text names every dimension of
// the true segment (a device implies its channel, as in scoring).
func namesSegment(s summarize.Summary, root string) bool {
	text := strings.ToLower(strings.Join([]string{s.Headline, s.Narrative, s.LikelyCause}, " "))
	text = strings.ReplaceAll(text, " = ", "=")
	for _, part := range strings.Split(rootKey(root), "/") {
		if !strings.Contains(text, part) {
			return false
		}
	}
	return true
}
