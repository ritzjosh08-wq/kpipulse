// Metrics: a table of every metric (/metrics) and a detail page per
// metric (/metrics/{name}) with a band picker, detector cards, the main
// chart, anomalies over time and the recent anomalies.

import { api } from "../api.js";
import { esc, isNum, humanize, value as fmtValue, pct, stamp, relTime } from "../format.js";
import { state, on, now, timeWindow, loadSeries, loadKPIs, setBand, metricStatus, better } from "../state.js";
import { icon, sevBadge, statusPill, deltaHTML, valueHTML, emptyState, errorState, onRetry, skeletonLines, rafThrottle } from "../ui.js";
import { navigate } from "../router.js";
import { TimeSeriesChart } from "../charts/timeseries.js";
import { BarChart } from "../charts/bars.js";
import { sparkline } from "../charts/sparkline.js";
import { toPoints } from "../charts/scale.js";
import { DETECTORS, kpiDelta } from "./overview.js";

function list(el) {
  el.innerHTML = `
    <div class="page-head"><div><h1>Metrics</h1><p>Every KPI the pipeline tracks, with its band and anomaly history.</p></div></div>
    <section class="panel">
      <div class="toolbar">
        <label class="search-input"><span class="sr-only">Search metrics</span>${icon("search", "icon-sm")}<input class="input" type="search" placeholder="Search metrics" data-search id="m-search" autocomplete="off"></label>
        <span class="subtle" id="m-count"></span>
      </div>
      <div class="table-wrap" id="m-table"></div>
    </section>`;
  const $ = (id) => el.querySelector("#" + id);
  const sparks = new Map();
  let q = "";

  async function loadSparks() {
    const { from, to } = timeWindow();
    await Promise.all(state.kpis.map(async (k) => {
      try { sparks.set(k.name, toPoints((await loadSeries(k.name, { from, to, maxPoints: 60 })).points)); } catch { sparks.set(k.name, []); }
    }));
    render();
  }

  function render() {
    const host = $("m-table");
    if (!state.kpisLoaded) { host.innerHTML = `<div class="panel-body">${skeletonLines(6)}</div>`; return; }
    if (state.kpisError) { host.innerHTML = errorState(state.kpisError, true); onRetry(host, loadKPIs); return; }
    const rows = state.kpis.filter((k) => !q || (k.name + " " + (k.description || "")).toLowerCase().includes(q));
    $("m-count").textContent = `${rows.length} of ${state.kpis.length}`;
    if (!state.kpis.length) { host.innerHTML = emptyState("No metrics yet", "Metrics appear as soon as the first points arrive.", "metrics", true); return; }
    if (!rows.length) { host.innerHTML = emptyState("No matches", `Nothing matches “${esc(q)}”.`, "search", true); return; }
    const focused = document.activeElement && document.activeElement.closest && document.activeElement.closest("tr[data-href]");
    const keep = focused ? focused.dataset.href : null;
    host.innerHTML = `<table class="table">
      <caption class="sr-only">Metrics</caption>
      <thead><tr><th scope="col">Metric</th><th scope="col" class="num">Current</th><th scope="col" class="num">Change</th><th scope="col" class="hide-sm">Trend</th><th scope="col" class="num hide-sm">Anomalies</th><th scope="col">Status</th></tr></thead>
      <tbody>${rows.map((k) => {
        const [r, label] = kpiDelta(k);
        const pts = sparks.get(k.name);
        return `<tr class="clickable" tabindex="0" data-href="/metrics/${encodeURIComponent(k.name)}">
          <td><a class="cell-title" href="/metrics/${encodeURIComponent(k.name)}" tabindex="-1">${esc(humanize(k.name))}</a><div class="cell-sub">${esc(k.description || k.name)} · ${esc(k.agg)}</div></td>
          <td class="num">${valueHTML(k.last && k.last.value, k.unit)}</td>
          <td class="num">${deltaHTML(r, better(k), label)}</td>
          <td class="hide-sm"><div class="spark-cell">${pts ? sparkline(pts, { label: `${humanize(k.name)} trend` }) : `<div class="skeleton skel-chart"></div>`}</div></td>
          <td class="num hide-sm">${esc(String(k.anomalies || 0))}</td>
          <td>${statusPill(metricStatus(k.name))}</td>
        </tr>`;
      }).join("")}</tbody></table>`;
    if (keep) host.querySelector(`tr[data-href="${CSS.escape(keep)}"]`)?.focus();
  }

  $("m-search").addEventListener("input", (e) => { q = e.target.value.trim().toLowerCase(); render(); });
  const go = (tr) => tr && navigate(tr.dataset.href);
  $("m-table").addEventListener("click", (e) => { if (!e.target.closest("a")) go(e.target.closest("tr[data-href]")); });
  $("m-table").addEventListener("keydown", (e) => {
    const tr = e.target.closest("tr[data-href]");
    if (!tr) return;
    if (e.key === "Enter") go(tr);
    else if (e.key === "ArrowDown" || e.key === "ArrowUp") {
      e.preventDefault();
      (e.key === "ArrowDown" ? tr.nextElementSibling : tr.previousElementSibling)?.focus();
    }
  });
  // live values: redraw at most every few seconds, not on every point
  let last = 0;
  const redraw = rafThrottle(() => { last = performance.now(); render(); });
  const offs = [
    on("kpis", () => { render(); if (!sparks.size) loadSparks(); }),
    on("range", loadSparks),
    on("incidents", redraw),
    on("point", () => { if (state.live && performance.now() - last > 3000) redraw(); }),
  ];
  render();
  if (state.kpisLoaded) loadSparks();
  return { unmount: () => offs.forEach((f) => f()) };
}

function detail(el, name) {
  el.innerHTML = `
    <div class="page-head">
      <div><h1>${esc(humanize(name))}</h1><p id="md-sub"></p></div>
      <div class="actions"><div class="segmented" role="group" aria-label="Expected band" id="md-band"></div></div>
    </div>
    <div id="md-body"></div>`;
  const $ = (id) => el.querySelector("#" + id);
  const offs = [];
  let chart = null, bars = null, pts = [], seq = 0, built = false;
  const detectorAt = new Map();

  function shell() {
    const k = state.kpi.get(name);
    if (!state.kpisLoaded) { $("md-body").innerHTML = `<div class="panel"><div class="panel-body">${skeletonLines(5)}</div></div>`; return false; }
    if (state.kpisError) { $("md-body").innerHTML = `<div class="panel">${errorState(state.kpisError)}</div>`; onRetry($("md-body"), loadKPIs); return false; }
    if (!k) { $("md-body").innerHTML = `<div class="panel">${emptyState("Unknown metric", `No metric is called <span class="mono">${esc(name)}</span>. <a href="/metrics">See all metrics</a>.`, "search")}</div>`; return false; }
    $("md-sub").textContent = `${k.description || name} · ${k.agg} per ${Math.round(state.bucketMs / 60000)} min${k.unit ? " · " + k.unit : ""}`;
    const bands = ["ensemble", ...(k.detectors || state.detectors)];
    if (!bands.includes(state.band)) setBand("ensemble");
    $("md-band").innerHTML = bands.map((b) => `<button type="button" data-band="${esc(b)}" aria-pressed="${b === state.band}">${esc(b === "ensemble" ? "Ensemble" : (DETECTORS[b] || { label: b }).label)}</button>`).join("");
    $("md-body").innerHTML = `
      <section class="panel" aria-labelledby="md-chart-h">
        <div class="panel-head"><h2 id="md-chart-h">Actual vs expected</h2>
          <div class="chart-toolbar"><div id="md-legend"></div><button class="btn btn-ghost btn-sm zoom-reset" id="md-zoom-reset" type="button" hidden>${icon("x", "icon-sm")}Reset zoom</button></div></div>
        <div class="stat-row" id="md-stats"></div>
        <div class="panel-body"><div class="chart chart-big" id="md-chart"></div><p class="chart-hint">Drag to zoom (loads full detail), double-click to reset.</p></div>
      </section>
      <section class="panel section-gap" aria-labelledby="md-det-h">
        <div class="panel-head"><h2 id="md-det-h">Detectors <span class="sub">latest bucket · pick one to see its band</span></h2></div>
        <div class="panel-body"><div class="det-cards" id="md-dets"></div></div>
      </section>
      <div class="overview-grid section-gap">
        <section class="panel" aria-labelledby="md-an-h">
          <div class="panel-head"><h2 id="md-an-h">Recent anomalies <span class="sub" id="md-an-count"></span></h2></div>
          <div class="table-wrap" id="md-anomalies"></div>
        </section>
        <section class="panel" aria-labelledby="md-hist-h">
          <div class="panel-head"><h2 id="md-hist-h">Anomalies over time</h2></div>
          <div class="panel-body"><div class="chart" style="height:220px" id="md-hist"></div></div>
        </section>
      </div>`;
    built = true;
    return true;
  }

  function stats() {
    const k = state.kpi.get(name);
    if (!k || !built) return;
    const l = k.last || {};
    const dev = isNum(l.value) && isNum(l.expected) && l.expected ? (l.value - l.expected) / Math.abs(l.expected) : NaN;
    const [r, label] = kpiDelta(k);
    $("md-stats").innerHTML = `
      <div class="stat"><span class="label">Current</span><span class="value">${esc(fmtValue(l.value, k.unit, false))}</span></div>
      <div class="stat"><span class="label">Expected</span><span class="value">${esc(fmtValue(l.expected, k.unit, false))}</span></div>
      <div class="stat"><span class="label">Band</span><span class="value">${esc(fmtValue(isNum(l.lower) && l.lower < 0 && !(l.value < 0) ? 0 : l.lower, k.unit))} – ${esc(fmtValue(l.upper, k.unit))}</span></div>
      <div class="stat"><span class="label">Deviation</span><span class="value">${esc(pct(dev))}</span></div>
      <div class="stat"><span class="label">${esc(label[0].toUpperCase() + label.slice(1))}</span><span class="value">${deltaHTML(r, better(k))}</span></div>
      <div class="stat"><span class="label">Status</span><span class="value">${statusPill(metricStatus(name))}</span></div>`;
    const dets = l.detectors || [];
    $("md-dets").innerHTML = dets.length ? dets.map((d) => `
      <button class="det-card" type="button" data-band="${esc(d.name)}" aria-pressed="${state.band === d.name}">
        <span class="det-name">${esc((DETECTORS[d.name] || { label: d.name }).label)}</span>
        <span class="score${d.fired ? " fired" : ""}">${isNum(d.score) ? (d.score > 0 ? "+" : d.score < 0 ? "−" : "") + Math.abs(d.score).toFixed(1) + "σ" : "—"}</span>
        <span class="subtle">${d.warm ? (d.fired ? "fired" : "quiet") : "warming up"} · expects ${esc(fmtValue(d.expected, k.unit))}</span>
      </button>`).join("") : emptyState("No detector output yet", "Detectors report once the first bucket closes.", "detector", true);
  }

  async function load() {
    const k = state.kpi.get(name);
    if (!k || !built) return;
    const s = ++seq;
    const { from, to } = timeWindow();
    const host = $("md-chart");
    if (!chart) host.innerHTML = `<div class="skeleton skel-chart"></div>`;
    try {
      const width = host.clientWidth || 900;
      const [series, anomalies] = await Promise.all([
        loadSeries(name, { from, to, maxPoints: Math.min(1000, Math.max(200, width)), detector: state.band }),
        api(`/api/anomalies?metric=${encodeURIComponent(name)}&since=${Math.floor(from / 1000)}&limit=1000`),
      ]);
      if (s !== seq) return;
      pts = toPoints(series.points);
      detectorAt.clear();
      for (const a of anomalies) detectorAt.set(Date.parse(a.ts), a.detector);
      if (!chart) {
        chart = new TimeSeriesChart(host, {
          legend: $("md-legend"), zoomReset: $("md-zoom-reset"),
          detectorAt: (t) => (detectorAt.get(t) || "").split("+").join(" + "),
          fetchRange: async (a, b) => toPoints((await loadSeries(name, { from: a, to: b, maxPoints: 1000, detector: state.band })).points),
        });
      }
      chart.o.unit = k.unit;
      chart.o.label = `${humanize(name)}, actual and ${state.band === "ensemble" ? "ensemble" : state.band} band`;
      const incidents = state.incidents.filter((i) => i.metrics.includes(name)).map((i) => ({ from: Date.parse(i.start), to: i.end ? Date.parse(i.end) : null, label: i.id }));
      chart.setData({ points: pts, from, to, incidents });
      renderAnomalies(anomalies, k);
      renderHistogram(anomalies, from, to);
    } catch (err) {
      if (s !== seq) return;
      if (chart) { chart.destroy(); chart = null; }
      host.innerHTML = errorState(err, true);
      onRetry(host, load);
    }
  }

  function renderAnomalies(list, k) {
    $("md-an-count").textContent = list.length ? String(list.length) : "";
    if (!list.length) { $("md-anomalies").innerHTML = emptyState("No anomalies in this range", "The detectors agree this metric behaved as expected.", "check", true); return; }
    const t = now();
    $("md-anomalies").innerHTML = `<table class="table"><caption class="sr-only">Recent anomalies</caption>
      <thead><tr><th scope="col">When</th><th scope="col" class="num">Actual</th><th scope="col" class="num hide-sm">Expected</th><th scope="col" class="num">Deviation</th><th scope="col" class="hide-sm">Detectors</th><th scope="col">Severity</th></tr></thead>
      <tbody>${list.slice(0, 12).map((a) => `<tr${a.incident_id ? ` class="clickable" tabindex="0" data-href="/incidents/${encodeURIComponent(a.incident_id)}"` : ""}>
        <td><time datetime="${esc(a.ts)}" title="${esc(stamp(Date.parse(a.ts)))}">${esc(relTime(a.ts, t))}</time></td>
        <td class="num">${esc(fmtValue(a.value, k.unit, false))}</td>
        <td class="num hide-sm">${esc(fmtValue(a.expected, k.unit, false))}</td>
        <td class="num">${esc(pct(a.expected ? (a.value - a.expected) / Math.abs(a.expected) : NaN))}</td>
        <td class="hide-sm"><span class="mono">${esc(a.detector.split("+").join(" + "))}</span></td>
        <td>${sevBadge(a.severity)}</td></tr>`).join("")}</tbody></table>`;
  }

  function renderHistogram(list, from, to) {
    const span = to - from;
    const step = [3e5, 9e5, 1.8e6, 3.6e6, 7.2e6, 2.16e7, 8.64e7].find((s) => span / s <= 24) || 8.64e7;
    const start = Math.floor(from / step) * step;
    const n = Math.max(1, Math.ceil((to - start) / step));
    const counts = Array.from({ length: n }, () => ({ warning: 0, critical: 0, info: 0 }));
    for (const a of list) {
      const i = Math.floor((Date.parse(a.ts) - start) / step);
      if (i >= 0 && i < n) counts[i][a.severity] = (counts[i][a.severity] || 0) + 1;
    }
    const label = (t) => (step >= 8.64e7 ? new Date(t).toLocaleDateString([], { day: "numeric", month: "short" }) : new Date(t).toLocaleTimeString([], { hour: "2-digit", minute: "2-digit", hour12: false }));
    if (!bars) bars = new BarChart($("md-hist"), { label: "Anomalies over time", valueName: "Anomalies" });
    bars.setData(counts.map((c, i) => {
      const total = c.warning + c.critical + c.info;
      return {
        label: label(start + i * step), value: total,
        color: c.critical ? "var(--danger)" : total ? "var(--warning)" : "var(--chart-grid)",
        detail: total ? `<div class="tt-row"><span>Critical</span><b>${c.critical}</b></div><div class="tt-row"><span>Warning</span><b>${c.warning}</b></div>` : "",
      };
    }));
  }

  // live: append streamed points while the ensemble band is shown
  const flush = rafThrottle(() => {
    stats();
    if (chart && state.band === "ensemble") {
      const { from, to } = timeWindow();
      chart.setData({ points: pts, from, to, incidents: chart.incidents }, { animate: true });
    }
  });
  offs.push(
    on("point", ({ metric, point }) => {
      if (metric !== name || !state.live) return;
      const p = toPoints([point])[0];
      const last = pts[pts.length - 1];
      if (last && last.t === p.t) pts[pts.length - 1] = p;
      else if (!last || p.t > last.t) pts.push(p);
      flush();
    }),
    on("anomaly", (a) => { if (a.metric === name) detectorAt.set(Date.parse(a.ts), a.detector); }),
    on("band", () => {
      for (const b of el.querySelectorAll("[data-band]")) b.setAttribute("aria-pressed", String(b.dataset.band === state.band));
      if (chart) chart.resetZoom();
      load();
    }),
    on("range", load),
    on("reset", load),
    on("kpis", () => { if (!built && shell()) { stats(); load(); } else stats(); }),
    on("incidents", stats),
  );
  el.addEventListener("click", (e) => {
    const b = e.target.closest("[data-band]");
    if (b) setBand(b.classList.contains("det-card") && b.dataset.band === state.band ? "ensemble" : b.dataset.band);
    const tr = e.target.closest("tr[data-href]");
    if (tr) navigate(tr.dataset.href);
  });
  el.addEventListener("keydown", (e) => {
    const tr = e.target.closest("tr[data-href]");
    if (tr && e.key === "Enter") navigate(tr.dataset.href);
  });
  if (shell()) { stats(); load(); }
  return {
    unmount() {
      offs.forEach((f) => f());
      if (chart) chart.destroy();
      if (bars) bars.destroy();
    },
  };
}

export default {
  id: "metrics",
  title: (p) => (p.name ? humanize(p.name) : "Metrics"),
  crumbs: (p) => (p.name ? [{ label: "Metrics", href: "/metrics" }, { label: humanize(p.name) }] : [{ label: "Metrics" }]),
  mount(el, p) {
    return p.name ? detail(el, p.name) : list(el);
  },
};
