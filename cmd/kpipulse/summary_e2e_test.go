package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ritzjosh08-wq/kpipulse/internal/config"
	"github.com/ritzjosh08-wq/kpipulse/internal/model"
	"github.com/ritzjosh08-wq/kpipulse/internal/summarize"
)

// groundedClaude is a fake Messages API that writes its summary from the
// facts in the request, so it passes the grounding check with real data.
func groundedClaude(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-api-key") != "sk-ant-e2e" {
			w.WriteHeader(401)
			return
		}
		var req struct {
			Messages []struct{ Content string } `json:"messages"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		msg := req.Messages[0].Content
		raw := msg[strings.Index(msg, "{") : strings.LastIndex(msg, "}")+1]
		var f summarize.IncidentFacts
		if err := json.Unmarshal([]byte(raw), &f); err != nil {
			t.Errorf("facts: %v", err)
		}
		where := "across segments"
		if len(f.DrillDown) > 0 {
			where = "in " + strings.Join(f.DrillDown, " / ")
		}
		text, _ := json.Marshal(map[string]any{
			"headline":         fmt.Sprintf("%s %s %v%% %s", f.Metric, f.Direction, math.Abs(f.DeviationPct), where),
			"narrative":        fmt.Sprintf("%s was %v against %v expected. The change is concentrated %s.", f.Metric, f.Actual, f.Expected, where),
			"likely_cause":     "Unclear from the facts alone; start with " + where + ".",
			"suggested_checks": []string{"Check recent changes " + where + ".", "Confirm " + f.Metric + " data is complete."},
		})
		json.NewEncoder(w).Encode(map[string]any{
			"model": "claude-opus-5-5", "stop_reason": "end_turn",
			"content": []map[string]any{{"type": "text", "text": string(text)}},
			"usage":   map[string]any{"input_tokens": 900, "output_tokens": 150},
		})
	}))
}

func TestEndToEndSummaries(t *testing.T) {
	claude := groundedClaude(t)
	defer claude.Close()
	var mu sync.Mutex
	var hooks []map[string]any
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var v map[string]any
		json.NewDecoder(r.Body).Decode(&v)
		mu.Lock()
		hooks = append(hooks, v)
		mu.Unlock()
	}))
	defer hook.Close()

	cfg := config.Default()
	cfg.DataDir = t.TempDir()
	cfg.Shards = 2
	cfg.Lateness = model.Duration(0)
	cfg.Server.PublicURL = "https://kpi.example"
	cfg.Alerts.Webhooks = []config.Webhook{{Name: "hook", URL: hook.URL}}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	app, base, stop := startAppWith(t, cfg, AppOptions{Version: "test", AnthropicKey: "sk-ant-e2e", LLMBaseURL: claude.URL})
	defer stop()

	// listen for the summary event before the incident exists
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, base+"/api/stream", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	gotEvent := make(chan summarize.Summary, 1)
	go func() {
		sc := bufio.NewScanner(resp.Body)
		sc.Buffer(make([]byte, 1<<20), 1<<20)
		event := ""
		for sc.Scan() {
			line := sc.Text()
			if strings.HasPrefix(line, "event: ") {
				event = strings.TrimPrefix(line, "event: ")
			}
			if event == "summary" && strings.HasPrefix(line, "data: ") {
				var d struct{ Summary summarize.Summary }
				json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &d)
				// the incident's headline settles on the revenue drop in
				// eu/mobile; earlier summaries may describe the error spike
				if d.Summary.Source == "claude" && strings.Contains(d.Summary.Headline, "revenue drop") {
					gotEvent <- d.Summary
					return
				}
			}
		}
	}()

	for _, p := range outage(420, 400) {
		if err := app.Pipe.SubmitWait(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	var sse summarize.Summary
	select {
	case sse = <-gotEvent:
	case <-time.After(15 * time.Second):
		t.Fatal("no AI summary over SSE")
	}
	if !strings.Contains(sse.Headline, "region=eu") && !strings.Contains(sse.Headline, "channel=mobile") || sse.Model != "claude-opus-5-5" {
		t.Errorf("sse summary %+v", sse)
	}

	var incidents []model.Incident
	getJSON(t, base+"/api/incidents", &incidents)
	var sum struct {
		Summary   summarize.Summary `json:"summary"`
		AIEnabled bool              `json:"ai_enabled"`
	}
	waitFor(t, "the AI summary on the endpoint", func() bool {
		getJSON(t, base+"/api/incidents/"+incidents[0].ID+"/summary", &sum)
		return sum.Summary.Source == "claude"
	})
	if !sum.AIEnabled {
		t.Error("ai_enabled false")
	}

	waitFor(t, "a webhook with a summary", func() bool {
		mu.Lock()
		defer mu.Unlock()
		for _, h := range hooks {
			s, _ := h["summary"].(map[string]any)
			if s != nil && s["headline"] != "" && strings.HasPrefix(fmt.Sprint(h["link"]), "https://kpi.example/incidents/INC-") {
				return true
			}
		}
		return false
	})

	mresp, err := http.Get(base + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(mresp.Body)
	mresp.Body.Close()
	for _, want := range []string{`kpipulse_llm_requests_total{outcome="ok"}`, `kpipulse_llm_tokens_total{direction="input"}`, "kpipulse_llm_latency_seconds_count", "kpipulse_summaries_rejected_total 0"} {
		if !strings.Contains(string(body), want) {
			t.Errorf("/metrics lacks %q", want)
		}
	}
	if strings.Contains(string(body), "sk-ant-e2e") {
		t.Fatal("key in /metrics")
	}
}
