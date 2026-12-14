package api

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ritzjosh08-wq/kpipulse/internal/config"
	"github.com/ritzjosh08-wq/kpipulse/internal/summarize"
)

// fakeClaude answers every Messages call with a grounded summary of the
// test incident (revenue 40 vs 100 expected).
func fakeClaude(t *testing.T, calls *atomic.Int32) string {
	t.Helper()
	text, _ := json.Marshal(map[string]any{
		"headline": "revenue down 60% (critical)", "narrative": "revenue was 40 against 100 expected. The drill-down points to region=eu.",
		"likely_cause": "Unclear; the change sits in region=eu.", "suggested_checks": []string{"Check region=eu deploys.", "Confirm revenue data is complete."},
	})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		io.Copy(io.Discard, r.Body)
		json.NewEncoder(w).Encode(map[string]any{
			"model": "claude-opus-5-5", "stop_reason": "end_turn",
			"content": []map[string]any{{"type": "text", "text": string(text)}},
			"usage":   map[string]any{"input_tokens": 700, "output_tokens": 120},
		})
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func withSummaries(t *testing.T, mutate func(*config.Config), ai bool, calls *atomic.Int32) (*Server, string) {
	t.Helper()
	s, am, _ := newTestServer(t, mutate)
	var sum summarize.Summarizer = summarize.TemplateSummarizer{}
	if ai {
		sum = summarize.NewClaude(summarize.ClaudeConfig{APIKey: "sk-ant-test", BaseURL: fakeClaude(t, calls), MaxCallsPerHour: 2})
	}
	svc := summarize.NewService(summarize.ServiceOptions{Summarizer: sum})
	t.Cleanup(svc.Close)
	s.opts.Summaries = svc
	return s, am.List("", 1)[0].ID
}

func decode[T any](t *testing.T, rec *httptest.ResponseRecorder) T {
	t.Helper()
	var v T
	if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
		t.Fatalf("%v: %s", err, rec.Body)
	}
	return v
}

func TestSummaryRoutes(t *testing.T) {
	t.Run("off: no field, 404", func(t *testing.T) {
		s, am, _ := newTestServer(t, nil)
		id := am.List("", 1)[0].ID
		if rec := do(s.Handler(), "GET", "/api/incidents/"+id+"/summary", ""); rec.Code != 404 {
			t.Errorf("summary %d", rec.Code)
		}
		if rec := do(s.Handler(), "GET", "/api/incidents/"+id, ""); strings.Contains(rec.Body.String(), `"summary":{`) {
			t.Error("summary field without a service")
		}
	})

	t.Run("template only", func(t *testing.T) {
		s, id := withSummaries(t, nil, false, nil)
		h := s.Handler()
		got := decode[summaryResponse](t, do(h, "GET", "/api/incidents/"+id+"/summary", ""))
		if got.Summary.Source != "template" || got.Pending || got.AIEnabled || !strings.Contains(got.Summary.Headline, "revenue dropped 60%") {
			t.Errorf("%+v", got)
		}
		inc := decode[incidentView](t, do(h, "GET", "/api/incidents/"+id, ""))
		if inc.ID != id || inc.Summary == nil || inc.Summary.Headline != got.Summary.Headline {
			t.Errorf("incident view %+v", inc)
		}
		list := decode[[]incidentView](t, do(h, "GET", "/api/incidents", ""))
		if len(list) != 1 || list[0].Summary == nil {
			t.Errorf("list %+v", list)
		}
		if rec := do(h, "POST", "/api/incidents/"+id+"/summary:regenerate", ""); rec.Code != 409 {
			t.Errorf("regenerate without AI: %d", rec.Code)
		}
		if rec := do(h, "GET", "/api/incidents/nope/summary", ""); rec.Code != 404 {
			t.Errorf("unknown incident %d", rec.Code)
		}
	})

	t.Run("ai: template first, then claude; regenerate throttled", func(t *testing.T) {
		var calls atomic.Int32
		s, id := withSummaries(t, nil, true, &calls)
		h := s.Handler()
		// lists never ask for AI summaries
		do(h, "GET", "/api/incidents", "")
		if calls.Load() != 0 {
			t.Fatal("listing incidents called the API")
		}
		first := decode[summaryResponse](t, do(h, "GET", "/api/incidents/"+id+"/summary", ""))
		if first.Summary.Source != "template" || !first.Pending || !first.AIEnabled || first.Model != "claude-opus-5-5" {
			t.Fatalf("first %+v", first)
		}
		deadline := time.Now().Add(5 * time.Second)
		var got summaryResponse
		for {
			got = decode[summaryResponse](t, do(h, "GET", "/api/incidents/"+id+"/summary", ""))
			if got.Summary.Source == "claude" || time.Now().After(deadline) {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if got.Summary.Source != "claude" || got.Pending || calls.Load() != 1 {
			t.Fatalf("after: %+v calls=%d", got, calls.Load())
		}
		if rec := do(h, "POST", "/api/incidents/"+id+"/summary:regenerate", ""); rec.Code != 202 {
			t.Fatalf("regenerate %d %s", rec.Code, rec.Body)
		}
		rec := do(h, "POST", "/api/incidents/"+id+"/summary:regenerate", "")
		if rec.Code != 429 || rec.Header().Get("Retry-After") == "" {
			t.Errorf("second regenerate %d", rec.Code)
		}
	})

	t.Run("public mode: spent budget refuses regenerate", func(t *testing.T) {
		var calls atomic.Int32
		s, id := withSummaries(t, func(c *config.Config) { c.Public.Enabled = true; c.Public.RateLimit = 0 }, true, &calls)
		h := s.Handler()
		// spend the budget of 2
		for i := 0; i < 2; i++ {
			s.opts.Summaries.Regenerate(s.facts(mustGet(t, s, id).Incident))
			deadline := time.Now().Add(5 * time.Second)
			for calls.Load() < int32(i+1) && time.Now().Before(deadline) {
				time.Sleep(5 * time.Millisecond)
			}
			time.Sleep(20 * time.Millisecond)
		}
		rec := do(h, "POST", "/api/incidents/"+id+"/summary:regenerate", "")
		if rec.Code != 429 || !strings.Contains(rec.Body.String(), "budget") {
			t.Errorf("%d %s", rec.Code, rec.Body)
		}
	})
}

func mustGet(t *testing.T, s *Server, id string) (in incidentView) {
	t.Helper()
	inc, ok := s.opts.Alerts.Get(id)
	if !ok {
		t.Fatal("no incident")
	}
	return incidentView{Incident: inc}
}
