// Root cause: why a metric moved, in plain English. A headline sentence,
// a drill breadcrumb (All → region=EU → channel=mobile), a contribution
// waterfall from expected to actual, the segment table, correlated
// signals with mini overlay charts, and the reasoning steps.

import { esc, isNum, humanize, value as fmtValue, pct, share, stamp, relTime } from "../format.js";
import { state, on, now, loadIncidents, loadSeries, better } from "../state.js";
import { icon, sevBadge, stateBadge, emptyState, errorState, onRetry, skeletonLines } from "../ui.js";
import { navigate } from "../router.js";
import { BarChart } from "../charts/bars.js";
import { overlay } from "../charts/sparkline.js";
import { toPoints } from "../charts/scale.js";
import { incidentTitle } from "./overview.js";
import { summaryCard } from "../summary.js";

const MAX_BARS = 6;
const same = (a, b) => a.length === b.length && a.every((d, i) => d.name === b[i].name && d.value === b[i].value);
const segText = (path) => path.map((d) => `${d.name} = ${d.value}`).join(", ");

/** node finds the segment for a path in the report's dimension tree. */
function node(rc, path) {
  if (!path.length) return null;
  const dim = (rc.dimensions || []).find((d) => d.dimension === path[0].name);
  let n = dim && dim.segments.find((s) => same(s.path, path.slice(0, 1)));
  for (let i = 1; n && i < path.length; i++) n = (n.children || []).find((c) => same(c.path, path.slice(0, i + 1)));
  return n || null;
}

/** headline builds the plain-English summary as HTML. */
function headline(rc) {
  const name = humanize(rc.metric);
  const ratio = rc.expected ? rc.delta / Math.abs(rc.expected) : NaN;
  const down = rc.delta < 0;
  const good = down === (better(state.kpi.get(rc.metric) || { name: rc.metric }) === "down");
  const verb = /s$/i.test(rc.metric) && !/_ms$/i.test(rc.metric) ? "are" : "is"; // "orders are", "latency_ms is"
  const move = `<span class="${good ? "pos" : "neg"}">${down ? "down" : "up"} ${esc(pct(Math.abs(ratio)).replace("+", ""))}</span>`;
  let s = `${esc(name)} ${verb} ${move} vs expected.`;
  const top = rc.top_path || [];
  const n = node(rc, top);
  if (top.length && n && isNum(n.contribution)) {
    s += ` <span class="hl">${esc(share(Math.abs(n.contribution)))}</span> of the ${down ? "drop" : "rise"} comes from <span class="hl">${esc(segText(top))}</span>.`;
  } else {
    s += " No single segment stands out: the change is spread across the business.";
  }
  return s;
}

function pick() {
  const withRC = state.incidents.filter((i) => i.root_cause && i.root_cause.metric);
  const active = withRC.filter((i) => i.state !== "resolved");
  const byStart = (a, b) => Date.parse(b.start) - Date.parse(a.start);
  return (active.sort(byStart)[0] || withRC.sort(byStart)[0] || null);
}

export default {
  id: "rootcause",
  title: (p) => (p.id ? `Root cause · ${p.id}` : "Root cause"),
  crumbs: (p) => (p.id ? [{ label: "Root Cause", href: "/root-cause" }, { label: p.id }] : [{ label: "Root Cause" }]),
  mount(el, params) {
    el.innerHTML = `
      <div class="page-head">
        <div><h1>Root cause</h1><p>Why a metric moved, segment by segment, and what moved with it.</p></div>
        <div class="actions"><label class="sr-only" for="rc-pick">Incident</label><select class="select rc-picker" id="rc-pick" disabled><option>Loading incidents…</option></select></div>
      </div>
      <div id="rc-body"></div>`;
    const $ = (id) => el.querySelector("#" + id);
    const offs = [];
    let bars = null, level = [], dim = null, sig = "", corrSeq = 0, card = null;

    function picker(current) {
      const list = state.incidents.filter((i) => i.root_cause && i.root_cause.metric).sort((a, b) => Date.parse(b.start) - Date.parse(a.start));
      const sel = $("rc-pick");
      sel.disabled = !list.length;
      sel.innerHTML = list.length
        ? list.map((i) => `<option value="${esc(i.id)}"${i.id === current ? " selected" : ""}>${esc(i.id)} · ${esc(incidentTitle(i)).slice(0, 60)}${i.state === "resolved" ? "" : " (active)"}</option>`).join("")
        : `<option>No incidents yet</option>`;
    }
    $("rc-pick").addEventListener("change", (e) => navigate("/root-cause/" + encodeURIComponent(e.target.value)));

    function render() {
      const body = $("rc-body");
      if (!state.incidentsLoaded) { body.innerHTML = `<div class="panel rc-hero">${skeletonLines(3)}</div><div class="rc-grid section-gap"><div class="panel"><div class="panel-body"><div class="skeleton skel-chart" style="height:300px"></div></div></div><div class="panel"><div class="panel-body">${skeletonLines(6)}</div></div></div>`; return; }
      if (state.incidentsError) {
        body.innerHTML = `<div class="panel">${errorState(state.incidentsError)}</div>`;
        onRetry(body, () => { state.incidentsLoaded = false; render(); loadIncidents(); });
        return;
      }
      if (!params.id) {
        const p = pick();
        picker(null);
        if (p) { navigate("/root-cause/" + encodeURIComponent(p.id), { replace: true }); return; }
        body.innerHTML = `<div class="panel">${emptyState("Nothing to explain yet", `When an incident opens, its root cause shows up here. Start demo mode and trigger an incident in <a href="/settings">Settings</a> to see one.`, "rootcause")}</div>`;
        return;
      }
      const inc = state.incident.get(params.id);
      picker(params.id);
      if (!inc) { body.innerHTML = `<div class="panel">${emptyState("Incident not found", `There is no incident <span class="mono">${esc(params.id)}</span>. <a href="/incidents">See all incidents</a>.`, "search")}</div>`; return; }
      const rc = inc.root_cause;
      if (!rc || !rc.metric) { body.innerHTML = `<div class="panel">${emptyState("No breakdown for this incident", "Its points carried no dimensions (like region or channel), so there was nothing to split by.", "layers")}</div>`; return; }
      const next = JSON.stringify([inc.id, rc.ts, rc.actual, inc.state]);
      if (next === sig && body.firstElementChild) return; // unchanged
      sig = next;
      const k = state.kpi.get(rc.metric) || {};
      const unit = k.unit;
      if (!dim || !(rc.dimensions || []).some((d) => d.dimension === dim)) dim = (rc.top_path && rc.top_path[0] && rc.top_path[0].name) || (rc.dimensions[0] && rc.dimensions[0].dimension);
      const t = now();
      body.innerHTML = `
        <div id="rc-sum-slot"></div>
        <section class="panel rc-hero section-gap" aria-labelledby="rc-h">
          <h2 class="rc-headline" id="rc-h">${headline(rc)}</h2>
          <div class="rc-meta">
            ${sevBadge(inc.severity)}${stateBadge(inc.state)}
            <a href="/incidents/${encodeURIComponent(inc.id)}" class="mono">${esc(inc.id)}</a>
            <span>${esc(fmtValue(rc.actual, unit, false))} actual vs ${esc(fmtValue(rc.expected, unit, false))} expected</span>
            <span title="${esc(stamp(Date.parse(rc.ts)))}">bucket of ${esc(stamp(Date.parse(rc.ts)))} · ${esc(relTime(rc.ts, t))}</span>
          </div>
          <nav class="drill" aria-label="Drill-down"><ol id="rc-drill"></ol></nav>
        </section>
        <div class="rc-grid section-gap">
          <section class="panel" aria-labelledby="rc-wf-h">
            <div class="panel-head"><h2 id="rc-wf-h">Contribution waterfall <span class="sub" id="rc-wf-sub"></span></h2><div id="rc-dims"></div></div>
            <div class="panel-body"><div class="chart waterfall" id="rc-wf"></div><p class="chart-hint">From the expected total to the actual total: each bar is a segment's share of the change. Click a bar or row to drill in.</p></div>
          </section>
          <section class="panel" aria-labelledby="rc-seg-h">
            <div class="panel-head"><h2 id="rc-seg-h">Segments <span class="sub" id="rc-seg-sub"></span></h2></div>
            <div class="table-wrap rc-seg" id="rc-table"></div>
          </section>
        </div>
        <section class="section-gap" aria-labelledby="rc-corr-h">
          <div class="section-row"><h2 class="section-title" id="rc-corr-h">Correlated signals</h2>
            <span class="corr-legend"><span><i style="background:var(--chart-line)"></i>${esc(humanize(rc.metric))}</span><span><i style="background:var(--series-3)"></i>Related metric</span><span>z-scored, dashed line = incident</span></span></div>
          <div class="corr-grid" id="rc-corr"></div>
        </section>
        ${rc.explanations && rc.explanations.length ? `<section class="panel section-gap" aria-labelledby="rc-how-h"><div class="panel-head"><h2 id="rc-how-h">How this was found</h2></div>
          <div class="panel-body"><ol class="rc-steps">${rc.explanations.map((x) => `<li>${esc(x)}</li>`).join("")}</ol></div></section>` : ""}`;
      if (card && card.dataset.incident !== inc.id) { card.destroy(); card = null; }
      if (!card) { card = summaryCard(inc.id, { headingId: "rc-sum-h" }); card.dataset.incident = inc.id; }
      $("rc-sum-slot").replaceWith(card);
      drill(rc, unit);
      correlations(rc);
    }

    /** drill renders the breadcrumb, waterfall and table for the current level. */
    function drill(rc, unit) {
      const top = rc.top_path || [];
      const crumbs = [{ label: "All", path: [] }];
      const trail = level.length ? level : [];
      // the breadcrumb shows the current level and, beyond it, the story's path
      const shown = top.length && same(top.slice(0, trail.length), trail) ? top : trail;
      shown.forEach((d, i) => crumbs.push({ label: `${d.name} = ${d.value}`, path: shown.slice(0, i + 1) }));
      $("rc-drill").innerHTML = crumbs.map((c) => `<li><button type="button" data-path='${esc(JSON.stringify(c.path))}' aria-current="${same(c.path, level)}"${c.path.length && same(top.slice(0, c.path.length), c.path) ? ' class="on-path"' : ""}>${esc(c.label)}</button></li>`).join("");

      let segments, by;
      if (!level.length) {
        const d = rc.dimensions.find((x) => x.dimension === dim) || rc.dimensions[0];
        segments = d ? d.segments : [];
        by = d ? d.dimension : "";
        $("rc-dims").innerHTML = rc.dimensions.length > 1 ? `<div class="segmented" role="group" aria-label="Split by">${rc.dimensions.map((x) => `<button type="button" data-dim="${esc(x.dimension)}" aria-pressed="${x.dimension === by}" title="surprise ${x.surprise.toFixed(3)}">${esc(x.dimension)}</button>`).join("")}</div>` : "";
      } else {
        const n = node(rc, level);
        segments = (n && n.children) || [];
        by = segments[0] ? segments[0].path[segments[0].path.length - 1].name : "";
        $("rc-dims").innerHTML = "";
      }
      const scope = level.length ? segText(level) : "all traffic";
      $("rc-wf-sub").textContent = by ? `${scope}, by ${by}` : scope;
      $("rc-seg-sub").textContent = by ? `by ${by}` : "";

      if (!segments.length) {
        if (bars) { bars.destroy(); bars = null; }
        $("rc-wf").innerHTML = emptyState("No finer breakdown", `The analysis stopped at ${esc(scope)}: no segment below it explains the change on its own.`, "layers", true);
        $("rc-table").innerHTML = "";
        return;
      }
      // The waterfall always reconciles the expected total to the actual
      // total. Each segment steps by its share of the total change, which
      // is additive for sums and for averages alike (a segment's own
      // change in average latency is not). Below the top level, what lies
      // outside the drilled segment is one "Elsewhere" step.
      const total = rc.actual - rc.expected;
      const part = (x) => (isNum(x.contribution) ? x.contribution * total : x.delta);
      const sorted = segments.slice().sort((a, b) => Math.abs(part(b)) - Math.abs(part(a)));
      const head = sorted.slice(0, MAX_BARS);
      const rest = total - head.reduce((sum, x) => sum + part(x), 0);
      const leaf = (x) => x.path[x.path.length - 1].value;
      const items = [
        { label: "Expected", value: rc.expected, kind: "total", clickable: false },
        ...head.map((x) => ({ label: leaf(x), value: part(x), seg: x, clickable: !!(x.children && x.children.length),
          detail: `<div class="tt-row"><span>Segment expected</span><b>${esc(fmtValue(x.expected, unit, false))}</b></div><div class="tt-row"><span>Segment actual</span><b>${esc(fmtValue(x.actual, unit, false))}</b></div><div class="tt-row"><span>Share of change</span><b>${esc(share(Math.abs(x.contribution)))}</b></div>` })),
        ...(Math.abs(rest) > Math.abs(total) * 0.02 ? [{ label: level.length ? "Elsewhere" : "Other", value: rest, clickable: false,
          detail: `<div class="tt-row"><span>${level.length ? `Outside ${esc(segText(level))}` : "Segments not shown"}</span></div>` }] : []),
        { label: "Actual", value: rc.actual, kind: "total", clickable: false, color: "var(--chart-line)" },
      ];
      if (!bars || !$("rc-wf").contains(bars.svg)) {
        bars = new BarChart($("rc-wf"), { unit, waterfall: true, signed: true, valueName: "Change", onClick: (it) => it.seg && goTo(it.seg.path) });
      }
      bars.o.unit = unit;
      bars.o.better = better(state.kpi.get(rc.metric) || { name: rc.metric });
      bars.o.label = `Contribution waterfall for ${humanize(rc.metric)}, ${scope}`;
      bars.setData(items);

      const maxS = Math.max(...segments.map((s) => s.surprise || 0), 1e-9);
      $("rc-table").innerHTML = `<table class="table"><caption class="sr-only">Segments of ${esc(scope)} by ${esc(by)}</caption>
        <thead><tr><th scope="col">Segment</th><th scope="col" class="num col-exp">Expected</th><th scope="col" class="num">Actual</th><th scope="col" class="num">Change</th><th scope="col">Share of change</th><th scope="col" class="num col-surprise" title="How unexpected this segment's share of the metric is (Jensen–Shannon)">Surprise</th></tr></thead>
        <tbody>${sorted.map((s) => {
          const kids = s.children && s.children.length;
          const onPath = same((rc.top_path || []).slice(0, s.path.length), s.path);
          const ch = s.expected ? s.delta / Math.abs(s.expected) : NaN;
          const w = Math.min(100, Math.abs(s.contribution) * 100);
          return `<tr${kids ? ` class="clickable" tabindex="0" data-path='${esc(JSON.stringify(s.path))}'` : ""}>
            <td><span class="cell-title">${esc(leaf(s))}</span>${onPath ? ` <span class="badge critical" title="On the root-cause path">root cause</span>` : ""}${kids ? `<div class="cell-sub">${s.children.length} sub-segments ${icon("chevron-right", "icon-sm")}</div>` : ""}</td>
            <td class="num col-exp">${esc(fmtValue(s.expected, unit, false))}</td>
            <td class="num">${esc(fmtValue(s.actual, unit, false))}</td>
            <td class="num"><span class="${(s.delta < 0) === (bars.o.better !== "down") ? "neg" : "pos"}">${esc((s.delta > 0 ? "+" : "") + fmtValue(s.delta, unit).replace("-", "−"))}</span><div class="cell-sub">${esc(pct(ch))}</div></td>
            <td><div class="inline-bar share-bar"><span class="track" aria-hidden="true"><span class="fill${(s.delta < 0) === (bars.o.better !== "down") ? "" : " pos"}" style="width:${w.toFixed(1)}%"></span></span><span class="num">${esc(share(Math.abs(s.contribution)))}</span></div></td>
            <td class="num col-surprise"><span title="${esc(String(s.surprise))}">${esc((s.surprise || 0).toFixed(3))}</span><div class="meter mini"><span style="width:${((s.surprise || 0) / maxS * 100).toFixed(0)}%"></span></div></td>
          </tr>`;
        }).join("")}</tbody></table>`;
    }

    function goTo(path) {
      level = path;
      const inc = state.incident.get(params.id);
      if (!inc) return;
      const rc = inc.root_cause;
      drill(rc, (state.kpi.get(rc.metric) || {}).unit);
      $("rc-drill").querySelector('[aria-current="true"]')?.focus();
    }

    async function correlations(rc) {
      const host = $("rc-corr");
      const list = (rc.correlations || []).slice(0, 6);
      if (!list.length) { host.innerHTML = `<div class="panel" style="grid-column:1/-1">${emptyState("No correlated signals", "None of the related metrics moved with this one around the incident.", "pulse", true)}</div>`; return; }
      host.innerHTML = list.map((c) => {
        const lag = c.lag === 0 ? "Moves in the same minute" : c.lag > 0 ? `Leads by ${c.lag} min` : `Lags by ${-c.lag} min`;
        const strength = Math.abs(c.r) >= 0.7 ? "strong" : Math.abs(c.r) >= 0.4 ? "moderate" : "weak";
        return `<a class="panel corr-card" href="/metrics/${encodeURIComponent(c.metric)}">
          <div class="corr-top"><span class="corr-name">${esc(humanize(c.metric))}</span><span class="corr-r" title="Pearson r of the residuals">r ${c.r >= 0 ? "+" : "−"}${Math.abs(c.r).toFixed(2)}</span></div>
          <div class="corr-lag">${esc(lag)} · ${strength} ${c.r >= 0 ? "positive" : "inverse"} link</div>
          <div class="corr-chart" data-metric="${esc(c.metric)}"><div class="skeleton skel-chart"></div></div>
        </a>`;
      }).join("");
      const s = ++corrSeq;
      const ts = Date.parse(rc.ts);
      const from = ts - 90 * 60000, to = Math.min(now(), ts + 30 * 60000);
      try {
        const base = toPoints((await loadSeries(rc.metric, { from, to, maxPoints: 120 })).points);
        await Promise.all(list.map(async (c) => {
          const box = host.querySelector(`.corr-chart[data-metric="${CSS.escape(c.metric)}"]`);
          try {
            const other = toPoints((await loadSeries(c.metric, { from, to, maxPoints: 120 })).points);
            if (s === corrSeq && box) box.innerHTML = overlay(base, other, { mark: ts, label: `${humanize(rc.metric)} and ${humanize(c.metric)} around the incident` });
          } catch { if (box) box.innerHTML = `<span class="subtle">Chart unavailable</span>`; }
        }));
      } catch {
        for (const b of host.querySelectorAll(".corr-chart")) b.innerHTML = `<span class="subtle">Chart unavailable</span>`;
      }
    }

    el.addEventListener("click", (e) => {
      const d = e.target.closest("[data-dim]");
      if (d) { dim = d.dataset.dim; level = []; const inc = state.incident.get(params.id); if (inc) drill(inc.root_cause, (state.kpi.get(inc.root_cause.metric) || {}).unit); el.querySelector(`[data-dim="${CSS.escape(dim)}"]`)?.focus(); return; }
      const p = e.target.closest("[data-path]");
      if (p && !e.target.closest("a")) goTo(JSON.parse(p.dataset.path));
    });
    el.addEventListener("keydown", (e) => {
      const tr = e.target.closest("tr[data-path]");
      if (tr && (e.key === "Enter" || e.key === " ")) { e.preventDefault(); goTo(JSON.parse(tr.dataset.path)); }
    });
    offs.push(on("incidents", render));
    render();
    return {
      unmount() {
        offs.forEach((f) => f());
        if (bars) bars.destroy();
        if (card) card.destroy();
      },
    };
  },
};
