package summarize

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

// TemplateSummarizer writes a deterministic summary from the facts alone.
// It needs no network and never fails.
type TemplateSummarizer struct {
	// Now stamps GeneratedAt; time.Now when nil.
	Now func() time.Time
}

// Summarize implements Summarizer.
func (t TemplateSummarizer) Summarize(_ context.Context, f IncidentFacts) (Summary, error) {
	now := time.Now
	if t.Now != nil {
		now = t.Now
	}
	return Summary{
		Headline:        headline(f),
		Narrative:       narrative(f),
		LikelyCause:     likelyCause(f),
		SuggestedChecks: checks(f),
		Source:          SourceTemplate,
		GeneratedAt:     now().UTC(),
		FactsHash:       f.Hash(),
	}, nil
}

func verb(f IncidentFacts) string {
	if f.Direction == "spike" {
		return "spiked"
	}
	return "dropped"
}

func headline(f IncidentFacts) string {
	h := fmt.Sprintf("%s %s %s%%", f.Metric, verb(f), num(math.Abs(f.DeviationPct)))
	if len(f.TopSegments) > 0 && f.TopSegments[0].ContributionPct >= 50 {
		h += " in " + f.TopSegments[0].Segment
	}
	return h + " (" + f.Severity + ")"
}

func narrative(f IncidentFacts) string {
	var b strings.Builder
	if f.WindowEnd.After(f.WindowStart) {
		fmt.Fprintf(&b, "From %s to %s UTC (%s min), ", f.WindowStart.Format("15:04"), f.WindowEnd.Format("15:04"), num(f.DurationMinutes))
	} else {
		fmt.Fprintf(&b, "At %s UTC, ", f.WindowStart.Format("15:04"))
	}
	fmt.Fprintf(&b, "%s was %s against an expected %s (%s%%).", f.Metric, num(f.Actual), num(f.Expected), signed(f.DeviationPct))
	if n := len(f.Detectors); n > 0 {
		names := make([]string, n)
		for i, d := range f.Detectors {
			names[i] = d.Name
		}
		fmt.Fprintf(&b, " %s flagged %d anomalous %s.", list(names), f.AnomalyCount, plural(f.AnomalyCount, "bucket", "buckets"))
	}
	if len(f.TopSegments) > 0 {
		s := f.TopSegments[0]
		fmt.Fprintf(&b, " %s accounts for %s%% of the change (%s vs %s expected).", s.Segment, num(s.ContributionPct), num(s.Actual), num(s.Expected))
	}
	if len(f.Correlated) > 0 {
		c := f.Correlated[0]
		fmt.Fprintf(&b, " %s %s (r = %s%s).", c.Metric, relation(c), num(c.R), lagText(c))
	}
	return b.String()
}

func relation(c CorrelationFact) string {
	switch c.Relation {
	case "leads":
		return "moved first"
	case "lags":
		return "followed"
	default:
		return "moved with it"
	}
}

func lagText(c CorrelationFact) string {
	if c.LagMinutes == 0 {
		return ""
	}
	return fmt.Sprintf(", %s min apart", num(math.Abs(c.LagMinutes)))
}

func likelyCause(f IncidentFacts) string {
	if len(f.TopSegments) > 0 && f.TopSegments[0].ContributionPct >= 50 {
		s := f.TopSegments[0]
		return fmt.Sprintf("Something specific to %s: it explains %s%% of the change.", s.Segment, num(s.ContributionPct))
	}
	if len(f.Correlated) > 0 && f.Correlated[0].Relation == "leads" && math.Abs(f.Correlated[0].R) >= 0.7 {
		return fmt.Sprintf("Unclear; %s moved first and may be upstream.", f.Correlated[0].Metric)
	}
	return "Unclear: the change is spread across segments, which points to a shared dependency or the data feed."
}

func checks(f IncidentFacts) []string {
	var out []string
	if len(f.TopSegments) > 0 && f.TopSegments[0].ContributionPct >= 50 {
		out = append(out, fmt.Sprintf("Check deploys, config and feature-flag changes that touch %s since %s UTC.", f.TopSegments[0].Segment, f.WindowStart.Format("15:04")))
	} else {
		out = append(out, fmt.Sprintf("Check deploys and shared dependencies changed since %s UTC.", f.WindowStart.Format("15:04")))
	}
	if len(f.Correlated) > 0 {
		out = append(out, fmt.Sprintf("Look at %s over the same window to see whether it is the cause or another symptom.", f.Correlated[0].Metric))
	}
	if f.Direction == "drop" {
		out = append(out, fmt.Sprintf("Confirm %s data is still arriving for every segment, to rule out a pipeline gap.", f.Metric))
	} else {
		out = append(out, fmt.Sprintf("Check for bots, retries or duplicate events inflating %s.", f.Metric))
	}
	return out
}

// num formats a number with no trailing zeros.
func num(x float64) string { return strconv.FormatFloat(x, 'f', -1, 64) }

func signed(x float64) string {
	if x > 0 {
		return "+" + num(x)
	}
	return num(x)
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

func list(xs []string) string {
	switch len(xs) {
	case 0:
		return ""
	case 1:
		return xs[0]
	default:
		return strings.Join(xs[:len(xs)-1], ", ") + " and " + xs[len(xs)-1]
	}
}
