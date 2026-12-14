package summarize

import (
	"encoding/json"
	"math"
	"regexp"
	"strconv"
	"strings"
)

var (
	// clock times and dates are checked separately (they come from the
	// window) and must not be split into loose numbers
	timeRE   = regexp.MustCompile(`\b\d{4}-\d{2}-\d{2}(?:[T ]\d{2}:\d{2}(?::\d{2})?Z?)?|\b\d{1,2}:\d{2}(?::\d{2})?\b`)
	numberRE = regexp.MustCompile(`\d{1,3}(?:,\d{3})+(?:\.\d+)?|\d+(?:\.\d+)?`)
)

// Ungrounded returns the numbers in s that do not appear in the facts,
// allowing for rounding to the precision written, sign, and a fraction
// written as a percentage (0.0219 as 2.19%). Digits inside identifiers
// such as p95 or a metric name are ignored. Clock times must fall inside
// the incident window's hours.
func Ungrounded(s Summary, f IncidentFacts) []string {
	allowed := factNumbers(f)
	text := strings.Join(append([]string{s.Headline, s.Narrative, s.LikelyCause}, s.SuggestedChecks...), "\n")

	var bad []string
	for _, tm := range timeRE.FindAllString(text, -1) {
		if !timeGrounded(tm, f) {
			bad = append(bad, tm)
		}
	}
	text = timeRE.ReplaceAllString(text, " ")
	for _, loc := range numberRE.FindAllStringIndex(text, -1) {
		if inIdentifier(text, loc[0], loc[1]) {
			continue
		}
		raw := text[loc[0]:loc[1]]
		n, err := strconv.ParseFloat(strings.ReplaceAll(raw, ",", ""), 64)
		if err != nil {
			bad = append(bad, raw)
			continue
		}
		if !grounded(n, decimals(raw), allowed) {
			bad = append(bad, raw)
		}
	}
	return bad
}

func inIdentifier(s string, i, j int) bool {
	isWord := func(c byte) bool {
		return c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
	}
	if i > 0 && (isWord(s[i-1]) || s[i-1] == '.' && i > 1 && isWord(s[i-2])) {
		return true
	}
	if j < len(s) {
		c := s[j]
		// "5x", "8.7σ" read as numbers; "v2alpha" or "p95_ms" do not
		if c == '_' || (c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z') && c != 'x' {
			return true
		}
	}
	return false
}

func decimals(raw string) int {
	if i := strings.IndexByte(raw, '.'); i >= 0 {
		return len(raw) - i - 1
	}
	return 0
}

func grounded(n float64, d int, allowed []float64) bool {
	n = math.Abs(n)
	for _, v := range allowed {
		for _, c := range []float64{v, v * 100} {
			if math.Abs(round(c, d)-n) < 1e-9 {
				return true
			}
		}
	}
	return false
}

// factNumbers lists every number in the facts (absolute values) plus the
// counts a writer may quote.
func factNumbers(f IncidentFacts) []float64 {
	var out []float64
	var walk func(v any)
	walk = func(v any) {
		switch x := v.(type) {
		case float64:
			out = append(out, math.Abs(x))
		case map[string]any:
			for _, e := range x {
				walk(e)
			}
		case []any:
			out = append(out, float64(len(x)))
			for _, e := range x {
				walk(e)
			}
		}
	}
	var m any
	_ = json.Unmarshal(f.JSON(), &m)
	walk(m)
	out = append(out, float64(len(f.OtherMetrics)+1)) // metrics involved
	return out
}

// timeGrounded accepts a date of the window, or a clock time within the
// window widened to whole hours.
func timeGrounded(tm string, f IncidentFacts) bool {
	if strings.Contains(tm, "-") {
		d := tm[:10]
		return d == f.WindowStart.Format("2006-01-02") || d == f.WindowEnd.Format("2006-01-02")
	}
	parts := strings.Split(tm, ":")
	h, _ := strconv.Atoi(parts[0])
	m, _ := strconv.Atoi(parts[1])
	at := h*60 + m
	from := f.WindowStart.Hour() * 60
	to := f.WindowEnd.Hour()*60 + 60
	if to <= from { // window crosses midnight
		return at >= from || at <= to
	}
	return at >= from && at <= to
}
