// Overview: KPI cards, the main anomaly chart for the selected metric,
// active incidents and detector health. Every panel has a loading
// skeleton, an empty state and an inline error with Retry.

import { api } from "../api.js";
import { esc, isNum, humanize, relTime, segTags } from "../format.js";
import { state, on, now, timeWindow, loadKPIs, loadIncidents, loadSeries, selectMetric, metricStatus, activeIncidents, better } from "../state.js";
import { icon, sevBadge, statusPill, deltaHTML, valueHTML, emptyState, errorState, onRetry, countUp, rafThrottle, skeletonLines } from "../ui.js";
import { TimeSeriesChart } from "../charts/timeseries.js";
import { sparkline } from "../charts/sparkline.js";
import { toPoints } from "../charts/scale.js";

export const DETECTORS = {
  ewma: { label: "EWMA", text: "Exponentially weighted mean and variance" },
  robust_z: { label: "Robust Z", text: "Median and MAD over a rolling window" },
  seasonal: { label: "Seasonal", text: "Holt-Winters with a daily season" },
  cusum: { label: "CUSUM", text: "Cumulative sum for slow drifts" },
};
const SPARK_POINTS = 90;

/** delta returns [ratio, label]: day over day, else vs expected. */
export function kpiDelta(k) {
  const v = k.last && k.last.value;
  if (isNum(v) && isNum(k.yesterday) && k.yesterday !== 0) return [(v - k.yesterday) / Math.abs(k.yesterday), "vs yesterday"];
  const e = k.last && k.last.expected;
  if (isNum(v) && isNum(e) && e !== 0) return [(v - e) / Math.abs(e), "vs expected"];
  return [NaN, "vs yesterday"];
}

/** incidentTitle is the root-cause summary, or the metrics involved. */
export function incidentTitle(inc) {
  if (inc.root_cause && inc.root_cause.summary) {
    const s = inc.root_cause.summary;
    const cut = s.indexOf(". ");
    const head = cut > 0 ? s.slice(0, cut) : s.replace(/\.$/, "");
    return head.charAt(0).toUpperCase() + head.slice(1);
  }
  return `Anomaly in ${inc.metrics.map(humanize).join(", ")}`;
}

export default {
  id: "overview",
  title: () => "Overview",
  crumbs: () => [{ label: "Overview" }],
  mount(el) {
    el.innerHTML = `
      <div class="page-head">
        <div><h1>Overview</h1><p id="ov-sub">Live KPIs, expected bands and anomalies.</p></div>
      </div>
      <section class="kpi-section" aria-labelledby="ov-kpis-h">
        <h2 id="ov-kpis-h" class="sr-only">Key metrics</h2>
        <div class="kpi-grid" id="ov-kpis"></div>
      </section>
      <div class="overview-grid">
        <section class="panel" aria-labelledby="ov-chart-h">
          <div class="panel-head">
            <h2 id="ov-chart-h"><span id="ov-chart-title">Metric</span> <span class="sub" id="ov-chart-sub"></span></h2>
            <div class="chart-toolbar">
              <div id="ov-legend"></div>
              <button class="btn btn-ghost btn-sm zoom-reset" id="ov-zoom-reset" type="button" hidden>${icon("x", "icon-sm")}Reset zoom</button>
            </div>
          </div>
          <div class="panel-body">
            <div class="chart chart-big" id="ov-chart"></div>
            <p class="chart-hint">Drag across the chart to zoom, double-click to reset. <a id="ov-open-metric" href="/metrics">Open metric</a></p>
          </div>
        </section>
        <div class="side-col">
          <section class="panel" aria-labelledby="ov-inc-h">
            <div class="panel-head"><h2 id="ov-inc-h">Active incidents <span class="sub" id="ov-inc-count"></span></h2><a class="btn btn-ghost btn-sm" href="/incidents">View all</a></div>
            <div class="panel-body flush" id="ov-incidents"></div>
          </section>
          <section class="panel" aria-labelledby="ov-det-h">
            <div class="panel-head"><h2 id="ov-det-h">Detector health</h2><span class="sub" id="ov-det-sub"></span></div>
            <div class="panel-body" id="ov-detectors"></div>
          </section>
        </div>
      </div>`;

    const $ = (id) => el.querySelector("#" + id);
    const offs = [];
    const sparks = new Map(); // metric -> chart points
    const detectorAt = new Map(); // ts ms -> detector names, for the tooltip
    let chart = null;
    let mainPts = [];
    let loadSeq = 0;
    let sparkSeq = 0;
    let cardSet = "";

    /* ---------- KPI cards ---------- */
    function renderCards() {
      const host = $("ov-kpis");
      if (!state.kpisLoaded) {
        host.innerHTML = Array.from({ length: 6 }, () => `<div class="kpi-card" aria-hidden="true"><div class="skeleton skel-line" style="width:50%"></div><div class="skeleton skel-value"></div><div class="skeleton skel-line" style="width:35%"></div><div class="skeleton skel-chart kpi-spark"></div></div>`).join("");
        return;
      }
      if (state.kpisError) {
        host.innerHTML = `<div class="panel" style="grid-column:1/-1">${errorState(state.kpisError, true)}</div>`;
        onRetry(host, () => { state.kpisLoaded = false; renderCards(); loadKPIs(); });
        cardSet = "";
        return;
      }
      if (!state.kpis.length) {
        host.innerHTML = `<div class="panel" style="grid-column:1/-1">${emptyState("No metrics yet", `Send points to <span class="mono">POST /api/ingest</span>, or start demo mode in <a href="/settings">Settings</a>.`, "metrics", true)}</div>`;
        cardSet = "";
        return;
      }
      const names = state.kpis.map((k) => k.name).join(",");
      if (names !== cardSet) {
        cardSet = names;
        host.innerHTML = state.kpis.map((k) => `
          <button class="kpi-card" type="button" data-metric="${esc(k.name)}" aria-pressed="false" aria-describedby="ov-kpi-${esc(k.name)}-d">
            <span class="kpi-top"><span class="kpi-name" title="${esc(k.description || k.name)}">${esc(humanize(k.name))}</span><span data-status></span></span>
            <span class="kpi-value" data-value></span>
            <span class="kpi-meta" id="ov-kpi-${esc(k.name)}-d" data-delta></span>
            <span class="kpi-spark" data-spark></span>
          </button>`).join("");
      }
      for (const k of state.kpis) updateCard(k.name);
    }

    function updateCard(name) {
      const card = $("ov-kpis").querySelector(`[data-metric="${CSS.escape(name)}"]`);
      const k = state.kpi.get(name);
      if (!card || !k) return;
      const status = metricStatus(name);
      card.setAttribute("aria-pressed", String(name === state.selected));
      card.classList.toggle("is-anomaly", status === "anomaly");
      card.querySelector("[data-status]").innerHTML = statusPill(status);
      const v = k.last && k.last.value;
      countUp(card.querySelector("[data-value]"), isNum(v) ? v : NaN, (x) => valueHTML(x, k.unit));
      const [r, label] = kpiDelta(k);
      card.querySelector("[data-delta]").innerHTML = deltaHTML(r, better(k), label);
      const pts = sparks.get(name);
      const spark = card.querySelector("[data-spark]");
      if (!pts) spark.innerHTML = `<span class="skeleton skel-chart" style="display:block"></span>`;
      else spark.innerHTML = sparkline(pts, { color: status === "anomaly" ? "var(--danger)" : "var(--chart-line)", label: `${humanize(name)} trend` });
    }

    async function loadSparks() {
      const seq = ++sparkSeq;
      const { from, to } = timeWindow();
      await Promise.all(state.kpis.map(async (k) => {
        try {
          const s = await loadSeries(k.name, { from, to, maxPoints: SPARK_POINTS });
          if (seq !== sparkSeq) return;
          sparks.set(k.name, toPoints(s.points));
        } catch {
          sparks.set(k.name, []);
        }
        updateCard(k.name);
      }));
    }

    /* ---------- main chart ---------- */
    function chartTitle() {
      const k = state.kpi.get(state.selected);
      $("ov-chart-title").textContent = k ? humanize(k.name) : "Metric";
      $("ov-chart-sub").textContent = k ? (k.description || "") + (state.band !== "ensemble" ? ` · ${state.band} band` : "") : "";
      $("ov-open-metric").href = k ? `/metrics/${encodeURIComponent(k.name)}` : "/metrics";
      $("ov-open-metric").textContent = k ? `Open ${humanize(k.name)}` : "Open metric";
    }

    function incidentWindows() {
      return state.incidents
        .filter((i) => i.metrics.includes(state.selected))
        .map((i) => ({ from: Date.parse(i.start), to: i.end ? Date.parse(i.end) : null, label: `${i.id}: ${incidentTitle(i)}` }));
    }

    async function loadMain() {
      const host = $("ov-chart");
      chartTitle();
      if (!state.kpisLoaded || state.kpisError || !state.selected) {
        if (chart) { chart.destroy(); chart = null; }
        host.innerHTML = state.kpisLoaded && !state.kpisError ? `<div class="chart-empty">No metric selected</div>` : `<div class="skeleton skel-chart"></div>`;
        return;
      }
      const seq = ++loadSeq;
      const { from, to } = timeWindow();
      if (!chart) host.innerHTML = `<div class="skeleton skel-chart"></div>`;
      try {
        const name = state.selected;
        const width = host.clientWidth || 900;
        const [s, anomalies] = await Promise.all([
          loadSeries(name, { from, to, maxPoints: Math.min(900, Math.max(200, Math.round(width))), detector: state.band }),
          api(`/api/anomalies?metric=${encodeURIComponent(name)}&since=${Math.floor(from / 1000)}&limit=1000`).catch(() => []),
        ]);
        if (seq !== loadSeq) return;
        detectorAt.clear();
        for (const a of anomalies) detectorAt.set(Date.parse(a.ts), a.detector);
        mainPts = toPoints(s.points);
        const k = state.kpi.get(name);
        if (!chart) {
          chart = new TimeSeriesChart(host, {
            legend: $("ov-legend"),
            zoomReset: $("ov-zoom-reset"),
            detectorAt: (t) => (detectorAt.get(t) || "").split("+").join(" + "),
          });
        }
        chart.o.unit = k && k.unit;
        chart.o.label = `${humanize(name)}, actual and expected`;
        chart.setData({ points: mainPts, from, to, incidents: incidentWindows() });
      } catch (err) {
        if (seq !== loadSeq) return;
        if (chart) { chart.destroy(); chart = null; }
        $("ov-legend").innerHTML = "";
        host.innerHTML = errorState(err, true);
        onRetry(host, loadMain);
      }
    }

    /* ---------- incidents and detectors ---------- */
    function renderIncidents() {
      const host = $("ov-incidents");
      if (!state.incidentsLoaded) { host.innerHTML = `<div class="panel-body">${skeletonLines(4)}</div>`; return; }
      if (state.incidentsError) {
        host.innerHTML = errorState(state.incidentsError, true);
        onRetry(host, () => { state.incidentsLoaded = false; renderIncidents(); loadIncidents(); });
        return;
      }
      const sev = { critical: 0, warning: 1, info: 2 };
      const list = activeIncidents().sort((a, b) => (sev[a.severity] - sev[b.severity]) || Date.parse(b.start) - Date.parse(a.start));
      $("ov-inc-count").textContent = list.length ? String(list.length) : "";
      if (!list.length) {
        host.innerHTML = emptyState("All clear", "No active incidents. New ones show up here the moment they are detected.", "check", true);
        return;
      }
      const t = now();
      host.innerHTML = list.slice(0, 6).map((i) => `
        <a class="inc-item" href="/incidents/${encodeURIComponent(i.id)}">
          ${sevBadge(i.severity)}
          <span class="inc-title" title="${esc(incidentTitle(i))}">${esc(incidentTitle(i))}</span>
          <span class="inc-sub"><span class="mono">${esc(i.id)}</span>${i.root_cause && i.root_cause.top_path && i.root_cause.top_path.length ? segTags(i.root_cause.top_path) : `<span>${esc(i.metrics.map(humanize).join(", "))}</span>`}<span aria-hidden="true">·</span><time datetime="${esc(i.start)}">${esc(relTime(i.start, t))}</time></span>
        </a>`).join("") + (list.length > 6 ? `<a class="inc-item inc-more" href="/incidents">+${list.length - 6} more</a>` : "");
    }

    function renderDetectors() {
      const host = $("ov-detectors");
      if (!state.kpisLoaded) { host.innerHTML = skeletonLines(4); return; }
      if (state.kpisError) { host.innerHTML = ""; return; }
      const kpis = state.kpis.filter((k) => k.last && k.last.detectors && k.last.detectors.length);
      if (!kpis.length) {
        host.innerHTML = emptyState("Waiting for data", "Detectors report once the first buckets close.", "detector", true);
        $("ov-det-sub").textContent = "";
        return;
      }
      const names = state.detectors.length ? state.detectors : Object.keys(DETECTORS);
      let ready = 0;
      host.innerHTML = `<div class="det-list">${names.map((n) => {
        let warm = 0, fired = 0, total = 0;
        for (const k of kpis) {
          const d = k.last.detectors.find((x) => x.name === n);
          if (!d) continue;
          total++;
          if (d.warm) warm++;
          if (d.fired) fired++;
        }
        const meta = DETECTORS[n] || { label: n, text: "" };
        const tone = !total ? "var(--text-subtle)" : fired ? "var(--danger)" : warm < total ? "var(--warning)" : "var(--success)";
        if (total && warm === total) ready++;
        const stat = !total ? "not used" : `${warm}/${total} warm${fired ? ` · ${fired} firing` : ""}`;
        const share = total ? warm / total : 0;
        return `<div class="det-row">
          <span class="det-name"><i class="dot" style="background:${tone}"></i>${esc(meta.label)}</span>
          <span class="det-stat">${esc(stat)}</span>
          <span class="meter" role="meter" aria-label="${esc(meta.label)} warmed up" aria-valuemin="0" aria-valuemax="100" aria-valuenow="${Math.round(share * 100)}"><span style="width:${(share * 100).toFixed(0)}%;${fired ? "background:var(--danger)" : warm < total ? "background:var(--warning)" : ""}"></span></span>
          <span class="det-help">${esc(meta.text)}</span>
        </div>`;
      }).join("")}</div>`;
      $("ov-det-sub").textContent = `${ready}/${names.length} ready`;
    }

    function renderSub() {
      const k = state.kpis.length;
      const latest = state.latest ? `last bucket ${relTime(state.latest + state.bucketMs, now())}` : "waiting for data";
      $("ov-sub").textContent = k ? `${k} metric${k === 1 ? "" : "s"} · ${Math.round(state.bucketMs / 60000)}-minute buckets · ${latest}` : "Live KPIs, expected bands and anomalies.";
    }

    /* ---------- live updates ---------- */
    const pending = new Set();
    let mainDirty = false;
    const flush = rafThrottle(() => {
      for (const n of pending) updateCard(n);
      pending.clear();
      renderSub();
      if (mainDirty && chart) {
        mainDirty = false;
        const { from, to } = timeWindow();
        chart.setData({ points: mainPts, from, to, incidents: incidentWindows() }, { animate: true });
      }
    });

    function onPoint({ metric, point }) {
      if (!state.live) return;
      const p = toPoints([point])[0];
      const { from } = timeWindow();
      const sp = sparks.get(metric);
      if (sp) {
        if (sp.length && sp[sp.length - 1].t === p.t) sp[sp.length - 1] = p;
        else if (!sp.length || p.t > sp[sp.length - 1].t) sp.push(p);
        while (sp.length > 2 && (sp[0].t < from || sp.length > SPARK_POINTS * 1.5)) sp.shift();
      }
      if (metric === state.selected && chart && state.band === "ensemble") {
        const last = mainPts[mainPts.length - 1];
        if (last && last.t === p.t) mainPts[mainPts.length - 1] = p;
        else if (!last || p.t > last.t) mainPts.push(p);
        while (mainPts.length > 2 && mainPts[0].t < from) mainPts.shift();
        mainDirty = true;
      }
      pending.add(metric);
      flush();
    }

    let lastKpis = "";
    offs.push(
      on("kpis", () => {
        renderCards();
        renderDetectors();
        renderSub();
        const names = state.kpis.map((k) => k.name).join(",");
        if (names !== lastKpis) {
          lastKpis = names;
          loadSparks();
          loadMain();
        }
      }),
      on("incidents", () => {
        renderIncidents();
        for (const k of state.kpis) pending.add(k.name);
        if (chart) mainDirty = true;
        flush();
      }),
      on("point", onPoint),
      on("anomaly", (a) => { if (a.metric === state.selected) detectorAt.set(Date.parse(a.ts), a.detector); }),
      on("range", () => { loadSparks(); loadMain(); }),
      on("live", (live) => { if (live) { loadKPIs(); loadSparks(); loadMain(); } }),
      on("select", () => { for (const k of state.kpis) updateCard(k.name); if (chart) chart.resetZoom(); loadMain(); }),
      on("band", loadMain),
      on("reset", () => { sparks.clear(); loadSparks(); loadMain(); }),
      on("tick", () => { renderIncidents(); renderSub(); }),
    );

    $("ov-kpis").addEventListener("click", (e) => {
      const card = e.target.closest(".kpi-card[data-metric]");
      if (card) selectMetric(card.dataset.metric);
    });

    // Day-over-day values move with the clock; refresh them now and then.
    const refresh = setInterval(() => { if (state.live && !document.hidden) loadKPIs(); }, 120000);

    renderCards();
    renderIncidents();
    renderDetectors();
    renderSub();
    if (state.kpisLoaded) {
      lastKpis = state.kpis.map((k) => k.name).join(",");
      loadSparks();
      loadMain();
    }

    return {
      unmount() {
        clearInterval(refresh);
        offs.forEach((off) => off());
        if (chart) chart.destroy();
      },
    };
  },
};
