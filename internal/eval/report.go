package eval

import (
	"fmt"
	"io"
	"math"
	"sort"
	"strings"
)

// Report is what kpieval writes to docs/eval/results.json.
type Report struct {
	GeneratorVersion string       `json:"generator_version"`
	Grace            string       `json:"grace"`
	MergeGap         int          `json:"merge_gap_buckets"`
	Test             *Result      `json:"test"`               // shipped settings, test split
	Tuned            *Result      `json:"tuned,omitempty"`    // best setting with precision >= MinPrecision on tune, test split
	TunedF1          *Result      `json:"tuned_f1,omitempty"` // best setting by F1 alone on tune, test split
	Sweep            []SweepPoint `json:"sweep,omitempty"`    // tuning split
	Best             *SweepPoint  `json:"best,omitempty"`
	BestF1           *SweepPoint  `json:"best_f1,omitempty"`
	LLM              *LLMResult   `json:"llm,omitempty"`
}

func pct(x float64) string { return fmt.Sprintf("%.1f%%", x*100) }

// Markdown writes the results tables.
func (rep *Report) Markdown(w io.Writer) {
	r := rep.Test
	ens := r.Detector(Ensemble)
	p := r.Params
	fmt.Fprintf(w, "### Detection, event level (test split: %d seeds, %d anomaly windows over 2 metrics, %d points)\n\n", len(r.Seeds), ens.Windows, r.Points)
	fmt.Fprintf(w, "Shipped settings: threshold %.1f, %d votes, quorum %.2f, CUSUM weight %.2f. Grace %s, alarms within %d quiet buckets merge into one event.\n\n", p.Threshold, p.MinVotes, p.Quorum, p.CUSUMWeight, Grace, MergeGap)
	if !r.DataMatches {
		fmt.Fprintln(w, "> Note: the datasets were regenerated on this platform and differ in floating-point detail from MANIFEST.json's reference, so numbers can differ slightly from docs/eval.")
		fmt.Fprintln(w)
	}
	fmt.Fprintln(w, "| Detector | Precision | Recall | F1 | FP / 10k clean points | Delay median | Delay p90 | Point-level F1 |")
	fmt.Fprintln(w, "|---|---:|---:|---:|---:|---:|---:|---:|")
	for _, d := range r.Detectors {
		name := d.Name
		if name == Ensemble {
			name = "**ensemble**"
		}
		fmt.Fprintf(w, "| %s | %.3f | %.3f | %.3f | %.1f | %.0f min | %.0f min | %.3f |\n", name, d.Event.Precision, d.Event.Recall, d.Event.F1, d.FPPer10k, d.DelayMedian, d.DelayP90, d.Point.F1)
	}
	for _, t := range []struct {
		r     *Result
		label string
	}{{rep.Tuned, fmt.Sprintf("tuned, precision ≥ %.2f", MinPrecision)}, {rep.TunedF1, "tuned for F1 alone"}} {
		if t.r == nil {
			continue
		}
		e, p := t.r.Detector(Ensemble), t.r.Params
		fmt.Fprintf(w, "| ensemble, %s (threshold %.1f, %d votes, quorum %.2f, CUSUM weight %.2f) | %.3f | %.3f | %.3f | %.1f | %.0f min | %.0f min | %.3f |\n",
			t.label, p.Threshold, p.MinVotes, p.Quorum, p.CUSUMWeight, e.Event.Precision, e.Event.Recall, e.Event.F1, e.FPPer10k, e.DelayMedian, e.DelayP90, e.Point.F1)
	}
	if rep.Tuned != nil {
		fmt.Fprintf(w, "\nTuned rows: settings picked on the tune split (odd seeds) from %d candidates, scored here on the test split (even seeds).\n", len(rep.Sweep))
	}

	fmt.Fprintf(w, "\n### By anomaly type (ensemble, test split)\n\n")
	fmt.Fprintln(w, "| Type | Windows | Detected | Recall | F1 | Delay median | Delay p90 |")
	fmt.Fprintln(w, "|---|---:|---:|---:|---:|---:|---:|")
	for _, typ := range AnomalyTypes {
		t := ens.ByType[typ]
		delay := fmt.Sprintf("%.0f min | %.0f min", t.DelayMedian, t.DelayP90)
		if t.Detected == 0 {
			delay = "– | –"
		}
		fmt.Fprintf(w, "| %s | %d | %d | %.3f | %.3f | %s |\n", typ, t.Windows, t.Detected, t.Recall, t.F1, delay)
	}

	fmt.Fprintf(w, "\n### Days without anomalies (ensemble, test split)\n\n")
	fmt.Fprintf(w, "False alarm events by kind of day: %s. Alarm events during missing-data gaps (a sum reads as zero when no data arrives): %d, counted apart from false alarms.\n",
		dayList(ens.FalseByDay), ens.GapAlarms)

	rc := r.RootCause
	fmt.Fprintf(w, "\n### Root cause (localized anomalies, test split)\n\n")
	fmt.Fprintln(w, "| Localized | With an incident | Top-1 | Top-3 | Top-1 by depth (region · region/channel · …/device) |")
	fmt.Fprintln(w, "|---:|---:|---:|---:|---|")
	var depths []string
	for d := 1; d <= 3; d++ {
		v := rc.ByDepth[d]
		depths = append(depths, fmt.Sprintf("%d/%d", v[1], v[0]))
	}
	fmt.Fprintf(w, "| %d | %d | %s (%d) | %s (%d) | %s |\n", rc.Localized, rc.Explained, pct(rc.Top1Rate), rc.Top1, pct(rc.Top3Rate), rc.Top3, strings.Join(depths, " · "))

	if l := rep.LLM; l != nil {
		fmt.Fprintf(w, "\n### AI summaries (%s, %d incidents)\n\n", l.Model, l.Incidents)
		fmt.Fprintln(w, "| Grounding pass rate | Names the true segment | Template names it | Tokens / summary | Cost | Latency p50 |")
		fmt.Fprintln(w, "|---:|---:|---:|---:|---:|---:|")
		fmt.Fprintf(w, "| %s | %s | %s | %.0f | $%.4f | %.1f s |\n", pct(l.GroundedRate), pct(l.NamesTruth), pct(l.TemplateNamesTruth), l.TokensPerSummary, l.CostUSD, l.LatencyP50)
		fmt.Fprintf(w, "\nAPI outcomes: %v\n", l.Outcomes)
	}
}

func dayList(m map[string]int) string {
	var parts []string
	for _, k := range []string{CondSeasonal, CondWeekend, CondHoliday} {
		parts = append(parts, fmt.Sprintf("%s %d", k, m[k]))
	}
	return strings.Join(parts, ", ")
}

// palette: a categorical scale readable on light and dark backgrounds.
var palette = map[string]string{
	Ensemble:   "#5b5bd6",
	"ewma":     "#0d9488",
	"robust_z": "#d97706",
	"seasonal": "#db2777",
	"cusum":    "#64748b",
}

func color(name string) string {
	if c, ok := palette[name]; ok {
		return c
	}
	return "#888888"
}

const svgStyle = `<style>text{font:12px -apple-system,Segoe UI,Helvetica,Arial,sans-serif;fill:#475569}.t{font-size:14px;font-weight:600;fill:#0f172a}.g{stroke:#e2e8f0}.a{stroke:#94a3b8}</style>`

// PRCurvesSVG plots each detector's precision–recall curve from the score
// sweep, with every detector's and the ensemble's operating point.
func PRCurvesSVG(w io.Writer, r *Result) {
	const W, H, L, T, PW, PH = 640, 420, 56, 40, 420, 320
	x := func(v float64) float64 { return L + v*PW }
	y := func(v float64) float64 { return T + (1-v)*PH }
	fmt.Fprintf(w, `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 %d %d" width="%d" height="%d" role="img" aria-label="Precision-recall curves per detector">`, W, H, W, H)
	fmt.Fprint(w, svgStyle, `<rect width="100%" height="100%" fill="#ffffff"/>`)
	fmt.Fprintf(w, `<text class="t" x="%d" y="22">Event-level precision vs recall (test split)</text>`, L)
	for i := 0; i <= 5; i++ {
		v := float64(i) / 5
		fmt.Fprintf(w, `<line class="g" x1="%.0f" y1="%.0f" x2="%.0f" y2="%.0f"/>`, x(0), y(v), x(1), y(v))
		fmt.Fprintf(w, `<line class="g" x1="%.0f" y1="%.0f" x2="%.0f" y2="%.0f"/>`, x(v), y(0), x(v), y(1))
		fmt.Fprintf(w, `<text x="%.0f" y="%.0f" text-anchor="end">%.1f</text>`, x(0)-6, y(v)+4, v)
		fmt.Fprintf(w, `<text x="%.0f" y="%.0f" text-anchor="middle">%.1f</text>`, x(v), y(0)+18, v)
	}
	fmt.Fprintf(w, `<text x="%.0f" y="%d" text-anchor="middle">recall</text>`, x(0.5), T+PH+36)
	fmt.Fprintf(w, `<text transform="translate(16 %.0f) rotate(-90)" text-anchor="middle">precision</text>`, y(0.5))
	names := make([]string, 0, len(r.Curves))
	for n := range r.Curves {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		var pts []CurvePoint
		for _, p := range r.Curves[n] {
			if p.Precision > 0 || p.Recall > 0 { // nothing fired: precision is undefined
				pts = append(pts, p)
			}
		}
		if len(pts) == 0 {
			continue
		}
		var path []string
		for _, p := range pts {
			path = append(path, fmt.Sprintf("%.1f,%.1f", x(p.Recall), y(p.Precision)))
		}
		fmt.Fprintf(w, `<polyline fill="none" stroke="%s" stroke-width="2" points="%s"><title>%s: score threshold %v…%v</title></polyline>`,
			color(n), strings.Join(path, " "), n, pts[0].Threshold, pts[len(pts)-1].Threshold)
		for _, p := range pts {
			fmt.Fprintf(w, `<circle cx="%.1f" cy="%.1f" r="2.5" fill="%s"><title>%s |score| ≥ %v: P %.2f R %.2f</title></circle>`,
				x(p.Recall), y(p.Precision), color(n), n, p.Threshold, p.Precision, p.Recall)
		}
	}
	// operating points of the shipped settings
	for _, d := range r.Detectors {
		fmt.Fprintf(w, `<rect x="%.1f" y="%.1f" width="9" height="9" fill="%s" stroke="#0f172a" transform="rotate(45 %.1f %.1f)"><title>%s as shipped: P %.2f R %.2f F1 %.2f</title></rect>`,
			x(d.Event.Recall)-4.5, y(d.Event.Precision)-4.5, color(d.Name), x(d.Event.Recall), y(d.Event.Precision), d.Name, d.Event.Precision, d.Event.Recall, d.Event.F1)
	}
	ly := T + 8
	for _, d := range r.Detectors {
		fmt.Fprintf(w, `<rect x="%d" y="%d" width="12" height="12" rx="2" fill="%s"/><text x="%d" y="%d">%s</text>`, L+PW+24, ly, color(d.Name), L+PW+42, ly+10, d.Name)
		ly += 22
	}
	fmt.Fprintf(w, `<text x="%d" y="%d">lines: |score| threshold</text><text x="%d" y="%d">2 → 15 (right to left)</text><text x="%d" y="%d">◆ shipped settings</text>`,
		L+PW+24, ly+12, L+PW+24, ly+28, L+PW+24, ly+48)
	fmt.Fprint(w, "</svg>\n")
}

// F1ByTypeSVG draws grouped bars: event F1 per anomaly type per detector.
func F1ByTypeSVG(w io.Writer, r *Result) {
	const W, H, L, T, PH = 640, 360, 48, 40, 240
	groupW := float64(W-L-24) / float64(len(AnomalyTypes))
	barW := (groupW - 20) / float64(len(r.Detectors))
	y := func(v float64) float64 { return T + (1-v)*PH }
	fmt.Fprintf(w, `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 %d %d" width="%d" height="%d" role="img" aria-label="Event F1 by anomaly type and detector">`, W, H, W, H)
	fmt.Fprint(w, svgStyle, `<rect width="100%" height="100%" fill="#ffffff"/>`)
	fmt.Fprintf(w, `<text class="t" x="%d" y="22">Event F1 by anomaly type (test split)</text>`, L)
	for i := 0; i <= 4; i++ {
		v := float64(i) / 4
		fmt.Fprintf(w, `<line class="g" x1="%d" y1="%.0f" x2="%d" y2="%.0f"/><text x="%d" y="%.0f" text-anchor="end">%.2f</text>`, L, y(v), W-24, y(v), L-6, y(v)+4, v)
	}
	for gi, typ := range AnomalyTypes {
		gx := float64(L) + float64(gi)*groupW + 10
		for di, d := range r.Detectors {
			v := d.ByType[typ].F1
			bx := gx + float64(di)*barW
			fmt.Fprintf(w, `<rect x="%.1f" y="%.1f" width="%.1f" height="%.1f" fill="%s"><title>%s, %s: F1 %.2f (recall %d/%d)</title></rect>`,
				bx, y(v), math.Max(barW-2, 1), y(0)-y(v), color(d.Name), d.Name, typ, v, d.ByType[typ].Detected, d.ByType[typ].Windows)
		}
		fmt.Fprintf(w, `<text x="%.1f" y="%.0f" text-anchor="middle">%s</text>`, gx+(groupW-20)/2, y(0)+18, strings.ReplaceAll(typ, "_", " "))
	}
	lx := L
	for _, d := range r.Detectors {
		fmt.Fprintf(w, `<rect x="%d" y="%d" width="12" height="12" rx="2" fill="%s"/><text x="%d" y="%d">%s</text>`, lx, H-30, color(d.Name), lx+18, H-20, d.Name)
		lx += 110
	}
	fmt.Fprint(w, "</svg>\n")
}
