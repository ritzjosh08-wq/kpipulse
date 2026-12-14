// Incidents: a filterable, sortable, paginated table (/incidents) and a
// slide-over with the detail (/incidents/{id}): lifecycle timeline,
// the anomaly chart zoomed to the incident, the root cause summary, and
// Acknowledge / Resolve with optimistic updates.

import { summaryCard } from "../summary.js";
import { api } from "../api.js";
import { esc, humanize, relTime, duration, stamp, segTags, segLabel } from "../format.js";
import { state, on, now, load, save, loadIncidents, loadSeries, upsertIncident } from "../state.js";
import { icon, sevBadge, stateBadge, emptyState, errorState, onRetry, skeletonLines, toast, announce } from "../ui.js";
import { navigate } from "../router.js";
import { TimeSeriesChart } from "../charts/timeseries.js";
import { toPoints } from "../charts/scale.js";
import { incidentTitle } from "./overview.js";

const PAGE = 15;
const SEV_RANK = { critical: 3, warning: 2, info: 1 };
const STATE_RANK = { open: 3, acknowledged: 2, resolved: 1 };
const COLUMNS = [
  { key: "severity", label: "Severity", get: (i) => SEV_RANK[i.severity] || 0 },
  { key: "title", label: "Incident", get: (i) => incidentTitle(i).toLowerCase() },
  { key: "metrics", label: "Metrics", get: (i) => i.metrics.join(","), cls: "hide-sm" },
  { key: "start", label: "Started", get: (i) => Date.parse(i.start) },
  { key: "duration", label: "Duration", get: (i) => endOf(i) - Date.parse(i.start), cls: "num hide-sm" },
  { key: "state", label: "State", get: (i) => STATE_RANK[i.state] || 0 },
];

const filters = load("kp.incFilters", { state: [], severity: [], metric: [] });
let sort = load("kp.incSort", { key: "start", dir: "desc" });

/** endOf is when an incident stopped: the end of its last anomalous bucket. */
function endOf(i) {
  return i.end ? Date.parse(i.end) + state.bucketMs : now();
}

function matches(i, q, skip) {
  if (skip !== "state" && filters.state.length && !filters.state.includes(i.state)) return false;
  if (skip !== "severity" && filters.severity.length && !filters.severity.includes(i.severity)) return false;
  if (skip !== "metric" && filters.metric.length && !i.metrics.some((m) => filters.metric.includes(m))) return false;
  if (q) {
    const rc = i.root_cause || {};
    const hay = [i.id, incidentTitle(i), i.metrics.join(" "), segLabel(rc.top_path || []), i.acked_by || ""].join(" ").toLowerCase();
    if (!hay.includes(q)) return false;
  }
  return true;
}

/** user is who acknowledges: the name saved in Settings, else "dashboard". */
const user = () => load("kp.user", "") || "dashboard";

/* ---------- slide-over ---------- */

function openDetail(id, { onClose }) {
  const prevFocus = document.activeElement;
  const scrim = document.createElement("div");
  scrim.className = "slideover-scrim";
  const panel = document.createElement("aside");
  panel.className = "slideover";
  panel.setAttribute("role", "dialog");
  panel.setAttribute("aria-modal", "true");
  panel.setAttribute("aria-labelledby", "so-title");
  document.body.append(scrim, panel);
  document.getElementById("app").setAttribute("inert", "");
  let chart = null, metric = null, chartSeq = 0, busy = false, chartKey = "", card = null;

  const close = () => onClose();
  scrim.addEventListener("click", close);
  panel.addEventListener("keydown", (e) => {
    if (e.key === "Escape") { e.preventDefault(); close(); }
    if (e.key === "Tab") { // keep focus inside the dialog
      const f = [...panel.querySelectorAll("button:not([disabled]), a[href], summary")].filter((x) => x.offsetParent);
      if (!f.length) return;
      if (e.shiftKey && document.activeElement === f[0]) { e.preventDefault(); f[f.length - 1].focus(); }
      else if (!e.shiftKey && document.activeElement === f[f.length - 1]) { e.preventDefault(); f[0].focus(); }
    }
  });

  function render() {
    const inc = state.incident.get(id);
    if (!state.incidentsLoaded) {
      panel.innerHTML = `<div class="slideover-body"><h2 id="so-title" class="sr-only">Loading incident</h2>${skeletonLines(6)}</div>`;
      return;
    }
    if (!inc) {
      panel.innerHTML = `<div class="slideover-head"><div style="flex:1"><h2 id="so-title">Incident not found</h2></div><button class="icon-btn" type="button" data-close aria-label="Close">${icon("x")}</button></div>
        <div class="slideover-body">${emptyState("No such incident", `There is no incident <span class="mono">${esc(id)}</span>. It may have aged out of the kept history.`, "search")}</div>`;
      panel.querySelector("[data-close]").addEventListener("click", close);
      return;
    }
    const rc = inc.root_cause || {};
    const t = now();
    if (!metric || !inc.metrics.includes(metric)) metric = rc.metric && inc.metrics.includes(rc.metric) ? rc.metric : inc.metrics[0];
    const first = (kind) => inc.timeline.find((e) => e.kind === kind);
    const opened = first("opened") || { ts: inc.start, message: "" };
    const stages = [
      { cls: "detected", title: "Detected", e: opened, ic: "bolt" },
      { cls: "alerted", title: "Alerted", e: first("alert"), ic: "pulse" },
      { cls: "acknowledged", title: "Acknowledged", e: first("acknowledged"), ic: "check" },
      { cls: "resolved", title: "Resolved", e: first("resolved") || (inc.state === "resolved" ? { ts: inc.end, message: "resolved" } : null), ic: "check" },
    ];
    const started = Date.parse(inc.start);
    const keepBody = panel.querySelector(".slideover-body");
    const scroll = keepBody ? keepBody.scrollTop : 0;
    const openDetails = panel.querySelector("details[open]") != null;
    const oldChart = chart && panel.querySelector("#so-chart");
    panel.innerHTML = `
      <div class="slideover-head">
        <div style="flex:1;min-width:0">
          <div class="eyebrow">${sevBadge(inc.severity)}${stateBadge(inc.state)}<span class="mono subtle">${esc(inc.id)}</span></div>
          <h2 id="so-title">${esc(incidentTitle(inc))}</h2>
        </div>
        <button class="icon-btn" type="button" data-close aria-label="Close incident">${icon("x")}</button>
      </div>
      <div class="slideover-body">
        <div id="so-sum-slot"></div>
        <div class="facts">
          <div class="fact"><div class="label">Started</div><div class="value" title="${esc(stamp(started))}">${esc(relTime(inc.start, t))}</div></div>
          <div class="fact"><div class="label">Duration</div><div class="value">${esc(duration(endOf(inc) - started))}${inc.state === "resolved" ? "" : " so far"}</div></div>
          <div class="fact"><div class="label">Anomalies</div><div class="value">${esc(String((inc.anomalies || []).length))}</div></div>
          <div class="fact"><div class="label">${inc.acked_by ? "Owner" : "Metrics"}</div><div class="value">${esc(inc.acked_by || String(inc.metrics.length))}</div></div>
        </div>
        ${rc.summary ? `<section aria-labelledby="so-rc-h"><h3 id="so-rc-h" class="section-title">Root cause</h3><p class="rc-summary">${esc(rc.summary)}</p>
          <div class="rc-tags">${rc.top_path && rc.top_path.length ? segTags(rc.top_path) : ""}<a class="btn btn-secondary btn-sm" href="/root-cause/${encodeURIComponent(inc.id)}">Explain this incident ${icon("arrow-right", "icon-sm")}</a></div></section>` : ""}
        <section aria-labelledby="so-chart-h">
          <div class="section-row"><h3 id="so-chart-h" class="section-title">Anomaly window</h3>
            ${inc.metrics.length > 1 ? `<div class="segmented" role="group" aria-label="Metric">${inc.metrics.map((m) => `<button type="button" data-metric="${esc(m)}" aria-pressed="${m === metric}">${esc(humanize(m))}</button>`).join("")}</div>` : ""}</div>
          <div id="so-chart-slot"></div>
        </section>
        <section aria-labelledby="so-tl-h">
          <h3 id="so-tl-h" class="section-title">Lifecycle</h3>
          <ol class="timeline">${stages.map((s) => `<li class="tl-${s.cls}${s.e ? "" : " is-pending"}">
            <span class="tl-icon">${icon(s.ic)}</span>
            <div><div class="tl-title">${s.title}</div><div class="tl-msg">${s.e ? esc(s.e.message || "") : "Not yet"}</div></div>
            <time class="tl-time"${s.e ? ` datetime="${esc(s.e.ts)}" title="${esc(stamp(Date.parse(s.e.ts)))}"` : ""}>${s.e ? esc(relTime(s.e.ts, t)) : ""}</time></li>`).join("")}</ol>
        </section>
        <details class="activity"${openDetails ? " open" : ""}><summary>All activity (${inc.timeline.length})</summary>
          <ol class="activity-list">${inc.timeline.slice().sort((a, b) => Date.parse(a.ts) - Date.parse(b.ts)).map((e) => `<li><time class="mono">${esc(stamp(Date.parse(e.ts)))}</time><span class="badge">${esc(e.kind)}</span><span>${esc(e.message)}</span></li>`).join("")}</ol>
        </details>
      </div>
      <div class="slideover-foot">
        <a class="btn btn-ghost" href="/metrics/${encodeURIComponent(metric)}">Open ${esc(humanize(metric))}</a>
        ${inc.state === "open" ? `<button class="btn btn-secondary" type="button" data-action="ack"${busy ? " disabled" : ""}>${icon("check", "icon-sm")}Acknowledge</button>` : ""}
        ${inc.state !== "resolved" ? `<button class="btn btn-primary" type="button" data-action="resolve"${busy ? " disabled" : ""}>Resolve</button>` : ""}
      </div>`;
    // the summary card keeps its own state (and SSE subscription)
    if (!card) card = summaryCard(inc.id, { headingId: "so-sum-h" });
    panel.querySelector("#so-sum-slot").replaceWith(card);
    // keep the chart element (and its state) across re-renders
    const slot = panel.querySelector("#so-chart-slot");
    const key = metric + "|" + inc.start + "|" + (inc.end || "");
    if (oldChart && key === chartKey) slot.replaceWith(oldChart);
    else {
      const host = document.createElement("div");
      host.className = "chart";
      host.id = "so-chart";
      host.style.height = "220px";
      host.innerHTML = `<div class="skeleton skel-chart"></div>`;
      slot.replaceWith(host);
      chartKey = key;
      drawChart(inc, host);
    }
    panel.querySelector(".slideover-body").scrollTop = scroll;
    panel.querySelector("[data-close]").addEventListener("click", close);
    for (const b of panel.querySelectorAll("[data-metric]")) b.addEventListener("click", () => { metric = b.dataset.metric; render(); panel.querySelector(`[data-metric="${CSS.escape(metric)}"]`)?.focus(); });
    for (const b of panel.querySelectorAll("[data-action]")) b.addEventListener("click", () => act(b.dataset.action));
  }

  async function drawChart(inc, host) {
    const s = ++chartSeq;
    const start = Date.parse(inc.start), end = endOf(inc);
    const pad = Math.max(20 * 60000, (end - start) * 0.5);
    const from = start - pad, to = Math.min(now(), end + pad);
    if (chart) { chart.destroy(); chart = null; }
    try {
      const series = await loadSeries(metric, { from, to, maxPoints: 400 });
      if (s !== chartSeq || !host.isConnected) return;
      const k = state.kpi.get(metric) || {};
      chart = new TimeSeriesChart(host, { unit: k.unit, label: `${humanize(metric)} around ${inc.id}`, compact: true });
      chart.setData({ points: toPoints(series.points), from, to, incidents: [{ from: start, to: inc.end ? end : null, label: inc.id }] });
    } catch (err) {
      if (s !== chartSeq || !host.isConnected) return;
      host.innerHTML = errorState(err, true);
      onRetry(host, () => drawChart(inc, host));
    }
  }

  async function act(kind) {
    const inc = state.incident.get(id);
    if (!inc || busy) return;
    busy = true;
    // optimistic: show the new state at once, roll back if the server says no
    const optimistic = structuredClone(inc);
    const at = new Date(now()).toISOString();
    if (kind === "ack") {
      optimistic.state = "acknowledged";
      optimistic.acked_by = user();
      optimistic.timeline = [...inc.timeline, { ts: at, kind: "acknowledged", message: "acknowledged by " + user() }];
    } else {
      optimistic.state = "resolved";
      optimistic.end = optimistic.end || at;
      optimistic.timeline = [...inc.timeline, { ts: at, kind: "resolved", message: "resolved by " + user() }];
    }
    upsertIncident(optimistic);
    panel.querySelector("[data-close]")?.focus();
    try {
      const fresh = await api(`/api/incidents/${encodeURIComponent(id)}/${kind === "ack" ? "ack" : "resolve"}`, { method: "POST", body: { by: user() } });
      busy = false;
      upsertIncident(fresh);
      toast({ title: kind === "ack" ? `${id} acknowledged` : `${id} resolved`, body: kind === "ack" ? `Owned by ${user()}.` : "Marked as resolved.", tone: "success", timeout: 4000 });
      announce(`Incident ${id} ${kind === "ack" ? "acknowledged" : "resolved"}.`);
    } catch (err) {
      busy = false;
      upsertIncident(inc);
      toast({ title: `Could not ${kind === "ack" ? "acknowledge" : "resolve"} ${id}`, body: err.message + (err.requestId ? ` (request ${err.requestId})` : ""), tone: "error" });
    }
  }

  // Re-render only when this incident changed, and keep keyboard focus.
  let sig = "";
  const signature = () => {
    const i = state.incident.get(id);
    return i ? [i.state, i.severity, i.end, i.timeline.length, (i.anomalies || []).length, i.metrics.length].join("|") : "none";
  };
  function refresh(force) {
    const next = signature();
    if (!force && next === sig) return;
    sig = next;
    const a = document.activeElement;
    let key = null;
    if (a && panel.contains(a)) {
      if (a.dataset.action) key = `[data-action="${a.dataset.action}"]`;
      else if (a.dataset.metric) key = `[data-metric="${CSS.escape(a.dataset.metric)}"]`;
      else if (a.matches("[data-close]")) key = "[data-close]";
      else if (a.tagName === "SUMMARY") key = "summary";
    }
    render();
    if (key) (panel.querySelector(key) || panel.querySelector("[data-close]"))?.focus();
  }
  sig = signature();
  render();
  panel.querySelector("[data-close]")?.focus();
  const offs = [on("incidents", () => refresh(false)), on("tick", () => refresh(true))];

  return {
    id,
    destroy(restoreFocus = true) {
      offs.forEach((f) => f());
      if (chart) chart.destroy();
      if (card) card.destroy();
      scrim.remove();
      panel.remove();
      document.getElementById("app").removeAttribute("inert");
      if (restoreFocus && prevFocus && prevFocus.isConnected) prevFocus.focus();
    },
  };
}

/* ---------- page ---------- */

export default {
  id: "incidents",
  title: (p) => (p.id ? p.id : "Incidents"),
  crumbs: (p) => (p.id ? [{ label: "Incidents", href: "/incidents" }, { label: p.id }] : [{ label: "Incidents" }]),
  mount(el, params) {
    el.innerHTML = `
      <div class="page-head"><div><h1>Incidents</h1><p id="inc-sub">Anomalies grouped into incidents, with their root cause.</p></div></div>
      <section class="panel">
        <div class="toolbar">
          <label class="search-input"><span class="sr-only">Search incidents</span>${icon("search", "icon-sm")}<input class="input" type="search" id="inc-q" data-search placeholder="Search by ID, metric or segment" autocomplete="off"></label>
          <button class="btn btn-ghost btn-sm" type="button" id="inc-clear" hidden>Clear filters</button>
        </div>
        <div class="filter-bar" id="inc-filters"></div>
        <div class="table-wrap sticky" id="inc-table"></div>
        <div class="table-foot" id="inc-foot"></div>
      </section>`;
    const $ = (id) => el.querySelector("#" + id);
    let q = "", page = 0, detail = null;

    function chips(key, label, values, names = (v) => v) {
      const all = state.incidents.filter((i) => matches(i, q, key));
      return `<div class="chips" role="group" aria-label="${label}"><span class="chip-group-label" aria-hidden="true">${label}</span>${values.map((v) => {
        const n = all.filter((i) => (key === "metric" ? i.metrics.includes(v) : i[key] === v)).length;
        return `<button class="chip" type="button" data-filter="${key}" data-value="${esc(v)}" aria-pressed="${filters[key].includes(v)}">${esc(names(v))} <span class="count">${n}</span></button>`;
      }).join("")}</div>`;
    }

    function render() {
      const host = $("inc-table");
      if (!state.incidentsLoaded) { host.innerHTML = `<div class="panel-body">${skeletonLines(8)}</div>`; $("inc-foot").innerHTML = ""; return; }
      if (state.incidentsError) {
        host.innerHTML = errorState(state.incidentsError);
        onRetry(host, () => { state.incidentsLoaded = false; render(); loadIncidents(); });
        $("inc-foot").innerHTML = "";
        return;
      }
      const cap = (v) => v[0].toUpperCase() + v.slice(1);
      const metrics = [...new Set(state.incidents.flatMap((i) => i.metrics))].sort();
      $("inc-filters").innerHTML =
        chips("state", "State", ["open", "acknowledged", "resolved"], cap) +
        chips("severity", "Severity", ["critical", "warning", "info"], cap) +
        (metrics.length ? chips("metric", "Metric", metrics, humanize) : "");
      $("inc-clear").hidden = !(filters.state.length + filters.severity.length + filters.metric.length > 0 || q);
      const col = COLUMNS.find((c) => c.key === sort.key) || COLUMNS[3];
      const rows = state.incidents.filter((i) => matches(i, q)).sort((a, b) => {
        const x = col.get(a), y = col.get(b);
        const d = x < y ? -1 : x > y ? 1 : 0;
        return (sort.dir === "asc" ? d : -d) || Date.parse(b.start) - Date.parse(a.start);
      });
      const active = state.incidents.filter((i) => i.state !== "resolved").length;
      $("inc-sub").textContent = `${active} active · ${state.incidents.length} in the kept history`;
      const pages = Math.max(1, Math.ceil(rows.length / PAGE));
      page = Math.max(0, Math.min(page, pages - 1));
      const shown = rows.slice(page * PAGE, page * PAGE + PAGE);
      if (!state.incidents.length) {
        host.innerHTML = emptyState("No incidents yet", "When the detectors agree that a metric is off, an incident opens here with its root cause.", "check");
        $("inc-foot").innerHTML = "";
        return;
      }
      if (!rows.length) {
        host.innerHTML = emptyState("Nothing matches these filters", `<button class="btn btn-secondary btn-sm" type="button" data-clear>Clear filters</button>`, "search", true);
        host.querySelector("[data-clear]").addEventListener("click", clearFilters);
        $("inc-foot").innerHTML = "";
        return;
      }
      const focusedId = document.activeElement && host.contains(document.activeElement) ? document.activeElement.dataset.id : null;
      const t = now();
      host.innerHTML = `<table class="table">
        <caption class="sr-only">Incidents, sorted by ${esc(col.label)} ${sort.dir === "asc" ? "ascending" : "descending"}. Press Enter on a row to open it.</caption>
        <thead><tr>${COLUMNS.map((c) => `<th scope="col" class="${c.cls || ""}" aria-sort="${c.key === sort.key ? (sort.dir === "asc" ? "ascending" : "descending") : "none"}"><button type="button" data-sort="${c.key}">${c.label}${icon(c.key === sort.key ? (sort.dir === "asc" ? "arrow-up" : "arrow-down") : "sort")}</button></th>`).join("")}</tr></thead>
        <tbody>${shown.map((i) => {
          const rc = i.root_cause || {};
          return `<tr class="clickable${detail && detail.id === i.id ? " is-selected" : ""}" tabindex="0" data-id="${esc(i.id)}">
            <td>${sevBadge(i.severity)}</td>
            <td><div class="cell-title" title="${esc(incidentTitle(i))}">${esc(incidentTitle(i))}</div><div class="cell-sub"><span class="mono">${esc(i.id)}</span>${rc.top_path && rc.top_path.length ? " · " + esc(segLabel(rc.top_path)) : ""}</div></td>
            <td class="hide-sm">${esc(i.metrics.map(humanize).join(", "))}</td>
            <td><time datetime="${esc(i.start)}" title="${esc(stamp(Date.parse(i.start)))}">${esc(relTime(i.start, t))}</time></td>
            <td class="num hide-sm">${esc(duration(endOf(i) - Date.parse(i.start)))}</td>
            <td>${stateBadge(i.state)}</td></tr>`;
        }).join("")}</tbody></table>`;
      $("inc-foot").innerHTML = `<span>Showing ${page * PAGE + 1}–${page * PAGE + shown.length} of ${rows.length}</span>
        <div class="pager"><button class="btn btn-ghost btn-sm" type="button" data-page="-1"${page === 0 ? " disabled" : ""} aria-label="Previous page">${icon("chevron-left", "icon-sm")}</button>
        <span>Page ${page + 1} of ${pages}</span>
        <button class="btn btn-ghost btn-sm" type="button" data-page="1"${page >= pages - 1 ? " disabled" : ""} aria-label="Next page">${icon("chevron-right", "icon-sm")}</button></div>`;
      if (focusedId) host.querySelector(`tr[data-id="${CSS.escape(focusedId)}"]`)?.focus();
    }

    function clearFilters() {
      filters.state = []; filters.severity = []; filters.metric = [];
      q = ""; $("inc-q").value = ""; page = 0;
      save("kp.incFilters", filters);
      render();
    }

    function show(id) {
      if ((detail && detail.id) === (id || undefined)) return;
      if (detail) { detail.destroy(!id); detail = null; }
      if (id) detail = openDetail(id, { onClose: () => navigate("/incidents") });
      render();
      if (!id) {
        // back from the slide-over: return focus to the row
        const last = sessionStorage.getItem("kp.lastIncident");
        if (last) $("inc-table").querySelector(`tr[data-id="${CSS.escape(last)}"]`)?.focus();
      } else sessionStorage.setItem("kp.lastIncident", id);
    }

    $("inc-q").addEventListener("input", (e) => { q = e.target.value.trim().toLowerCase(); page = 0; render(); });
    $("inc-clear").addEventListener("click", clearFilters);
    el.addEventListener("click", (e) => {
      const f = e.target.closest("[data-filter]");
      if (f) {
        const list = filters[f.dataset.filter];
        const i = list.indexOf(f.dataset.value);
        if (i >= 0) list.splice(i, 1); else list.push(f.dataset.value);
        save("kp.incFilters", filters);
        page = 0;
        render();
        el.querySelector(`[data-filter="${f.dataset.filter}"][data-value="${CSS.escape(f.dataset.value)}"]`)?.focus();
        return;
      }
      const s = e.target.closest("[data-sort]");
      if (s) {
        sort = { key: s.dataset.sort, dir: sort.key === s.dataset.sort && sort.dir === "desc" ? "asc" : "desc" };
        save("kp.incSort", sort);
        render();
        el.querySelector(`[data-sort="${s.dataset.sort}"]`)?.focus();
        return;
      }
      const p = e.target.closest("[data-page]");
      if (p) { page += Number(p.dataset.page); render(); return; }
      const tr = e.target.closest("tr[data-id]");
      if (tr) navigate("/incidents/" + encodeURIComponent(tr.dataset.id));
    });
    el.addEventListener("keydown", (e) => {
      const tr = e.target.closest("tr[data-id]");
      if (!tr) return;
      if (e.key === "Enter" || e.key === " ") { e.preventDefault(); navigate("/incidents/" + encodeURIComponent(tr.dataset.id)); }
      else if (e.key === "ArrowDown" || e.key === "j") { e.preventDefault(); tr.nextElementSibling?.focus(); }
      else if (e.key === "ArrowUp" || e.key === "k") { e.preventDefault(); tr.previousElementSibling?.focus(); }
    });

    const offs = [on("incidents", render), on("tick", render)];
    render();
    if (params.id) show(params.id);
    return {
      update(p) { show(p.id || null); return true; },
      unmount() {
        offs.forEach((f) => f());
        if (detail) detail.destroy(false);
      },
    };
  },
};
