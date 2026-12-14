package alert

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/ritzjosh08-wq/kpipulse/internal/summarize"
)

// slackEscape escapes the three characters Slack mrkdwn treats as markup.
func slackEscape(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(s)
}

func trunc(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n-1]) + "…"
	}
	return s
}

type slackText struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type slackBlock struct {
	Type     string      `json:"type"`
	Text     *slackText  `json:"text,omitempty"`
	Fields   []slackText `json:"fields,omitempty"`
	Elements []any       `json:"elements,omitempty"`
}

// SlackPayload renders a notification as a Slack incoming-webhook message
// (Block Kit): headline, narrative, key numbers, likely cause, checks and
// a link to the incident.
func SlackPayload(n Notification) ([]byte, error) {
	in := n.Incident
	f := summarize.FactsFrom(&in, time.Minute) // numbers only; lag/duration unused
	sum := n.Summary
	if sum == nil {
		t, _ := summarize.TemplateSummarizer{}.Summarize(context.Background(), f)
		sum = &t
	}
	icon := map[string]string{"critical": ":red_circle:", "warning": ":large_orange_circle:", "info": ":large_blue_circle:"}[f.Severity]
	headline := strings.TrimSpace(icon + " " + sum.Headline)

	blocks := []slackBlock{
		{Type: "header", Text: &slackText{"plain_text", trunc(headline, 150)}},
		{Type: "section", Text: &slackText{"mrkdwn", trunc(slackEscape(sum.Narrative), 3000)}},
		{Type: "section", Fields: []slackText{
			{"mrkdwn", "*Metric*\n" + slackEscape(f.Metric)},
			{"mrkdwn", fmt.Sprintf("*Actual vs expected*\n%s vs %s (%s%%)", fnum(f.Actual), fnum(f.Expected), signedNum(f.DeviationPct))},
			{"mrkdwn", "*Severity*\n" + f.Severity},
			{"mrkdwn", fmt.Sprintf("*Status*\n%s (%s)", f.Status, slackEscape(n.Kind))},
		}},
	}
	if sum.LikelyCause != "" {
		blocks = append(blocks, slackBlock{Type: "section", Text: &slackText{"mrkdwn", trunc("*Likely cause*\n"+slackEscape(sum.LikelyCause), 3000)}})
	}
	if len(sum.SuggestedChecks) > 0 {
		var b strings.Builder
		b.WriteString("*Check next*")
		for _, c := range sum.SuggestedChecks {
			b.WriteString("\n• " + slackEscape(c))
		}
		blocks = append(blocks, slackBlock{Type: "section", Text: &slackText{"mrkdwn", trunc(b.String(), 3000)}})
	}
	source := "Template summary"
	if sum.Source == summarize.SourceClaude {
		source = "AI summary · " + sum.Model
	}
	blocks = append(blocks, slackBlock{Type: "context", Elements: []any{slackText{"mrkdwn", slackEscape(source + " · KPI Pulse incident " + in.ID)}}})
	if n.Link != "" {
		blocks = append(blocks, slackBlock{Type: "actions", Elements: []any{map[string]any{
			"type": "button", "text": slackText{"plain_text", "Open incident"}, "url": n.Link,
		}}})
	}
	// top-level text is the notification fallback and is read as mrkdwn
	return json.Marshal(map[string]any{"text": slackEscape(headline), "blocks": blocks})
}

func fnum(x float64) string { return strconv.FormatFloat(x, 'f', -1, 64) }

func signedNum(x float64) string {
	if x > 0 {
		return "+" + fnum(x)
	}
	return fnum(math.Copysign(math.Abs(x), x))
}
