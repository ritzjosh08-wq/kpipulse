package alert

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ritzjosh08-wq/kpipulse/internal/model"
	"github.com/ritzjosh08-wq/kpipulse/internal/summarize"
)

func slackIncident() model.Incident {
	ts := time.Date(2026, 12, 14, 14, 20, 0, 0, time.UTC)
	return model.Incident{ID: "INC-0042", State: model.StateOpen, Severity: model.SeverityCritical, Start: ts, End: ts, Metrics: []string{"checkout_conversion"},
		Anomalies: []model.Anomaly{{Metric: "checkout_conversion", TS: ts, Value: 0.0219, Expected: 0.0321, Score: -8.7, Detector: "ewma+cusum"}}}
}

func TestSlackPayload(t *testing.T) {
	ai := &summarize.Summary{Headline: "checkout_conversion down 31.8% in <eu> & mobile", Narrative: "It fell.", LikelyCause: "Payments <psp> & co.",
		SuggestedChecks: []string{"Check the PSP."}, Source: "claude", Model: "claude-opus-5-5"}
	tests := []struct {
		name  string
		n     Notification
		want  []string
		avoid []string
	}{
		{"ai summary with link", Notification{Kind: "opened", Incident: slackIncident(), Summary: ai, Link: "https://kpi.example/incidents/INC-0042"},
			[]string{`"type":"header"`, ":red_circle: checkout_conversion down 31.8% in <eu> & mobile", "checkout_conversion down 31.8% in &lt;eu&gt; &amp; mobile", "*Actual vs expected*\n0.0219 vs 0.0321 (-31.8%)",
				"*Likely cause*\nPayments &lt;psp&gt; &amp; co.", "• Check the PSP.", "AI summary · claude-opus-5-5", `"url":"https://kpi.example/incidents/INC-0042"`, "*Status*\nopen (opened)"}, nil},
		{"no summary falls back to the template, no link button", Notification{Kind: "opened", Incident: slackIncident()},
			[]string{"Template summary", "checkout_conversion dropped 31.8%"}, []string{`"actions"`}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b, err := SlackPayload(tt.n)
			if err != nil {
				t.Fatal(err)
			}
			var v struct {
				Text   string            `json:"text"`
				Blocks []json.RawMessage `json:"blocks"`
			}
			if err := json.Unmarshal(b, &v); err != nil || v.Text == "" || len(v.Blocks) < 4 {
				t.Fatalf("payload %s (%v)", b, err)
			}
			// compare against the decoded strings, not JSON escapes
			var flat strings.Builder
			var walk func(any)
			walk = func(x any) {
				switch y := x.(type) {
				case string:
					flat.WriteString(y + "\n")
				case map[string]any:
					for k, e := range y {
						if k == "type" || k == "url" {
							flat.WriteString(`"` + k + `":"` + e.(string) + "\"\n")
							continue
						}
						walk(e)
					}
				case []any:
					for _, e := range y {
						walk(e)
					}
				}
			}
			var m any
			json.Unmarshal(b, &m)
			walk(m)
			for _, w := range tt.want {
				if !strings.Contains(flat.String(), w) {
					t.Errorf("missing %q in\n%s", w, flat.String())
				}
			}
			for _, a := range tt.avoid {
				if strings.Contains(string(b), a) {
					t.Errorf("unexpected %q", a)
				}
			}
		})
	}
}

func TestWebhookFormats(t *testing.T) {
	for _, format := range []string{"", "slack"} {
		t.Run("format="+format, func(t *testing.T) {
			var got []byte
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { got, _ = io.ReadAll(r.Body) }))
			defer srv.Close()
			n := Notification{Kind: "opened", Incident: slackIncident(), Summary: &summarize.Summary{Headline: "h", Source: "template"}}
			if err := (&WebhookSink{URL: srv.URL, Format: format}).Send(context.Background(), n); err != nil {
				t.Fatal(err)
			}
			isSlack := strings.Contains(string(got), `"blocks"`)
			hasSummary := strings.Contains(string(got), `"summary":{"headline":"h"`)
			if (format == "slack") != isSlack || (format == "") != hasSummary {
				t.Errorf("body %s", got)
			}
		})
	}
}
