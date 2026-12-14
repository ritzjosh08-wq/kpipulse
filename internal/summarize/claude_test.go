package summarize

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ritzjosh08-wq/kpipulse/internal/metrics"
)

const testKey = "sk-ant-test-0123456789"

// reply builds a Messages API response body.
func reply(stop string, text string) string {
	b, _ := json.Marshal(map[string]any{
		"id": "msg_1", "type": "message", "role": "assistant", "model": "claude-opus-5-5",
		"content":     []map[string]any{{"type": "thinking", "thinking": ""}, {"type": "text", "text": text}},
		"stop_reason": stop, "stop_details": map[string]any{"category": "cyber"},
		"usage": map[string]any{"input_tokens": 812, "output_tokens": 143},
	})
	return string(b)
}

func goodText(t *testing.T) string {
	b, _ := json.Marshal(output{
		Headline:        "checkout_conversion down 31.8% in region=eu",
		Narrative:       "From 14:05 UTC checkout_conversion fell to 0.0219 against 0.0321 expected. region=eu explains 81.2% of the drop. payment_errors moved 2 minutes earlier (r = -0.91).",
		LikelyCause:     "A payment problem specific to region=eu, mobile.",
		SuggestedChecks: []string{"Check payment provider errors for region=eu since 14:05.", "Compare payment_errors by channel."},
	})
	return string(b)
}

type step struct {
	status int
	header map[string]string
	body   string
	delay  time.Duration
}

// fakeAPI serves the steps in order and records requests.
type fakeAPI struct {
	t     *testing.T
	mu    sync.Mutex
	steps []step
	calls atomic.Int32
	reqs  [][]byte
}

func (f *fakeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	n := int(f.calls.Add(1)) - 1
	b, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	f.reqs = append(f.reqs, b)
	f.mu.Unlock()
	if r.URL.Path != "/v1/messages" || r.Method != http.MethodPost {
		f.t.Errorf("%s %s", r.Method, r.URL.Path)
	}
	for k, v := range map[string]string{"x-api-key": testKey, "anthropic-version": "2026-10-21", "content-type": "application/json", "anthropic-beta": "server-side-fallback-2026-07-01"} {
		if got := r.Header.Get(k); got != v {
			f.t.Errorf("header %s = %q, want %q", k, got, v)
		}
	}
	if n >= len(f.steps) {
		f.t.Errorf("unexpected call %d", n+1)
		w.WriteHeader(500)
		return
	}
	s := f.steps[n]
	if s.delay > 0 {
		select {
		case <-time.After(s.delay):
		case <-r.Context().Done():
			return
		}
	}
	for k, v := range s.header {
		w.Header().Set(k, v)
	}
	w.WriteHeader(s.status)
	io.WriteString(w, s.body)
}

func TestClaudeSummarizer(t *testing.T) {
	facts := FactsFrom(loadIncident(t, "localized_drop"), time.Minute)
	ungrounded, _ := json.Marshal(output{Headline: "checkout_conversion down 45%", Narrative: "About 1,200 orders were lost.", LikelyCause: "Unclear.", SuggestedChecks: []string{"Check payments."}})
	offSchema := `{"headline":"x","narrative":"y.","likely_cause":"z","suggested_checks":["a"],"confidence":0.9}`

	tests := []struct {
		name        string
		steps       []step
		budget      int
		timeout     time.Duration
		wantSource  string
		wantOutcome string
		wantCalls   int
		wantSleeps  []time.Duration // retry waits, if exact
		wantTokens  bool
	}{
		{name: "success", steps: []step{{status: 200, body: reply("end_turn", goodText(t))}},
			wantSource: SourceClaude, wantOutcome: OutcomeOK, wantCalls: 1, wantTokens: true},
		{name: "refusal falls back", steps: []step{{status: 200, body: reply("refusal", "")}},
			wantSource: SourceTemplate, wantOutcome: OutcomeRefusal, wantCalls: 1, wantTokens: true},
		{name: "max_tokens falls back", steps: []step{{status: 200, body: reply("max_tokens", `{"headline":`)}},
			wantSource: SourceTemplate, wantOutcome: OutcomeMaxTokens, wantCalls: 1},
		{name: "malformed JSON text", steps: []step{{status: 200, body: reply("end_turn", "Here is the summary: checkout dropped")}},
			wantSource: SourceTemplate, wantOutcome: OutcomeInvalid, wantCalls: 1},
		{name: "extra field is a schema mismatch", steps: []step{{status: 200, body: reply("end_turn", offSchema)}},
			wantSource: SourceTemplate, wantOutcome: OutcomeInvalid, wantCalls: 1},
		{name: "malformed API body", steps: []step{{status: 200, body: `{"content": [`}},
			wantSource: SourceTemplate, wantOutcome: OutcomeInvalid, wantCalls: 1},
		{name: "ungrounded numbers rejected", steps: []step{{status: 200, body: reply("end_turn", string(ungrounded))}},
			wantSource: SourceTemplate, wantOutcome: OutcomeUngrounded, wantCalls: 1},
		{name: "429 then success honours retry-after", steps: []step{
			{status: 429, header: map[string]string{"retry-after": "3"}, body: `{"type":"error","error":{"type":"rate_limit_error","message":"slow down"}}`},
			{status: 200, body: reply("end_turn", goodText(t))}},
			wantSource: SourceClaude, wantOutcome: OutcomeOK, wantCalls: 2, wantSleeps: []time.Duration{3 * time.Second}},
		{name: "529 three times gives up", steps: []step{{status: 529}, {status: 503}, {status: 529}},
			wantSource: SourceTemplate, wantOutcome: OutcomeRetryLimit, wantCalls: 3},
		{name: "400 is not retried", steps: []step{{status: 400, body: `{"type":"error","error":{"type":"invalid_request_error","message":"bad"}}`}},
			wantSource: SourceTemplate, wantOutcome: OutcomeHTTPError, wantCalls: 1},
		{name: "timeout", steps: []step{{status: 200, delay: 2 * time.Second, body: reply("end_turn", goodText(t))}}, timeout: 50 * time.Millisecond,
			wantSource: SourceTemplate, wantOutcome: OutcomeTimeout, wantCalls: 1},
		{name: "budget exhausted makes no call", budget: -1,
			wantSource: SourceTemplate, wantOutcome: OutcomeBudget, wantCalls: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			api := &fakeAPI{t: t, steps: tt.steps}
			srv := httptest.NewServer(api)
			defer srv.Close()
			reg := metrics.NewRegistry()
			var logs bytes.Buffer
			var sleeps []time.Duration
			cfg := ClaudeConfig{
				APIKey: testKey, BaseURL: srv.URL, Timeout: tt.timeout, MaxCallsPerHour: tt.budget,
				Metrics: NewMetrics(reg), Logger: slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
				Now:   fixedNow,
				Sleep: func(_ context.Context, d time.Duration) error { sleeps = append(sleeps, d); return nil },
			}
			c := NewClaude(cfg)
			if tt.budget < 0 { // spend the budget first
				c.budget.max = 1
				c.budget.calls = []time.Time{fixedNow()}
			}
			s, err := c.Summarize(context.Background(), facts)
			if err != nil {
				t.Fatal(err)
			}
			if s.Source != tt.wantSource || s.Headline == "" || s.FactsHash != facts.Hash() {
				t.Errorf("summary %+v", s)
			}
			if tt.wantSource == SourceClaude && s.Model != "claude-opus-5-5" {
				t.Errorf("model %q", s.Model)
			}
			if got := int(api.calls.Load()); got != tt.wantCalls {
				t.Errorf("calls = %d, want %d", got, tt.wantCalls)
			}
			if got := c.cfg.Metrics.Requests.With(tt.wantOutcome).Load(); got != 1 {
				t.Errorf("llm_requests_total{outcome=%q} = %d", tt.wantOutcome, got)
			}
			if tt.wantOutcome == OutcomeUngrounded && c.cfg.Metrics.Rejected.Value() != 1 {
				t.Error("summaries_rejected_total not incremented")
			}
			if tt.wantTokens && (c.cfg.Metrics.Tokens.With("input").Load() != 812 || c.cfg.Metrics.Tokens.With("output").Load() != 143) {
				t.Error("token counters")
			}
			if tt.wantSleeps != nil && (len(sleeps) != len(tt.wantSleeps) || sleeps[0] != tt.wantSleeps[0]) {
				t.Errorf("sleeps %v, want %v", sleeps, tt.wantSleeps)
			}
			if len(sleeps) > tt.wantCalls {
				t.Errorf("slept %d times for %d calls", len(sleeps), tt.wantCalls)
			}
			var exp bytes.Buffer
			reg.WriteTo(&exp)
			if strings.Contains(logs.String(), testKey) || strings.Contains(exp.String(), testKey) {
				t.Fatal("API key leaked into logs or metrics")
			}
		})
	}
}

// TestRequestShape checks the body against the current Messages API:
// structured outputs and effort under output_config, no sampling
// parameters, no thinking config, no assistant prefill.
func TestRequestShape(t *testing.T) {
	facts := FactsFrom(loadIncident(t, "localized_drop"), time.Minute)
	c := NewClaude(ClaudeConfig{APIKey: testKey, Effort: "medium"})
	var body map[string]any
	if err := json.Unmarshal(c.body(facts), &body); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"temperature", "top_p", "top_k", "thinking", "output_format"} {
		if _, ok := body[k]; ok {
			t.Errorf("request sends %q", k)
		}
	}
	if body["model"] != "claude-opus-5-5" || body["fallbacks"] != "default" || body["max_tokens"].(float64) < 1024 {
		t.Errorf("model/fallbacks/max_tokens: %v %v %v", body["model"], body["fallbacks"], body["max_tokens"])
	}
	oc := body["output_config"].(map[string]any)
	format := oc["format"].(map[string]any)
	schema := format["schema"].(map[string]any)
	if oc["effort"] != "medium" || format["type"] != "json_schema" || schema["additionalProperties"] != false {
		t.Errorf("output_config %v", oc)
	}
	msgs := body["messages"].([]any)
	if len(msgs) != 1 || msgs[0].(map[string]any)["role"] != "user" {
		t.Errorf("messages must be one user turn (no prefill): %v", msgs)
	}
	content := msgs[0].(map[string]any)["content"].(string)
	if !strings.Contains(content, string(facts.JSON())) || strings.Contains(content, "lower") {
		t.Error("user message must carry exactly the facts JSON")
	}
	if s, _ := body["system"].(string); !strings.Contains(s, "unclear") || !strings.Contains(s, "2 to 4") {
		t.Error("system prompt")
	}
}

func TestParseOutput(t *testing.T) {
	ok := `{"headline":"h","narrative":"One. Two at 0.91.","likely_cause":"c","suggested_checks":["a","b"]}`
	tests := []struct {
		name, in string
		wantErr  bool
	}{
		{"valid", ok, false},
		{"missing field", `{"headline":"h","narrative":"n.","suggested_checks":["a"]}`, true},
		{"unknown field", `{"headline":"h","narrative":"n.","likely_cause":"c","suggested_checks":["a"],"x":1}`, true},
		{"trailing data", ok + ` {}`, true},
		{"no checks", `{"headline":"h","narrative":"n.","likely_cause":"c","suggested_checks":[]}`, true},
		{"too many sentences", `{"headline":"h","narrative":"A. B. C. D. E. F.","likely_cause":"c","suggested_checks":["a"]}`, true},
		{"multi-line headline", `{"headline":"h\nx","narrative":"n.","likely_cause":"c","suggested_checks":["a"]}`, true},
		{"not JSON", `Sure! Here you go`, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := parseOutput(tt.in); (err != nil) != tt.wantErr {
				t.Errorf("err = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestBudget(t *testing.T) {
	now := fixedNow()
	b := &budget{max: 2, now: func() time.Time { return now }}
	if got := []bool{b.take(), b.take(), b.take()}; !got[0] || !got[1] || got[2] {
		t.Fatalf("budget of 2 per hour: %v", got)
	}
	now = now.Add(time.Hour)
	if !b.take() {
		t.Fatal("budget did not roll over")
	}
	if (&budget{}).take() != true {
		t.Fatal("zero max is unlimited")
	}
}

func TestNewFactory(t *testing.T) {
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, nil))
	if _, ok := New("", ClaudeConfig{}, log).(TemplateSummarizer); !ok {
		t.Error("no key must give the template")
	}
	if strings.Count(logs.String(), "\n") != 1 || !strings.Contains(logs.String(), "ai summaries off") {
		t.Errorf("want one info line, got %q", logs.String())
	}
	logs.Reset()
	if _, ok := New(testKey, ClaudeConfig{}, log).(*ClaudeSummarizer); !ok {
		t.Error("key must give Claude")
	}
	if strings.Contains(logs.String(), testKey) {
		t.Fatal("key logged")
	}
}

func newServer(t *testing.T, h http.Handler) string {
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv.URL
}
