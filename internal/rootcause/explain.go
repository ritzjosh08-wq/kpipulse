package rootcause

import (
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/ritzjosh08-wq/kpipulse/internal/model"
)

// explain writes the one-line summary and the ranked explanations.
func explain(in Input, r *model.RootCauseReport) (string, []string) {
	verb := "rose"
	if r.Delta < 0 {
		verb = "dropped"
	}
	pct := ""
	if r.Expected != 0 && !math.IsNaN(r.Expected) {
		pct = fmt.Sprintf(" %.1f%%", math.Abs(r.Delta/r.Expected)*100)
	}
	summary := fmt.Sprintf("%s %s%s (%s vs %s expected).", in.Metric, verb, pct, num(r.Actual, in.Unit), num(r.Expected, in.Unit))
	var lines []string
	if seg, ok := findPath(r.Dimensions, r.TopPath); ok {
		summary += fmt.Sprintf(" %s explains %s of the change: %s vs %s expected (%s).",
			pathLabel(r.TopPath), pctAbs(seg.Contribution), num(seg.Actual, in.Unit), num(seg.Expected, in.Unit), relChange(seg))
	}
	if len(r.Correlations) > 0 {
		summary += " " + capital(r.Correlations[0].Text) + "."
	}
	for i, d := range r.Dimensions {
		if i >= 3 || len(d.Segments) == 0 {
			break
		}
		top := d.Segments[0]
		line := fmt.Sprintf("By %s (surprise %.3f): %s accounts for %s of the change (%s → %s)",
			d.Dimension, d.Surprise, top.Path[len(top.Path)-1], pctAbs(top.Contribution), num(top.Expected, in.Unit), num(top.Actual, in.Unit))
		if len(d.Segments) > 1 {
			line += fmt.Sprintf("; next is %s with %s", d.Segments[1].Path[len(d.Segments[1].Path)-1], pctAbs(d.Segments[1].Contribution))
		}
		lines = append(lines, line+".")
		if len(top.Children) > 0 && i == 0 {
			c := top.Children[0]
			lines = append(lines, fmt.Sprintf("Within %s, %s accounts for %s of the total change (%s → %s).",
				top.Path[len(top.Path)-1], c.Path[len(c.Path)-1], pctAbs(c.Contribution), num(c.Expected, in.Unit), num(c.Actual, in.Unit)))
		}
	}
	for _, c := range r.Correlations {
		lines = append(lines, capital(c.Text)+".")
	}
	if len(r.Dimensions) == 0 {
		lines = append(lines, "No dimension breakdown is available for this metric.")
	}
	return summary, lines
}

func findPath(dims []model.DimensionBreakdown, path []model.Dimension) (model.Segment, bool) {
	if len(path) == 0 {
		return model.Segment{}, false
	}
	var cur []model.Segment
	for _, d := range dims {
		if d.Dimension == path[0].Name {
			cur = d.Segments
			break
		}
	}
	var found model.Segment
	for depth := range path {
		ok := false
		for _, s := range cur {
			if len(s.Path) == depth+1 && s.Path[depth] == path[depth] {
				found, cur, ok = s, s.Children, true
				break
			}
		}
		if !ok {
			return model.Segment{}, false
		}
	}
	return found, true
}

func pathLabel(p []model.Dimension) string {
	parts := make([]string, len(p))
	for i, d := range p {
		parts[i] = d.String()
	}
	return strings.Join(parts, " / ")
}

func relChange(s model.Segment) string {
	if s.Expected == 0 || math.IsNaN(s.Expected) {
		return "new"
	}
	return signedPct(s.Delta / math.Abs(s.Expected))
}

func signedPct(f float64) string {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return "n/a"
	}
	return fmt.Sprintf("%+.1f%%", f*100)
}

func pctAbs(f float64) string {
	if math.IsNaN(f) {
		return "n/a"
	}
	if math.Abs(f) < 0.005 {
		return "0%"
	}
	return fmt.Sprintf("%.0f%%", f*100)
}

// num formats with thousands separators and an optional unit ("$" leads,
// anything else trails).
func num(v float64, unit string) string {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return "n/a"
	}
	prec := 0
	if math.Abs(v) < 100 {
		prec = 1
	}
	if math.Abs(v) < 1 {
		prec = 3
	}
	s := strconv.FormatFloat(math.Abs(v), 'f', prec, 64)
	intPart, frac, _ := strings.Cut(s, ".")
	var b strings.Builder
	for i, c := range intPart {
		if i > 0 && (len(intPart)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(c)
	}
	out := b.String()
	if frac != "" {
		out += "." + frac
	}
	if v < 0 {
		out = "-" + out
	}
	switch unit {
	case "":
		return out
	case "$":
		if v < 0 {
			return "-$" + out[1:]
		}
		return "$" + out
	}
	return out + " " + unit
}

func capital(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}
