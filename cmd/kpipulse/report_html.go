package main

import (
	"fmt"
	"html/template"
	"io"
	"math"
	"strings"
	"time"

	"github.com/ritzjosh08-wq/kpipulse/internal/engine"
	"github.com/ritzjosh08-wq/kpipulse/internal/model"
	"github.com/ritzjosh08-wq/kpipulse/internal/num"
)

// writeHTML renders a single self-contained HTML file: no scripts, no
// external assets, inline SVG charts. It can be attached to a postmortem
// or emailed as is.
func writeHTML(w io.Writer, r Report) error {
	type chart struct {
		KPI       model.KPIInfo
		SVG       template.HTML
		Incidents int
	}
	data := struct {
		Report
		Generated string
		Charts    []chart
		Paths     map[string]string
	}{Report: r, Generated: time.Now().UTC().Format("2006-01-02 15:04 UTC"), Paths: map[string]string{}}
	for _, s := range r.Series {
		n := 0
		for _, inc := range r.Incidents {
			if inc.KPI == s.Name {
				n++
			}
		}
		data.Charts = append(data.Charts, chart{KPI: s.KPIInfo, SVG: svgChart(s, r.Incidents), Incidents: n})
	}
	for _, inc := range r.Incidents {
		if len(inc.Causes) > 0 {
			data.Paths[inc.ID] = strings.Join(inc.Causes[0].Path(), " → ")
		}
	}
	return reportTmpl.Execute(w, data)
}

// svgChart draws actual, expected band and incident shading. All text that
// comes from configuration is escaped; everything else is numbers.
func svgChart(s model.KPISeries, incs []engine.Incident) template.HTML {
	const W, H, ml, mr, mt, mb = 860.0, 180.0, 56.0, 8.0, 8.0, 22.0
	pts := s.Points
	if len(pts) < 2 {
		return template.HTML(`<p class="muted">Not enough data.</p>`)
	}
	lo, hi := math.Inf(1), math.Inf(-1)
	for _, p := range pts {
		for _, v := range []float64{float64(p.Value), float64(p.Lower), float64(p.Upper)} {
			if !math.IsNaN(v) && !math.IsInf(v, 0) {
				lo, hi = math.Min(lo, v), math.Max(hi, v)
			}
		}
	}
	if math.IsInf(lo, 0) {
		return template.HTML(`<p class="muted">No data.</p>`)
	}
	if hi == lo {
		hi, lo = hi+1, lo-1
	}
	pad := (hi - lo) * 0.06
	lo, hi = lo-pad, hi+pad
	t0, t1 := pts[0].Time, pts[len(pts)-1].Time
	x := func(t time.Time) float64 { return ml + float64(t.Sub(t0))/float64(t1.Sub(t0))*(W-ml-mr) }
	y := func(v float64) float64 { return mt + (1-(v-lo)/(hi-lo))*(H-mt-mb) }
	ok := func(v float64) bool { return !math.IsNaN(v) && !math.IsInf(v, 0) }

	var b strings.Builder
	fmt.Fprintf(&b, `<svg viewBox="0 0 %g %g" role="img" aria-label="%s over time">`, W, H, template.HTMLEscapeString(s.Name))
	for i := 0; i <= 3; i++ {
		v := lo + (hi-lo)*float64(i)/3
		fmt.Fprintf(&b, `<line class="g" x1="%g" x2="%g" y1="%.1f" y2="%.1f"/><text x="%g" y="%.1f" text-anchor="end">%s</text>`,
			ml, W-mr, y(v), y(v), ml-6, y(v)+4, template.HTMLEscapeString(fnum(v)))
	}
	for _, inc := range incs {
		if inc.KPI != s.Name || inc.End.Before(t0) || inc.Start.After(t1) {
			continue
		}
		a, e := x(inc.Start), x(inc.End.Add(time.Minute))
		fmt.Fprintf(&b, `<rect class="inc" x="%.1f" y="%g" width="%.1f" height="%g"><title>%s</title></rect>`,
			a, mt, math.Max(2, e-a), H-mt-mb, template.HTMLEscapeString(inc.ID+" "+inc.TopCause))
	}
	// Band: upper edge forward, lower edge back, split at gaps.
	var seg []model.Point
	flush := func() {
		if len(seg) > 1 {
			b.WriteString(`<path class="band" d="`)
			for i, p := range seg {
				fmt.Fprintf(&b, "%s%.1f,%.1f", map[bool]string{true: "M", false: "L"}[i == 0], x(p.Time), y(float64(p.Upper)))
			}
			for i := len(seg) - 1; i >= 0; i-- {
				fmt.Fprintf(&b, "L%.1f,%.1f", x(seg[i].Time), y(float64(seg[i].Lower)))
			}
			b.WriteString(`Z"/>`)
		}
		seg = seg[:0]
	}
	for _, p := range pts {
		if ok(float64(p.Lower)) && ok(float64(p.Upper)) {
			seg = append(seg, p)
		} else {
			flush()
		}
	}
	flush()
	b.WriteString(`<path class="v" d="`)
	pen := false
	for _, p := range pts {
		v := float64(p.Value)
		if !ok(v) {
			pen = false
			continue
		}
		cmd := "L"
		if !pen {
			cmd = "M"
		}
		fmt.Fprintf(&b, "%s%.1f,%.1f", cmd, x(p.Time), y(v))
		pen = true
	}
	b.WriteString(`"/>`)
	for _, p := range pts {
		if p.Anomaly && ok(float64(p.Value)) {
			fmt.Fprintf(&b, `<circle class="a" cx="%.1f" cy="%.1f" r="2.5"/>`, x(p.Time), y(float64(p.Value)))
		}
	}
	step := t1.Sub(t0) / 6
	for i := 0; i <= 6; i++ {
		t := t0.Add(time.Duration(i) * step)
		fmt.Fprintf(&b, `<text x="%.1f" y="%g" text-anchor="middle">%s</text>`, x(t), H-6, t.UTC().Format("15:04"))
	}
	b.WriteString(`</svg>`)
	return template.HTML(b.String()) //nolint:gosec // numbers and escaped config text only
}

var reportTmpl = template.Must(template.New("report").Funcs(template.FuncMap{
	"t":      func(t time.Time) string { return t.UTC().Format("15:04") },
	"day":    fmtTime,
	"dur":    func(a, b time.Time) string { return minutes(b.Sub(a)) },
	"impact": impact,
	"money":  money,
	"pct":    func(v float64) string { return fmt.Sprintf("%.0f%%", 100*v) },
	"f":      func(v num.Float) string { return fnum(float64(v)) },
	"join":   strings.Join,
	"thou":   func(n int64) string { return thousands(float64(n)) },
}).Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
<title>KPI Pulse report · {{day .Summary.From}} – {{day .Summary.To}}</title>
<style>
:root{--bg:#fff;--fg:#17202b;--muted:#5f6b78;--line:#d9e0e8;--soft:#f3f6f9;--accent:#2f6fde;--band:rgba(47,111,222,.13);--crit:#c42b2b;--major:#b64f00;--minor:#8a6100;--ok:#16794a}
@media (prefers-color-scheme:dark){:root{--bg:#0f141a;--fg:#e8edf2;--muted:#9aa7b4;--line:#2a3746;--soft:#17202a;--accent:#5c9bff;--band:rgba(92,155,255,.16);--crit:#ff6b6b;--major:#ff9d4d;--minor:#f2c94c;--ok:#3fcf8e}}
*{box-sizing:border-box}body{margin:0;background:var(--bg);color:var(--fg);font:14px/1.55 -apple-system,BlinkMacSystemFont,"Segoe UI",Roboto,sans-serif;font-variant-numeric:tabular-nums}
main{max-width:960px;margin:0 auto;padding:40px 24px 64px}h1{font-size:26px;margin:0 0 4px}h2{font-size:18px;margin:36px 0 12px;padding-bottom:6px;border-bottom:1px solid var(--line)}h3{font-size:15px;margin:20px 0 8px}
.muted{color:var(--muted)}.kpis{display:grid;grid-template-columns:repeat(4,1fr);gap:12px;margin:24px 0}.kpi{background:var(--soft);border-radius:10px;padding:12px 14px}.kpi b{display:block;font-size:22px}.kpi span{color:var(--muted);font-size:12px}
table{width:100%;border-collapse:collapse;font-size:13px}th,td{text-align:left;padding:7px 8px;border-bottom:1px solid var(--line)}th{color:var(--muted);font-weight:600}td.n{text-align:right}
.sev{font-weight:600;text-transform:capitalize}.critical{color:var(--crit)}.major{color:var(--major)}.minor{color:var(--minor)}
ol.ep li{margin:6px 0}.path{font-family:ui-monospace,Menlo,monospace;font-size:12px;background:var(--soft);padding:2px 6px;border-radius:4px}
.bar{display:inline-block;height:8px;border-radius:4px;background:var(--crit);vertical-align:middle;margin-right:6px}
svg{width:100%;height:auto;display:block}svg text{fill:var(--muted);font-size:10px}svg .g{stroke:var(--line)}svg .band{fill:var(--band)}svg .v{fill:none;stroke:var(--accent);stroke-width:1.3}svg .a{fill:var(--crit)}svg .inc{fill:var(--crit);opacity:.12}
.chart{margin:8px 0 20px}.chart h3{display:flex;gap:10px;align-items:baseline}.chart code{color:var(--muted);font-size:11px}
footer{margin-top:48px;color:var(--muted);font-size:12px}@media (max-width:640px){.kpis{grid-template-columns:repeat(2,1fr)}}
@media print{body{background:#fff;color:#000}main{padding:0}.chart{break-inside:avoid}}
</style></head><body><main>
<h1>KPI Pulse incident report</h1>
<p class="muted">{{day .Summary.From}} – {{day .Summary.To}} UTC · generated {{.Generated}}</p>
<div class="kpis">
<div class="kpi"><b>{{len .Episodes}}</b><span>separate problems</span></div>
<div class="kpi"><b>{{.Summary.Incidents}}</b><span>KPI incidents (+{{.Summary.Dismissed}} dismissed)</span></div>
<div class="kpi"><b>{{.Summary.Anomalies}}</b><span>anomalous points</span></div>
<div class="kpi"><b>{{thou .Summary.Events}}</b><span>events · {{.Summary.Windows}} buckets</span></div>
</div>
<h2>Executive summary</h2>
{{if not .Episodes}}<p>No incidents were detected. All KPIs stayed within their expected ranges.</p>{{else}}<ol>
{{range .Episodes}}<li><b>{{t .Start}}–{{t .End}} UTC</b> ({{dur .Start .End}}, <span class="sev {{.Severity}}">{{.Severity}}</span>): {{join .KPIs ", "}}. Likely cause <span class="path">{{.Cause}}</span>.{{if .Measure}} Estimated {{.Measure}} impact <b>{{money .Impact}}</b>.{{end}}</li>
{{end}}</ol>{{end}}
<h2>KPIs</h2>
{{range .Charts}}<div class="chart"><h3>{{.KPI.Name}} <code>{{.KPI.Expr}}</code>{{if .Incidents}}<span class="sev critical">{{.Incidents}} incident(s)</span>{{end}}</h3>{{.SVG}}</div>
{{end}}
{{if .Incidents}}<h2>Incidents</h2>
<table><thead><tr><th>ID</th><th>KPI</th><th>When (UTC)</th><th>Duration</th><th>Severity</th><th class="n">Impact</th><th>Root cause path</th></tr></thead><tbody>
{{range .Incidents}}<tr><td>{{.ID}}</td><td>{{.KPI}} {{.Direction}}</td><td>{{t .Start}}–{{t .End}}</td><td>{{dur .Start .End}}</td><td class="sev {{.Severity}}">{{.Severity}}</td><td class="n">{{impact .}}</td><td><span class="path">{{index $.Paths .ID}}</span></td></tr>
{{end}}</tbody></table>
<h2>Root cause details</h2>
{{range .Incidents}}<h3>{{.ID}}: {{.KPI}} {{.Direction}}</h3>
{{if not .Causes}}<p class="muted">No single segment explains this change; it was spread across the business.</p>{{end}}
{{range .Causes}}<p><b>{{.Dimension}}</b> explains {{pct .ExplanatoryPower}} of the deviation.</p>
<table><thead><tr><th>{{.Dimension}}</th><th class="n">Actual</th><th class="n">Expected</th><th>Explains</th></tr></thead><tbody>
{{range .Contributors}}<tr><td>{{.Value}}</td><td class="n">{{f .Actual}}</td><td class="n">{{f .Expected}}</td><td><span class="bar" style="width:{{pct .ExplanatoryPower}}"></span>{{pct .ExplanatoryPower}}</td></tr>{{end}}
</tbody></table>{{with .Drill}}<p class="muted">Drill-down within the top segment by <b>{{.Dimension}}</b>: {{range $i, $c := .Contributors}}{{if $i}}, {{end}}{{$c.Value}} ({{pct $c.ExplanatoryPower}}){{end}}.</p>{{end}}
{{end}}{{end}}{{end}}
<footer>Method: Holt-Winters + rolling MAD + CUSUM voting ensemble; root cause by counterfactual Adtributor with lift-gated drill-down. Processed in {{.Summary.Elapsed}}. Generated by KPI Pulse.</footer>
</main></body></html>
`))
