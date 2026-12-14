package summarize

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Claude API request settings. The request shape follows
// https://platform.claude.com/docs/en/api/messages and
// https://platform.claude.com/docs/en/build-with-claude/structured-outputs.
const (
	DefaultBaseURL = "https://api.anthropic.com"
	DefaultModel   = "claude-opus-5-5"
	APIVersion     = "2026-10-21"
	// server-side refusal fallback: a declined request is re-run on the
	// recommended fallback model inside the same call
	fallbackBeta = "server-side-fallback-2026-07-01"
	maxTokens    = 8192
)

// Outcomes recorded in kpipulse_llm_requests_total{outcome}.
const (
	OutcomeOK         = "ok"
	OutcomeRefusal    = "refusal"
	OutcomeMaxTokens  = "max_tokens"
	OutcomeInvalid    = "invalid"    // unparseable or off-schema output
	OutcomeUngrounded = "ungrounded" // numbers not in the facts
	OutcomeHTTPError  = "http_error" // non-retryable status
	OutcomeRetryLimit = "retry_limit"
	OutcomeTimeout    = "timeout"
	OutcomeNetwork    = "network"
	OutcomeBudget     = "budget_exhausted"
)

// Outcomes lists every outcome label, for reports.
var Outcomes = []string{OutcomeOK, OutcomeRefusal, OutcomeMaxTokens, OutcomeInvalid, OutcomeUngrounded,
	OutcomeHTTPError, OutcomeRetryLimit, OutcomeTimeout, OutcomeNetwork, OutcomeBudget}

const systemPrompt = `You are a site reliability engineer writing the first summary an on-call engineer reads about a KPI incident.

Use only the facts in the user message. Every number you write must come from those facts (rounding is fine); do not compute new figures, totals or ratios. If the facts do not show a cause, say "unclear" rather than guessing.

Write:
- headline: one line, under 100 characters, naming the metric, the direction and size of the change, and the segment if one explains most of it.
- narrative: 2 to 4 plain sentences: what changed, when, how much, where it is concentrated, and which related metrics moved.
- likely_cause: one sentence, or "Unclear" with what is known.
- suggested_checks: 2 to 4 concrete things to check next, each naming the metric, segment or related metric involved.

No markdown, no greetings, no speculation about systems the facts do not mention.`

// summarySchema constrains the output (structured outputs). The result is
// still validated in Go.
var summarySchema = map[string]any{
	"type": "object",
	"properties": map[string]any{
		"headline":         map[string]any{"type": "string"},
		"narrative":        map[string]any{"type": "string"},
		"likely_cause":     map[string]any{"type": "string"},
		"suggested_checks": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
	},
	"required":             []string{"headline", "narrative", "likely_cause", "suggested_checks"},
	"additionalProperties": false,
}

// ClaudeConfig configures a ClaudeSummarizer.
type ClaudeConfig struct {
	APIKey          string // required; never logged
	Model           string // default DefaultModel
	Effort          string // output_config.effort; default "low"
	BaseURL         string // default DefaultBaseURL
	Timeout         time.Duration
	MaxRetries      int // retries of 429/5xx/529; default 2
	MaxCallsPerHour int // 0: unlimited
	HTTPClient      *http.Client
	Metrics         *Metrics
	Logger          *slog.Logger
	// for tests
	Now   func() time.Time
	Sleep func(ctx context.Context, d time.Duration) error
}

// ClaudeSummarizer asks the Claude Messages API for a summary and falls
// back to the template on any failure, refusal, invalid output or output
// that is not grounded in the facts. Summarize never returns an error.
type ClaudeSummarizer struct {
	cfg      ClaudeConfig
	template TemplateSummarizer
	budget   *budget
}

// NewClaude returns a ClaudeSummarizer with defaults filled in.
func NewClaude(cfg ClaudeConfig) *ClaudeSummarizer {
	if cfg.Model == "" {
		cfg.Model = DefaultModel
	}
	if cfg.Effort == "" {
		cfg.Effort = "low"
	}
	if cfg.BaseURL == "" {
		cfg.BaseURL = DefaultBaseURL
	}
	cfg.BaseURL = strings.TrimRight(cfg.BaseURL, "/")
	if cfg.Timeout <= 0 {
		cfg.Timeout = 15 * time.Second
	}
	if cfg.MaxRetries < 0 {
		cfg.MaxRetries = 0
	} else if cfg.MaxRetries == 0 {
		cfg.MaxRetries = 2
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{}
	}
	if cfg.Metrics == nil {
		cfg.Metrics = NewMetrics(nil)
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Sleep == nil {
		cfg.Sleep = sleepCtx
	}
	return &ClaudeSummarizer{
		cfg:      cfg,
		template: TemplateSummarizer{Now: cfg.Now},
		budget:   &budget{max: cfg.MaxCallsPerHour, now: cfg.Now},
	}
}

// Model is the configured model id.
func (c *ClaudeSummarizer) Model() string { return c.cfg.Model }

// Summarize implements Summarizer.
func (c *ClaudeSummarizer) Summarize(ctx context.Context, f IncidentFacts) (Summary, error) {
	s, outcome, err := c.generate(ctx, f)
	c.cfg.Metrics.request(outcome)
	if err != nil {
		c.cfg.Logger.Warn("ai summary unavailable; using template", "incident", f.IncidentID, "outcome", outcome, "err", err)
		return c.template.Summarize(ctx, f)
	}
	return s, nil
}

// errBudget is returned when the hourly call budget is spent.
var errBudget = errors.New("hourly LLM call budget exhausted")

// generate makes the call and returns the outcome to record.
func (c *ClaudeSummarizer) generate(ctx context.Context, f IncidentFacts) (Summary, string, error) {
	if !c.budget.take() {
		return Summary{}, OutcomeBudget, errBudget
	}
	resp, outcome, err := c.call(ctx, f)
	if err != nil {
		return Summary{}, outcome, err
	}
	c.cfg.Metrics.tokens(resp.Usage.InputTokens, resp.Usage.OutputTokens)

	// stop_reason first: content of a refused or truncated reply is not usable
	switch resp.StopReason {
	case "end_turn", "stop_sequence":
	case "refusal":
		return Summary{}, OutcomeRefusal, fmt.Errorf("model declined (%s)", resp.StopDetails.Category)
	case "max_tokens":
		return Summary{}, OutcomeMaxTokens, errors.New("reply cut off at max_tokens")
	default:
		return Summary{}, OutcomeInvalid, fmt.Errorf("unexpected stop_reason %q", resp.StopReason)
	}
	var text strings.Builder
	for _, b := range resp.Content {
		if b.Type == "text" {
			text.WriteString(b.Text)
		}
	}
	out, err := parseOutput(text.String())
	if err != nil {
		return Summary{}, OutcomeInvalid, err
	}
	s := Summary{
		Headline:        out.Headline,
		Narrative:       out.Narrative,
		LikelyCause:     out.LikelyCause,
		SuggestedChecks: out.SuggestedChecks,
		Source:          SourceClaude,
		Model:           resp.Model,
		GeneratedAt:     c.cfg.Now().UTC(),
		FactsHash:       f.Hash(),
	}
	if s.Model == "" {
		s.Model = c.cfg.Model
	}
	if bad := Ungrounded(s, f); len(bad) > 0 {
		c.cfg.Metrics.Rejected.Inc()
		c.cfg.Logger.Warn("discarded ungrounded ai summary", "incident", f.IncidentID, "numbers", strings.Join(bad, " "), "headline", s.Headline, "narrative", s.Narrative)
		return Summary{}, OutcomeUngrounded, fmt.Errorf("numbers not in the facts: %s", strings.Join(bad, ", "))
	}
	return s, OutcomeOK, nil
}

type apiRequest struct {
	Model        string          `json:"model"`
	MaxTokens    int             `json:"max_tokens"`
	System       string          `json:"system"`
	Messages     []apiMessage    `json:"messages"`
	OutputConfig apiOutputConfig `json:"output_config"`
	Fallbacks    string          `json:"fallbacks"`
}

type apiMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type apiOutputConfig struct {
	Effort string    `json:"effort"`
	Format apiFormat `json:"format"`
}

type apiFormat struct {
	Type   string         `json:"type"`
	Schema map[string]any `json:"schema"`
}

type apiResponse struct {
	Model       string `json:"model"`
	StopReason  string `json:"stop_reason"`
	StopDetails struct {
		Category string `json:"category"`
	} `json:"stop_details"`
	Content []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
	Usage struct {
		InputTokens  int `json:"input_tokens"`
		OutputTokens int `json:"output_tokens"`
	} `json:"usage"`
}

type apiError struct {
	Error struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	} `json:"error"`
}

func (c *ClaudeSummarizer) body(f IncidentFacts) []byte {
	b, _ := json.Marshal(apiRequest{
		Model:     c.cfg.Model,
		MaxTokens: maxTokens,
		System:    systemPrompt,
		Messages: []apiMessage{{Role: "user", Content: "Incident facts (JSON):\n" + string(f.JSON()) +
			"\n\nWrite the summary for the on-call engineer."}},
		OutputConfig: apiOutputConfig{Effort: c.cfg.Effort, Format: apiFormat{Type: "json_schema", Schema: summarySchema}},
		Fallbacks:    "default",
	})
	return b
}

// call POSTs /v1/messages, retrying 429, 5xx and 529 up to MaxRetries
// times with exponential backoff and jitter, honouring retry-after.
func (c *ClaudeSummarizer) call(ctx context.Context, f IncidentFacts) (*apiResponse, string, error) {
	body := c.body(f)
	var lastErr error
	for attempt := 0; ; attempt++ {
		resp, retryAfter, outcome, err := c.once(ctx, body)
		if err == nil {
			return resp, OutcomeOK, nil
		}
		lastErr = err
		if outcome != OutcomeRetryLimit || attempt >= c.cfg.MaxRetries {
			return nil, outcome, lastErr
		}
		wait := backoff(attempt)
		if retryAfter > wait {
			wait = retryAfter
		}
		if wait > 20*time.Second {
			wait = 20 * time.Second
		}
		c.cfg.Logger.Debug("claude api retry", "attempt", attempt+1, "wait", wait, "err", err)
		if err := c.cfg.Sleep(ctx, wait); err != nil {
			return nil, OutcomeTimeout, err
		}
	}
}

// once makes one attempt. A retryable failure reports OutcomeRetryLimit.
func (c *ClaudeSummarizer) once(ctx context.Context, body []byte) (*apiResponse, time.Duration, string, error) {
	ctx, cancel := context.WithTimeout(ctx, c.cfg.Timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.cfg.BaseURL+"/v1/messages", bytes.NewReader(body))
	if err != nil {
		return nil, 0, OutcomeNetwork, err
	}
	req.Header.Set("x-api-key", c.cfg.APIKey)
	req.Header.Set("anthropic-version", APIVersion)
	req.Header.Set("anthropic-beta", fallbackBeta)
	req.Header.Set("content-type", "application/json")

	start := c.cfg.Now()
	resp, err := c.cfg.HTTPClient.Do(req)
	c.cfg.Metrics.Latency.ObserveDuration(c.cfg.Now().Sub(start))
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, 0, OutcomeTimeout, fmt.Errorf("claude api: timed out after %s", c.cfg.Timeout)
		}
		if ctx.Err() != nil {
			return nil, 0, OutcomeTimeout, ctx.Err()
		}
		return nil, 0, OutcomeRetryLimit, fmt.Errorf("claude api: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		if ctx.Err() != nil {
			return nil, 0, OutcomeTimeout, fmt.Errorf("claude api: timed out after %s", c.cfg.Timeout)
		}
		return nil, 0, OutcomeRetryLimit, fmt.Errorf("claude api: reading reply: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		var e apiError
		_ = json.Unmarshal(raw, &e)
		err := fmt.Errorf("claude api: %s: %s %s", resp.Status, e.Error.Type, e.Error.Message)
		switch resp.StatusCode {
		case http.StatusTooManyRequests, 500, 502, 503, 504, 529:
			return nil, retryAfter(resp.Header.Get("retry-after")), OutcomeRetryLimit, err
		}
		return nil, 0, OutcomeHTTPError, err
	}
	var out apiResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, 0, OutcomeInvalid, fmt.Errorf("claude api: decoding reply: %w", err)
	}
	return &out, 0, OutcomeOK, nil
}

// output is what the model must return.
type output struct {
	Headline        string   `json:"headline"`
	Narrative       string   `json:"narrative"`
	LikelyCause     string   `json:"likely_cause"`
	SuggestedChecks []string `json:"suggested_checks"`
}

// parseOutput decodes and validates the model's JSON.
func parseOutput(text string) (output, error) {
	var o output
	dec := json.NewDecoder(strings.NewReader(strings.TrimSpace(text)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&o); err != nil {
		return o, fmt.Errorf("output is not the expected JSON: %w", err)
	}
	if dec.More() {
		return o, errors.New("output has trailing data")
	}
	o.Headline, o.Narrative, o.LikelyCause = strings.TrimSpace(o.Headline), strings.TrimSpace(o.Narrative), strings.TrimSpace(o.LikelyCause)
	switch {
	case o.Headline == "" || len(o.Headline) > 160 || strings.Contains(o.Headline, "\n"):
		return o, errors.New("headline missing, multi-line or too long")
	case o.Narrative == "" || len(o.Narrative) > 1200:
		return o, errors.New("narrative missing or too long")
	case sentences(o.Narrative) > 5:
		return o, fmt.Errorf("narrative has %d sentences, want 2 to 4", sentences(o.Narrative))
	case o.LikelyCause == "" || len(o.LikelyCause) > 400:
		return o, errors.New("likely_cause missing or too long")
	case len(o.SuggestedChecks) == 0 || len(o.SuggestedChecks) > 5:
		return o, fmt.Errorf("%d suggested checks, want 1 to 5", len(o.SuggestedChecks))
	}
	for i, c := range o.SuggestedChecks {
		if o.SuggestedChecks[i] = strings.TrimSpace(c); o.SuggestedChecks[i] == "" || len(c) > 300 {
			return o, errors.New("empty or overlong suggested check")
		}
	}
	return o, nil
}

// sentences counts sentence ends, ignoring decimals such as 0.91.
func sentences(s string) int {
	n := 0
	for i := 0; i < len(s); i++ {
		if (s[i] == '.' || s[i] == '!' || s[i] == '?') && (i == len(s)-1 || s[i+1] == ' ' || s[i+1] == '\n') {
			n++
		}
	}
	return n
}

func backoff(attempt int) time.Duration {
	base := 500 * time.Millisecond << attempt
	return base/2 + time.Duration(rand.Int64N(int64(base)))
}

// retryAfter parses a retry-after header in seconds.
func retryAfter(v string) time.Duration {
	secs, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
	if err != nil || secs < 0 {
		return 0
	}
	return time.Duration(secs * float64(time.Second))
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// budget allows at most max calls in any rolling hour.
type budget struct {
	mu    sync.Mutex
	max   int
	now   func() time.Time
	calls []time.Time
}

func (b *budget) take() bool {
	if b.max <= 0 {
		return true
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	keep := b.calls[:0]
	for _, t := range b.calls {
		if now.Sub(t) < time.Hour {
			keep = append(keep, t)
		}
	}
	b.calls = keep
	if len(b.calls) >= b.max {
		return false
	}
	b.calls = append(b.calls, now)
	return true
}

// Remaining reports calls left in the current hour (-1: unlimited).
func (c *ClaudeSummarizer) Remaining() int {
	b := c.budget
	if b.max <= 0 {
		return -1
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	n := 0
	for _, t := range b.calls {
		if b.now().Sub(t) < time.Hour {
			n++
		}
	}
	return b.max - n
}
