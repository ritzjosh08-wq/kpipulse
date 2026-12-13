// KPI Pulse dashboard. Vanilla JS, no build step, no dependencies.
//
// Data flow: an initial load over the JSON API, then the Server-Sent Events
// stream (/api/stream) applies "point", "anomaly" and "incident" events to
// an in-memory model. All drawing is coalesced into one animation frame.
"use strict";

(() => {
  // ------------------------------------------------------------ utilities
  const $ = (sel, root = document) => root.querySelector(sel);
  const $$ = (sel, root = document) => Array.from(root.querySelectorAll(sel));
  const SVGNS = "http://www.w3.org/2000/svg";
  const SEV_RANK = { none: 0, info: 1, warning: 2, critical: 3 };
  const MAX_POINTS = 2880;

  function h(tag, attrs, ...children) {
    const el = document.createElement(tag);
    for (const [k, v] of Object.entries(attrs || {})) {
      if (v == null || v === false) continue;
      if (k === "class") el.className = v;
      else if (k.startsWith("on")) el.addEventListener(k.slice(2), v);
      else el.setAttribute(k, v === true ? "" : v);
    }
    for (const c of children.flat(2)) if (c != null && c !== false) el.append(c.nodeType ? c : String(c));
    return el;
  }
  function s(tag, attrs, ...children) {
    const el = document.createElementNS(SVGNS, tag);
    for (const [k, v] of Object.entries(attrs || {})) if (v != null) el.setAttribute(k, v);
    for (const c of children.flat()) if (c != null) el.append(c.nodeType ? c : String(c));
    return el;
  }
  const local = {
    get(k, d) { try { const v = localStorage.getItem(k); return v == null ? d : v; } catch { return d; } },
    set(k, v) { try { v == null || v === "" ? localStorage.removeItem(k) : localStorage.setItem(k, v); } catch { /* private mode */ } },
  };
  const valid = (v) => typeof v === "number" && Number.isFinite(v);
  const ms = (t) => (typeof t === "number" ? t : Date.parse(t));

  // ------------------------------------------------------------ formatting
  const nf0 = new Intl.NumberFormat(undefined, { maximumFractionDigits: 0 });
  const nf1 = new Intl.NumberFormat(undefined, { maximumFractionDigits: 1 });
  const nfc = new Intl.NumberFormat(undefined, { notation: "compact", maximumFractionDigits: 1 });
  function fmt(v, kpi, compact) {
    if (!valid(v)) return "—";
    const unit = kpi && kpi.unit;
    const a = Math.abs(v);
    const n = a >= 10000 ? (compact ? nfc.format(a) : nf0.format(a)) : a >= 100 ? nf0.format(a) : nf1.format(a);
    const sign = v < 0 ? "−" : "";
    if (unit === "$") return sign + "$" + n;
    if (unit === "%") return sign + n + "%";
    return sign + n + (unit ? " " + unit : "");
  }
  const signed = (v, kpi) => (valid(v) ? (v > 0 ? "+" : "") + fmt(v, kpi, true) : "—");
  const pct = (v) => (valid(v) ? (v > 0 ? "+" : v < 0 ? "−" : "") + nf1.format(Math.abs(v) * 100) + "%" : "—");
  const timeFmt = new Intl.DateTimeFormat(undefined, { hour: "2-digit", minute: "2-digit" });
  const dateTimeFmt = new Intl.DateTimeFormat(undefined, { month: "short", day: "numeric", hour: "2-digit", minute: "2-digit" });
  const tShort = (t) => timeFmt.format(new Date(t));
  const tLong = (t) => dateTimeFmt.format(new Date(t));
  function dur(msec) {
    const m = Math.round(msec / 60000);
    if (m < 1) return "<1 min";
    if (m < 60) return m + " min";
    const hh = Math.floor(m / 60), mm = m % 60;
    return hh + " h" + (mm ? " " + mm + " min" : "");
  }
  // parseDuration reads Go duration strings such as "1m0s" or "30s".
  function parseDuration(str) {
    let total = 0;
    for (const m of String(str || "").matchAll(/(\d+(?:\.\d+)?)(ms|h|m|s)/g)) total += Number(m[1]) * { ms: 1, s: 1000, m: 60000, h: 3600000 }[m[2]];
    return total;
  }
  const label = (path) => (path || []).map((d) => d.name + "=" + d.value).join(" / ");

  // ------------------------------------------------------------ state
  const state = {
    kpis: [], byName: new Map(), detectors: [], bucketMs: 60000, version: "",
    series: new Map(),        // metric -> points (ascending ts in ms)
    anomalies: [],            // newest first
    incidents: new Map(),     // id -> incident
    range: Number(local.get("kp-range", 180)),
    detector: local.get("kp-detector", "ensemble"),
    paused: false, pending: [],
    view: "overview", kpi: null, zoom: null,
    drawer: null,             // id of the incident in the drawer
    sort: { key: "start", dir: -1 },
    token: local.get("kp-token", ""), who: local.get("kp-who", ""),
    lastId: 0, es: null, lastBucket: 0, connected: false,
  };

  // ------------------------------------------------------------ API
  async function api(path, opts = {}) {
    const headers = Object.assign({ Accept: "application/json" }, opts.headers || {});
    if (state.token) headers.Authorization = "Bearer " + state.token;
    if (opts.body) headers["Content-Type"] = "application/json";
    const res = await fetch(path, Object.assign({}, opts, { headers }));
    const text = await res.text();
    let body = null;
    try { body = text ? JSON.parse(text) : null; } catch { body = { error: text }; }
    if (!res.ok) {
      const err = new Error((body && body.error) || res.statusText);
      err.status = res.status;
      throw err;
    }
    return body;
  }

  function normPoint(p) {
    return {
      ts: ms(p.ts), value: p.value, expected: p.expected, lower: p.lower, upper: p.upper,
      anomaly: !!p.anomaly, detectors: p.detectors || null,
    };
  }
  // band returns the expected value and range a point shows for the
  // selected detector; live points carry every detector's view.
  function band(p) {
    if (state.detector === "ensemble" || !p.detectors) return p;
    const d = p.detectors.find((x) => x.name === state.detector);
    return d || { expected: null, lower: null, upper: null };
  }

  async function loadSeries(metric) {
    const q = new URLSearchParams({ limit: String(MAX_POINTS) });
    if (state.detector !== "ensemble") q.set("detector", state.detector);
    const res = await api(`/api/kpis/${encodeURIComponent(metric)}/series?` + q);
    const pts = (res.points || []).map(normPoint);
    if (state.detector !== "ensemble") {
      // The query returned the detector's own band; keep it as the point's.
      for (const p of pts) p.detectors = [{ name: state.detector, expected: p.expected, lower: p.lower, upper: p.upper }];
    }
    state.series.set(metric, pts);
    if (pts.length) state.lastBucket = Math.max(state.lastBucket, pts[pts.length - 1].ts);
  }

  async function loadAll() {
    const [kpis, anomalies, incidents, version] = await Promise.all([
      api("/api/kpis"), api("/api/anomalies?limit=500"), api("/api/incidents?limit=500"), api("/api/version").catch(() => ({})),
    ]);
    state.kpis = kpis.metrics || [];
    state.byName = new Map(state.kpis.map((k) => [k.name, k]));
    state.detectors = kpis.detectors || [];
    state.bucketMs = parseDuration(kpis.bucket) || 60000;
    state.version = version.version || "";
    state.anomalies = (anomalies || []).map((a) => Object.assign(a, { tsMs: ms(a.ts) }));
    state.incidents = new Map((incidents || []).map((i) => [i.id, i]));
    setupDetectorSelect();
    await Promise.all(state.kpis.map((k) => loadSeries(k.name)));
    if (!state.kpi || !state.byName.has(state.kpi)) state.kpi = state.kpis.length ? state.kpis[0].name : null;
  }

  // ------------------------------------------------------------ live stream
  let retry = 0;
  function connect() {
    clearTimeout(retry);
    if (state.es) state.es.close();
    const q = new URLSearchParams();
    if (state.token) q.set("access_token", state.token);
    if (state.lastId) q.set("last_event_id", String(state.lastId));
    const es = new EventSource("/api/stream" + (q.toString() ? "?" + q : ""));
    state.es = es;
    setConn("connecting");
    es.addEventListener("hello", () => { state.connected = true; setConn(state.paused ? "paused" : "live"); });
    es.addEventListener("reset", () => { state.lastId = 0; reload(); });
    for (const ev of ["point", "anomaly", "incident"]) {
      es.addEventListener(ev, (e) => {
        if (e.lastEventId) state.lastId = Number(e.lastEventId);
        let data;
        try { data = JSON.parse(e.data); } catch { return; }
        if (state.paused) { state.pending.push([ev, data]); return; }
        apply(ev, data);
      });
    }
    es.onerror = () => {
      state.connected = false;
      setConn("down");
      // EventSource would reconnect by itself, but without our updated
      // last_event_id query parameter: reopen with the latest one.
      es.close();
      retry = setTimeout(connect, 2000);
    };
  }

  function apply(ev, data) {
    switch (ev) {
      case "point": {
        const p = normPoint(data.point);
        let pts = state.series.get(data.metric);
        if (!pts) { pts = []; state.series.set(data.metric, pts); }
        if (pts.length && pts[pts.length - 1].ts >= p.ts) return;
        pts.push(p);
        if (pts.length > MAX_POINTS) pts.splice(0, pts.length - MAX_POINTS);
        state.lastBucket = Math.max(state.lastBucket, p.ts);
        if (!state.byName.has(data.metric)) reloadSoon();
        break;
      }
      case "anomaly":
        data.tsMs = ms(data.ts);
        state.anomalies.unshift(data);
        if (state.anomalies.length > 500) state.anomalies.length = 500;
        break;
      case "incident": {
        const i = data.incident;
        state.incidents.set(i.id, i);
        if (data.kind === "opened" || data.kind === "escalated") {
          toast(`${i.id} ${data.kind}`, (i.root_cause && i.root_cause.summary) || i.metrics.join(", "), i.severity, () => openIncident(i.id));
        }
        break;
      }
      default:
        return;
    }
    schedule();
  }

  let reloadTimer = 0;
  function reloadSoon() { clearTimeout(reloadTimer); reloadTimer = setTimeout(reload, 500); }
  async function reload() {
    try { await loadAll(); schedule(); } catch (e) { showError(e); }
  }

  // ------------------------------------------------------------ render loop
  let frame = 0;
  function schedule() { if (!frame) frame = requestAnimationFrame(() => { frame = 0; render(); }); }
  function render() {
    renderChrome();
    if (state.view === "overview") renderOverview();
    else if (state.view === "incidents") renderIncidents();
    else if (state.view === "kpis") renderKpis();
    else if (state.view === "settings") renderSettings();
    if (state.drawer) renderDrawer();
  }
  function visible(pts) {
    if (!pts || !pts.length) return [];
    const start = pts[pts.length - 1].ts - state.range * 60000;
    let i = pts.length - 1;
    while (i > 0 && pts[i - 1].ts >= start) i--;
    return pts.slice(i);
  }
  const activeIncidents = () => [...state.incidents.values()].filter((i) => i.state !== "resolved");
  const incidentsFor = (metric) => [...state.incidents.values()].filter((i) => i.metrics.includes(metric));
  function anomalyMap(metric) {
    const m = new Map();
    for (const a of state.anomalies) if (a.metric === metric) m.set(a.tsMs, a);
    return m;
  }

  function setConn(kind) {
    $("#conn-dot").className = "dot " + ({ live: "live", paused: "paused", down: "down" }[kind] || "");
    $("#conn-text").textContent = { live: "Live", paused: "Paused", down: "Reconnecting…", connecting: "Connecting…" }[kind] || kind;
  }
  function renderChrome() {
    const n = activeIncidents().length;
    const pill = $("#nav-active");
    pill.hidden = n === 0;
    pill.textContent = n;
    $("#last-bucket").textContent = state.lastBucket ? "Last bucket " + tShort(state.lastBucket) : "";
    $("#version").textContent = state.version ? "KPI Pulse " + state.version : "";
    for (const b of $$("#range button")) b.setAttribute("aria-checked", String(Number(b.dataset.range) === state.range));
    for (const a of $$(".sidenav a[data-route]")) {
      if (a.dataset.route === state.view) a.setAttribute("aria-current", "page"); else a.removeAttribute("aria-current");
    }
  }

  // ------------------------------------------------------------ overview
  function renderOverview() {
    const cards = $("#cards");
    cards.setAttribute("aria-busy", "false");
    cards.replaceChildren(...(state.kpis.length ? state.kpis.map(card) : [empty("No KPIs yet", "Send points to /api/ingest or start kpigen.")]));
    const act = activeIncidents().sort((a, b) => SEV_RANK[b.severity] - SEV_RANK[a.severity] || ms(b.start) - ms(a.start));
    const banner = $("#active-banner");
    const crit = act.filter((i) => i.severity === "critical");
    banner.hidden = crit.length === 0;
    if (crit.length) {
      const i = crit[0];
      banner.replaceChildren(h("strong", null, `${crit.length} critical incident${crit.length > 1 ? "s" : ""}`),
        h("span", null, (i.root_cause && i.root_cause.summary) || i.metrics.join(", ")),
        h("span", { class: "spacer" }), h("button", { class: "btn", onclick: () => openIncident(i.id) }, "Investigate"));
    }
    $("#active-list").replaceChildren(...(act.length ? act.slice(0, 6).map(incRow) : [empty("All clear", "No active incidents.")]));
    const feed = $("#feed");
    const items = state.anomalies.slice(0, 40).map((a) => {
      const k = state.byName.get(a.metric);
      return h("li", null,
        h("time", { datetime: a.ts }, tShort(a.tsMs)),
        h("span", null, h("b", null, a.metric), a.value < a.expected ? " dropped to " : " rose to ", fmt(a.value, k, true),
          h("span", { class: "stat" }, " vs " + fmt(a.expected, k, true) + " · " + a.detector)),
        badge(a.severity));
    });
    feed.replaceChildren(...(items.length ? items : [h("li", { class: "stat" }, "No anomalies yet.")]));
  }

  function card(k) {
    const pts = visible(state.series.get(k.name));
    const last = pts[pts.length - 1];
    const open = incidentsFor(k.name).some((i) => i.state !== "resolved");
    const b = last ? band(last) : {};
    const dev = last && valid(b.expected) && b.expected !== 0 ? (last.value - b.expected) / Math.abs(b.expected) : NaN;
    const out = last && valid(b.lower) && valid(b.upper) && (last.value < b.lower || last.value > b.upper);
    return h("button", { class: "card" + (open ? " alert" : ""), onclick: () => go("kpis", k.name), "aria-label": `${k.name}: open chart` },
      h("div", { class: "card-top" }, h("span", { class: "card-name" }, k.description || k.name),
        badge(open ? "critical" : last ? "healthy" : "warming", open ? "incident" : last ? "healthy" : "no data")),
      h("div", { class: "card-value" }, last ? fmt(last.value, k, true) : "—"),
      h("div", { class: "card-delta" + (out ? " bad" : "") }, h("span", { class: "num" }, pct(dev)), " vs expected ", valid(b.expected) ? fmt(b.expected, k, true) : "—"),
      spark(pts, anomalyMap(k.name)));
  }

  function spark(pts, anoms) {
    const W = 260, H = 44;
    const svg = s("svg", { class: "spark", viewBox: `0 0 ${W} ${H}`, preserveAspectRatio: "none", "aria-hidden": "true" });
    if (pts.length < 2) return svg;
    const { x, y } = scales(pts, W, H, 3);
    svg.append(s("path", { class: "b", d: bandPath(pts, x, y) }), s("path", { class: "v", d: linePath(pts, x, y, (p) => p.value) }));
    for (const p of pts) if (p.anomaly || anoms.has(p.ts)) svg.append(s("circle", { class: "a", cx: x(p.ts), cy: y(p.value), r: 2.6 }));
    return svg;
  }

  function incRow(i) {
    const rc = i.root_cause;
    return h("button", { class: "inc-row", onclick: () => openIncident(i.id) },
      badge(i.severity),
      h("span", null, h("span", { class: "title" }, i.metrics.join(", ")), h("br"),
        h("span", { class: "meta" }, rc && rc.top_path && rc.top_path.length ? label(rc.top_path) : (rc && rc.summary) || "no breakdown")),
      h("span", { class: "meta" }, i.id + " · " + dur(ms(i.end) - ms(i.start) + state.bucketMs)));
  }

  // ------------------------------------------------------------ incidents
  const impact = (i) => (i.root_cause && valid(i.root_cause.delta) ? i.root_cause.delta : 0);
  function renderIncidents() {
    const q = $("#inc-q").value.trim().toLowerCase();
    const st = $("#inc-status").value, sev = $("#inc-sev").value;
    const list = [...state.incidents.values()].filter((i) => {
      if (st === "active" ? i.state === "resolved" : st && i.state !== st) return false;
      if (sev && SEV_RANK[i.severity] < SEV_RANK[sev]) return false;
      if (q) {
        const hay = [i.id, i.metrics.join(" "), i.root_cause ? i.root_cause.summary + " " + label(i.root_cause.top_path) : ""].join(" ").toLowerCase();
        if (!hay.includes(q)) return false;
      }
      return true;
    });
    const key = {
      severity: (i) => SEV_RANK[i.severity], id: (i) => i.id, kpi: (i) => i.metrics.join(","),
      cause: (i) => (i.root_cause ? label(i.root_cause.top_path) : ""), start: (i) => ms(i.start),
      duration: (i) => ms(i.end) - ms(i.start), impact: (i) => Math.abs(impact(i)), state: (i) => i.state,
    }[state.sort.key];
    list.sort((a, b) => { const x = key(a), y = key(b); return (x < y ? -1 : x > y ? 1 : 0) * state.sort.dir; });
    $("#inc-count").textContent = `${list.length} incident${list.length === 1 ? "" : "s"}`;
    for (const th of $$("#inc-table th")) th.setAttribute("aria-sort", th.dataset.sort === state.sort.key ? (state.sort.dir > 0 ? "ascending" : "descending") : "none");
    const rows = list.map((i) => {
      const k = state.byName.get(i.root_cause ? i.root_cause.metric : i.metrics[0]);
      return h("tr", { tabindex: "0", onclick: () => openIncident(i.id), onkeydown: (e) => { if (e.key === "Enter") openIncident(i.id); } },
        h("td", null, badge(i.severity)), h("td", null, i.id), h("td", null, i.metrics.join(", ")),
        h("td", { class: "cause", title: i.root_cause ? i.root_cause.summary : "" }, i.root_cause && i.root_cause.top_path.length ? label(i.root_cause.top_path) : "—"),
        h("td", null, tLong(ms(i.start))), h("td", null, dur(ms(i.end) - ms(i.start) + state.bucketMs)),
        h("td", { class: "num" }, signed(impact(i), k)), h("td", null, badge(i.state)));
    });
    $("#inc-table tbody").replaceChildren(...(rows.length ? rows : [h("tr", null, h("td", { colspan: "8" }, empty("Nothing here", "No incidents match these filters.")))]));
    renderTimeline();
  }

  // renderTimeline draws one lane per KPI with a bar per incident over the
  // selected time range.
  function renderTimeline() {
    const el = $("#inc-timeline");
    const end = state.lastBucket || Date.now();
    const start = end - state.range * 60000;
    $("#tl-range").textContent = `${tLong(start)} – ${tShort(end)}`;
    const lanes = state.kpis.map((k) => k.name);
    const W = Math.max(320, el.clientWidth || 800), LH = 26, L = 130, R = 8, T = 2;
    const H = T + lanes.length * LH + 20;
    const x = (t) => L + ((t - start) / (end - start)) * (W - L - R);
    const svg = s("svg", { viewBox: `0 0 ${W} ${H}`, height: H, role: "group", "aria-label": "Incident timeline" });
    lanes.forEach((name, li) => {
      const y = T + li * LH;
      svg.append(s("rect", { class: "lane", x: L, y: y + 4, width: W - L - R, height: LH - 8, rx: 4 }), s("text", { class: "lbl", x: 0, y: y + LH / 2 + 4 }, name));
    });
    for (const i of state.incidents.values()) {
      const a = ms(i.start), b = ms(i.end) + state.bucketMs;
      if (b < start || a > end) continue;
      for (const m of i.metrics) {
        const li = lanes.indexOf(m);
        if (li < 0) continue;
        const x0 = x(Math.max(a, start)), x1 = Math.max(x0 + 4, x(Math.min(b, end)));
        const bar = s("rect", { class: `bar ${i.severity} ${i.state}`, x: x0, y: T + li * LH + 6, width: x1 - x0, height: LH - 12, rx: 3, tabindex: "0", role: "button",
          "aria-label": `${i.id} on ${m}, ${i.severity}, ${i.state}` }, s("title", null, `${i.id} · ${i.severity} · ${i.state}\n${(i.root_cause && i.root_cause.summary) || ""}`));
        bar.addEventListener("click", () => openIncident(i.id));
        bar.addEventListener("keydown", (e) => { if (e.key === "Enter") openIncident(i.id); });
        svg.append(bar);
      }
    }
    for (let k = 0; k <= 4; k++) {
      const t = start + ((end - start) * k) / 4;
      svg.append(s("text", { x: x(t), y: H - 4, "text-anchor": k === 0 ? "start" : k === 4 ? "end" : "middle" }, tShort(t)));
    }
    svg.append(s("line", { class: "now", x1: x(end), x2: x(end), y1: T, y2: H - 16 }));
    el.replaceChildren(svg);
  }

  // ------------------------------------------------------------ KPI detail
  function renderKpis() {
    $("#kpi-chips").replaceChildren(...state.kpis.map((k) => {
      const open = incidentsFor(k.name).some((i) => i.state !== "resolved");
      return h("button", { class: "chip", role: "tab", "aria-selected": String(k.name === state.kpi), onclick: () => go("kpis", k.name) },
        k.name, open ? h("span", { class: "warn", "aria-label": "active incident" }, "●") : null);
    }));
    const k = state.byName.get(state.kpi);
    const host = $("#kpi-detail");
    if (!k) { host.replaceChildren(empty("No KPIs yet", "Send points to /api/ingest or start kpigen.")); return; }
    const pts = visible(state.series.get(k.name));
    const last = pts[pts.length - 1];
    const panel = h("section", { class: "panel chart-panel" },
      h("div", { class: "chart-head" }, h("h2", null, k.description || k.name),
        h("span", { class: "expr" }, `${k.name} · ${k.agg} per ${dur(state.bucketMs)} · band: ${state.detector}`),
        state.zoom ? h("button", { class: "btn zoomed", onclick: () => { state.zoom = null; schedule(); } }, "Reset zoom") : null),
      chart(pts, k, { height: 300, zoom: true }),
      h("div", { class: "legend" },
        h("span", null, h("i", { style: "background:var(--line)" }), "actual"),
        h("span", null, h("i", { style: "background:var(--expected)" }), "expected"),
        h("span", null, h("i", { style: "background:var(--band);height:10px" }), "expected range"),
        h("span", null, h("i", { style: "background:var(--critical);height:8px;width:8px;border-radius:50%" }), "anomaly"),
        h("span", null, h("i", { style: "background:var(--incident);height:10px" }), "incident")));
    const det = last && last.detectors && last.detectors.length > 1
      ? h("section", { class: "panel" }, h("h2", null, "Detectors on the last bucket"),
        h("div", { class: "det-row" }, last.detectors.map((d) => h("span", { class: "det-chip" + (d.fired ? " fired" : "") + (d.warm ? "" : " cold"), title: d.warm ? "score in σ" : "warming up" },
          `${d.name} ${valid(d.score) ? (d.score > 0 ? "+" : "") + d.score.toFixed(1) : "—"}`))))
      : h("section", { class: "panel" }, h("h2", null, "Detectors"), h("p", { class: "sub" }, "Per-detector scores appear with the next live bucket."));
    const incs = incidentsFor(k.name).sort((a, b) => ms(b.start) - ms(a.start)).slice(0, 8);
    host.replaceChildren(panel, h("div", { class: "grid-2" }, det,
      h("section", { class: "panel" }, h("h2", null, "Incidents"), incs.length ? h("div", null, incs.map(incRow)) : empty("None", "No incidents for this KPI."))));
  }

  // ------------------------------------------------------------ charts
  function scales(pts, W, H, pad, win) {
    let t0 = pts[0].ts, t1 = pts[pts.length - 1].ts;
    if (win) { t0 = win[0]; t1 = win[1]; }
    let lo = Infinity, hi = -Infinity;
    for (const p of pts) {
      if (p.ts < t0 || p.ts > t1) continue;
      const b = band(p);
      for (const v of [p.value, b.lower, b.upper]) if (valid(v)) { lo = Math.min(lo, v); hi = Math.max(hi, v); }
    }
    if (!valid(lo)) { lo = 0; hi = 1; }
    if (hi === lo) { hi += 1; lo -= 1; }
    const span = hi - lo;
    lo -= span * 0.06; hi += span * 0.06;
    const top = pad.top ?? pad, bottom = pad.bottom ?? pad, left = pad.left ?? pad, right = pad.right ?? pad;
    const x = (t) => left + ((t - t0) / Math.max(1, t1 - t0)) * (W - left - right);
    const y = (v) => top + (1 - (v - lo) / (hi - lo)) * (H - top - bottom);
    x.inv = (px) => t0 + ((px - left) / (W - left - right)) * (t1 - t0);
    return { x, y, lo, hi, t0, t1 };
  }
  function linePath(pts, x, y, get) {
    let d = "", pen = false;
    for (const p of pts) {
      const v = get(p);
      if (!valid(v)) { pen = false; continue; }
      d += (pen ? "L" : "M") + x(p.ts).toFixed(1) + "," + y(v).toFixed(1);
      pen = true;
    }
    return d;
  }
  function bandPath(pts, x, y) {
    let d = "", run = [];
    const flush = () => {
      if (run.length > 1) {
        d += "M" + run.map((p) => x(p.ts).toFixed(1) + "," + y(band(p).upper).toFixed(1)).join("L");
        d += "L" + run.slice().reverse().map((p) => x(p.ts).toFixed(1) + "," + y(band(p).lower).toFixed(1)).join("L") + "Z";
      }
      run = [];
    };
    for (const p of pts) { const b = band(p); if (valid(b.lower) && valid(b.upper)) run.push(p); else flush(); }
    flush();
    return d;
  }

  // chart draws actual vs the expected band with anomaly markers and
  // incident shading, a crosshair tooltip and (optionally) drag-to-zoom.
  function chart(allPts, k, opts) {
    const wrap = h("div", { class: "chart" + (opts.height < 250 ? " small" : ""), tabindex: "0", role: "img",
      "aria-label": `${k.name}: actual value against the expected range` });
    const W = 1000, H = opts.height || 300;
    const win = opts.zoom ? state.zoom : opts.window || null;
    const pts = win ? allPts.filter((p) => p.ts >= win[0] && p.ts <= win[1]) : allPts;
    if (pts.length < 2) { wrap.append(empty("Not enough data", "Waiting for buckets…")); return wrap; }
    const svg = s("svg", { viewBox: `0 0 ${W} ${H}`, preserveAspectRatio: "none" });
    wrap.append(svg);
    const pad = { top: 10, bottom: 22, left: 64, right: 10 };
    const sc = scales(pts, W, H, pad, win && [Math.max(win[0], pts[0].ts), Math.min(win[1], pts[pts.length - 1].ts)]);
    const { x, y } = sc;
    const grid = s("g", { class: "grid" }), ax = s("g", { class: "axis" });
    for (let i = 0; i <= 4; i++) {
      const v = sc.lo + ((sc.hi - sc.lo) * i) / 4;
      grid.append(s("line", { x1: pad.left, x2: W - pad.right, y1: y(v), y2: y(v) }));
      ax.append(s("text", { x: pad.left - 6, y: y(v) + 4, "text-anchor": "end" }, fmt(v, k, true)));
    }
    for (let i = 0; i <= 5; i++) {
      const t = sc.t0 + ((sc.t1 - sc.t0) * i) / 5;
      ax.append(s("text", { x: x(t), y: H - 5, "text-anchor": i === 0 ? "start" : i === 5 ? "end" : "middle" }, tShort(t)));
    }
    svg.append(grid);
    for (const i of incidentsFor(k.name)) {
      const a = Math.max(ms(i.start), sc.t0), b = Math.min(ms(i.end) + state.bucketMs, sc.t1);
      if (b <= a) continue;
      svg.append(s("rect", { class: "inc", x: x(a), y: pad.top, width: Math.max(2, x(b) - x(a)), height: H - pad.top - pad.bottom }),
        s("line", { class: "inc-edge", x1: x(a), x2: x(a), y1: pad.top, y2: H - pad.bottom }));
    }
    svg.append(s("path", { class: "band", d: bandPath(pts, x, y) }),
      s("path", { class: "expected", d: linePath(pts, x, y, (p) => band(p).expected), "vector-effect": "non-scaling-stroke" }),
      s("path", { class: "value", d: linePath(pts, x, y, (p) => p.value), "vector-effect": "non-scaling-stroke" }), ax);
    const anoms = anomalyMap(k.name);
    for (const p of pts) {
      const a = anoms.get(p.ts);
      if (!a && !p.anomaly) continue;
      svg.append(s("ellipse", { class: "mark " + (a ? a.severity : "warning"), cx: x(p.ts), cy: y(p.value), rx: 4.5 * W / Math.max(300, wrap.clientWidth || 900), ry: 4.5 }));
    }
    const cross = s("line", { class: "cross", y1: pad.top, y2: H - pad.bottom, visibility: "hidden", "vector-effect": "non-scaling-stroke" });
    const sel = s("rect", { class: "sel", y: pad.top, height: H - pad.top - pad.bottom, visibility: "hidden" });
    svg.append(sel, cross);
    const tip = $("#tooltip");
    const toX = (e) => { const r = svg.getBoundingClientRect(); return ((e.clientX - r.left) / r.width) * W; };
    const nearest = (px) => {
      const t = x.inv(px);
      let best = pts[0];
      for (const p of pts) if (Math.abs(p.ts - t) < Math.abs(best.ts - t)) best = p;
      return best;
    };
    let dragFrom = null;
    wrap.addEventListener("pointermove", (e) => {
      const px = toX(e);
      const p = nearest(px);
      cross.setAttribute("x1", x(p.ts)); cross.setAttribute("x2", x(p.ts)); cross.setAttribute("visibility", "visible");
      if (dragFrom != null) {
        sel.setAttribute("x", Math.min(dragFrom, px)); sel.setAttribute("width", Math.abs(px - dragFrom)); sel.setAttribute("visibility", "visible");
      }
      const b = band(p), a = anoms.get(p.ts);
      tip.replaceChildren(h("div", { class: "t" }, tLong(p.ts)),
        h("div", { class: "row" }, h("span", null, "Actual"), h("b", null, fmt(p.value, k))),
        h("div", { class: "row" }, h("span", null, "Expected"), h("span", null, fmt(b.expected, k))),
        h("div", { class: "row" }, h("span", null, "Range"), h("span", null, valid(b.lower) ? `${fmt(b.lower, k, true)} – ${fmt(b.upper, k, true)}` : "—")),
        a ? h("div", { class: "row" }, h("span", null, "Anomaly"), h("span", null, `${a.severity} · ${a.detector}`)) : null);
      tip.hidden = false;
      const r = tip.getBoundingClientRect();
      tip.style.left = Math.min(window.innerWidth - r.width - 8, e.clientX + 14) + "px";
      tip.style.top = Math.max(8, e.clientY - r.height - 10) + "px";
    });
    wrap.addEventListener("pointerleave", () => { tip.hidden = true; cross.setAttribute("visibility", "hidden"); });
    if (opts.zoom) {
      wrap.addEventListener("pointerdown", (e) => { dragFrom = toX(e); wrap.setPointerCapture(e.pointerId); });
      wrap.addEventListener("pointerup", (e) => {
        if (dragFrom == null) return;
        const a = x.inv(Math.min(dragFrom, toX(e))), b = x.inv(Math.max(dragFrom, toX(e)));
        dragFrom = null;
        sel.setAttribute("visibility", "hidden");
        if (b - a >= 3 * state.bucketMs) { state.zoom = [a, b]; tip.hidden = true; schedule(); }
      });
      wrap.addEventListener("dblclick", () => { state.zoom = null; schedule(); });
    }
    return wrap;
  }

  // ------------------------------------------------------------ drawer
  async function openIncident(id) {
    state.drawer = id;
    drawerKey = "";
    $("#scrim").hidden = false;
    $("#drawer").hidden = false;
    document.body.classList.add("drawer-open");
    renderDrawer();
    $("#drawer").focus();
    try {
      state.incidents.set(id, await api(`/api/incidents/${encodeURIComponent(id)}`));
      if (state.drawer === id) renderDrawer();
    } catch (e) { showError(e); }
  }
  function closeDrawer() {
    state.drawer = null;
    $("#scrim").hidden = true;
    $("#drawer").hidden = true;
    document.body.classList.remove("drawer-open");
  }

  let drawerKey = "";
  function renderDrawer() {
    const i = state.incidents.get(state.drawer);
    if (!i) return;
    const rc = i.root_cause;
    $("#dr-id").textContent = `${i.id} · ${i.state}${i.acked_by ? " by " + i.acked_by : ""}`;
    $("#dr-title").textContent = rc && rc.summary ? rc.summary.split(". ")[0] + "." : i.metrics.join(", ");
    $("#dr-ack").disabled = i.state !== "open";
    $("#dr-resolve").disabled = i.state === "resolved";
    // Rebuild only when the incident changed, so live points don't reset
    // the scroll position; the chart is refreshed either way.
    const key = JSON.stringify([i.id, i.state, i.end, i.severity, i.timeline.length, rc && rc.ts, state.detector]);
    if (key === drawerKey) {
      const slot = $("#dr-chart");
      if (slot) slot.replaceChildren(incidentChart(i));
      return;
    }
    drawerKey = key;
    const k = state.byName.get(rc ? rc.metric : i.metrics[0]);
    const body = [h("dl", { class: "facts" },
      fact("Severity", badge(i.severity)), fact("Started", tLong(ms(i.start))),
      fact("Duration", dur(ms(i.end) - ms(i.start) + state.bucketMs)), fact("Impact", rc ? signed(rc.delta, k) : "—"))];
    if (rc) {
      body.push(h("section", null, h("h3", null, "Root cause"), h("p", { class: "summary" }, rc.summary),
        rc.top_path && rc.top_path.length ? h("div", { class: "drill", style: "margin-top:8px" },
          h("span", { class: "stat" }, rc.metric), rc.top_path.map((d) => [h("span", { class: "arrow" }, "→"), h("span", { class: "step" }, d.name + "=" + d.value)])) : null));
      const wf = waterfall(rc, k);
      if (wf) body.push(h("section", null, h("h3", null, "Contribution to the change"), wf,
        h("p", { class: "ep-note" }, "How much each segment moved the total from expected to actual.")));
      body.push(h("section", null, h("h3", null, "Correlated metrics"),
        rc.correlations && rc.correlations.length ? correlations(rc) : h("p", { class: "sub" }, "No related metric moved with it.")));
      if (rc.dimensions && rc.dimensions.length) body.push(h("section", null, h("h3", null, "Breakdown by dimension"), breakdown(rc, k)));
    }
    body.push(h("section", null, h("h3", null, "Around the incident"), h("div", { id: "dr-chart" }, incidentChart(i))));
    body.push(h("section", null, h("h3", null, "Timeline"), h("ol", { class: "timeline" },
      i.timeline.slice().reverse().slice(0, 60).map((t) => h("li", { class: t.kind }, h("time", { datetime: t.ts }, tLong(ms(t.ts))), t.message)))));
    $("#dr-body").replaceChildren(...body);
  }
  const fact = (dt, dd) => h("div", { class: "fact" }, h("dt", null, dt), h("dd", null, dd));

  function incidentChart(i) {
    const metric = i.root_cause ? i.root_cause.metric : i.metrics[0];
    const k = state.byName.get(metric) || { name: metric };
    const pts = state.series.get(metric) || [];
    const pad = 30 * state.bucketMs;
    return chart(pts, k, { height: 180, window: [ms(i.start) - pad, ms(i.end) + pad] });
  }

  // waterfall: the expected total, one bar per leading segment's change in
  // the headline dimension (drilling into the top segment when the path is
  // deeper), the remainder, then the actual total.
  function waterfall(rc, k) {
    if (!rc.dimensions || !rc.dimensions.length || !valid(rc.expected) || !valid(rc.actual)) return null;
    const dim = (rc.top_path.length && rc.dimensions.find((d) => d.dimension === rc.top_path[0].name)) || rc.dimensions[0];
    let segs = dim.segments.slice(0, 5);
    if (rc.top_path.length > 1 && segs.length && segs[0].children && segs[0].children.length) {
      segs = segs[0].children.slice(0, 3).concat(segs.slice(1, 4));
    }
    const rows = [{ label: "Expected", kind: "total", from: 0, to: rc.expected }];
    let run = rc.expected, shown = 0;
    for (const x of segs) {
      if (!valid(x.delta)) continue;
      rows.push({ label: label(x.path), kind: x.delta < 0 ? "neg" : "pos", from: run, to: run + x.delta, delta: x.delta, share: x.contribution });
      run += x.delta;
      shown += x.delta;
    }
    const rest = rc.delta - shown;
    if (Math.abs(rest) > Math.abs(rc.delta) * 0.005) rows.push({ label: "everything else", kind: "rest", from: run, to: run + rest, delta: rest });
    rows.push({ label: "Actual", kind: "actual", from: 0, to: rc.actual });
    const W = 560, RH = 26, L = 200, R = 116;
    const H = rows.length * RH + 6;
    const lo = Math.min(0, ...rows.map((r) => Math.min(r.from, r.to))), hi = Math.max(...rows.map((r) => Math.max(r.from, r.to)));
    const x = (v) => L + ((v - lo) / Math.max(1e-9, hi - lo)) * (W - L - R);
    const svg = s("svg", { class: "wf", viewBox: `0 0 ${W} ${H}`, role: "img", "aria-label": "Contribution waterfall" });
    rows.forEach((r, idx) => {
      const y = 3 + idx * RH;
      const a = x(Math.min(r.from, r.to)), b = x(Math.max(r.from, r.to));
      svg.append(s("text", { x: L - 8, y: y + RH / 2 + 4, "text-anchor": "end" }, r.label.length > 30 ? r.label.slice(0, 29) + "…" : r.label),
        s("rect", { class: r.kind, x: a, y: y + 4, width: Math.max(2, b - a), height: RH - 8, rx: 3 }),
        s("text", { class: "v", x: W - R + 8, y: y + RH / 2 + 4 }, r.delta != null ? signed(r.delta, k) + (valid(r.share) ? ` · ${Math.round(r.share * 100)}%` : "") : fmt(r.to, k, true)));
      if (idx < rows.length - 1) svg.append(s("line", { class: "conn", x1: x(r.to), x2: x(r.to), y1: y + RH - 4, y2: y + RH + 4 }));
    });
    return svg;
  }

  function correlations(rc) {
    return h("ul", { class: "corr" }, rc.correlations.map((c) => {
      const w = Math.min(1, Math.abs(c.r)) * 50;
      return h("li", null, h("div", null, h("div", { class: "name" }, c.metric), h("div", { class: "txt" }, c.text)),
        h("div", { class: "rbar", title: "r = " + c.r.toFixed(2) }, h("span", { class: c.r < 0 ? "neg" : "pos", style: c.r < 0 ? `right:50%;width:${w}%` : `left:50%;width:${w}%` })));
    }));
  }

  function breakdown(rc, k) {
    return h("div", null, rc.dimensions.slice(0, 3).map((d) => h("table", { class: "mini-table", style: "margin-bottom:12px" },
      h("thead", null, h("tr", null, h("th", null, `${d.dimension} · surprise ${d.surprise.toFixed(2)}`), h("th", { class: "num" }, "Actual"),
        h("th", { class: "num" }, "Expected"), h("th", { class: "num" }, "Change"), h("th", { class: "num" }, "Share"))),
      h("tbody", null, d.segments.slice(0, 6).map((x, i) => h("tr", { class: i === 0 && rc.top_path.length && rc.top_path[0].name === d.dimension ? "hot" : "" },
        h("td", null, label(x.path)), h("td", { class: "num" }, fmt(x.actual, k, true)), h("td", { class: "num" }, fmt(x.expected, k, true)),
        h("td", { class: "num " + (x.delta < 0 ? "neg" : "pos") }, signed(x.delta, k)), h("td", { class: "num" }, Math.round(x.contribution * 100) + "%")))))));
  }

  async function act(kind) {
    const id = state.drawer;
    if (!id) return;
    try {
      const inc = await api(`/api/incidents/${encodeURIComponent(id)}/${kind}`, { method: "POST", body: JSON.stringify({ by: state.who || "dashboard" }) });
      state.incidents.set(id, inc);
      toast(`${id} ${kind === "ack" ? "acknowledged" : "resolved"}`, "", "ok");
      schedule();
    } catch (e) { showError(e); }
  }

  // ------------------------------------------------------------ settings
  const ABOUT = {
    ewma: "Exponentially weighted mean and variance: reacts fast, short memory.",
    robust_z: "Median and MAD over a sliding window: outliers don't move its baseline.",
    seasonal: "Trend plus daily and weekly profiles: expects the shape of a normal day.",
    cusum: "Cumulative deviations from the seasonal profile: catches small sustained shifts.",
  };
  function renderSettings() {
    if (document.activeElement !== $("#api-key")) $("#api-key").value = state.token;
    if (document.activeElement !== $("#who")) $("#who").value = state.who;
    const t = local.get("kp-theme", "system");
    for (const b of $$("#theme-choice button")) b.setAttribute("aria-checked", String(b.dataset.theme === t));
    $("#detector-info").replaceChildren(...state.detectors.map((d) => h("li", null, h("b", null, d), h("span", null, ABOUT[d] || ""))));
  }
  function setupDetectorSelect() {
    if (state.detector !== "ensemble" && !state.detectors.includes(state.detector)) state.detector = "ensemble";
    const sel = $("#detector");
    sel.replaceChildren(h("option", { value: "ensemble" }, "Ensemble"), ...state.detectors.map((d) => h("option", { value: d }, d)));
    sel.value = state.detector;
  }

  // ------------------------------------------------------------ bits
  const badge = (kind, text) => h("span", { class: "badge " + kind }, text || kind);
  const empty = (title, text) => h("div", { class: "empty" }, h("b", null, title), h("span", null, text));
  function toast(title, text, kind, onclick) {
    const el = h("div", { class: "toast " + (kind || ""), role: "status" },
      h("span", null),
      h("div", { style: onclick ? "cursor:pointer" : null, onclick: onclick ? () => { onclick(); el.remove(); } : null }, h("b", null, title), text ? h("p", null, text) : null),
      h("button", { "aria-label": "Dismiss", onclick: () => el.remove() }, "×"));
    const box = $("#toasts");
    box.append(el);
    setTimeout(() => el.remove(), 8000);
    while (box.childElementCount > 4) box.firstElementChild.remove();
  }
  function showError(e) {
    if (e && e.status === 401) { toast("Authentication required", "Set the bearer token in Settings.", "error", () => go("settings")); return; }
    toast("Request failed", (e && e.message) || String(e), "error");
  }

  // ------------------------------------------------------------ routing
  const go = (view, kpi) => { location.hash = "#/" + view + (kpi ? "/" + encodeURIComponent(kpi) : ""); };
  function route() {
    const [, view = "overview", kpi] = location.hash.split("/");
    state.view = ["overview", "incidents", "kpis", "settings"].includes(view) ? view : "overview";
    if (kpi) { const name = decodeURIComponent(kpi); if (state.kpi !== name) state.zoom = null; state.kpi = name; }
    for (const v of $$(".view")) v.hidden = v.dataset.view !== state.view;
    schedule();
  }

  // ------------------------------------------------------------ palette
  let palItems = [], palSel = 0;
  function openPalette() {
    $("#palette").hidden = false;
    $("#pal-input").value = "";
    palSel = 0;
    renderPalette();
    $("#pal-input").focus();
  }
  const closePalette = () => { $("#palette").hidden = true; };
  function renderPalette() {
    const q = $("#pal-input").value.trim().toLowerCase();
    const items = [
      ...state.kpis.map((k) => ({ text: k.name, kind: "KPI", run: () => go("kpis", k.name) })),
      ...[...state.incidents.values()].map((i) => ({ text: `${i.id} ${i.metrics.join(", ")} ${i.root_cause ? label(i.root_cause.top_path) : ""}`, kind: i.state, run: () => openIncident(i.id) })),
      { text: "Toggle theme", kind: "command", run: toggleTheme },
      { text: state.paused ? "Resume live updates" : "Pause live updates", kind: "command", run: togglePause },
      ...["overview", "incidents", "kpis", "settings"].map((v) => ({ text: "Go to " + v, kind: "page", run: () => go(v) })),
    ];
    palItems = items.filter((x) => !q || x.text.toLowerCase().includes(q)).slice(0, 30);
    palSel = Math.min(palSel, Math.max(0, palItems.length - 1));
    $("#pal-list").replaceChildren(...palItems.map((x, i) => h("li", { role: "option", "aria-selected": String(i === palSel), onclick: () => { closePalette(); x.run(); } },
      h("span", null, x.text), h("span", { class: "kind" }, x.kind))));
  }

  // ------------------------------------------------------------ controls
  function toggleTheme() {
    const t = document.documentElement.dataset.theme === "dark" ? "light" : "dark";
    document.documentElement.dataset.theme = t;
    local.set("kp-theme", t);
    schedule();
  }
  function togglePause() {
    state.paused = !state.paused;
    $("#pause").setAttribute("aria-pressed", String(state.paused));
    setConn(state.paused ? "paused" : state.connected ? "live" : "down");
    if (!state.paused) for (const [ev, data] of state.pending.splice(0)) apply(ev, data);
    schedule();
  }

  function bind() {
    window.addEventListener("hashchange", route);
    window.addEventListener("resize", schedule);
    $("#range").addEventListener("click", (e) => {
      const b = e.target.closest("button");
      if (!b) return;
      state.range = Number(b.dataset.range);
      state.zoom = null;
      local.set("kp-range", String(state.range));
      schedule();
    });
    $("#detector").addEventListener("change", async (e) => {
      state.detector = e.target.value;
      local.set("kp-detector", state.detector);
      try { await Promise.all(state.kpis.map((k) => loadSeries(k.name))); } catch (err) { showError(err); }
      drawerKey = "";
      schedule();
    });
    $("#pause").addEventListener("click", togglePause);
    $("#theme").addEventListener("click", toggleTheme);
    $("#open-palette").addEventListener("click", openPalette);
    $("#palette").addEventListener("click", (e) => { if (e.target.id === "palette") closePalette(); });
    $("#pal-input").addEventListener("input", () => { palSel = 0; renderPalette(); });
    $("#pal-input").addEventListener("keydown", (e) => {
      if (e.key === "ArrowDown") { palSel = Math.min(palItems.length - 1, palSel + 1); renderPalette(); e.preventDefault(); }
      else if (e.key === "ArrowUp") { palSel = Math.max(0, palSel - 1); renderPalette(); e.preventDefault(); }
      else if (e.key === "Enter" && palItems[palSel]) { const x = palItems[palSel]; closePalette(); x.run(); }
      else if (e.key === "Escape") closePalette();
    });
    $("#scrim").addEventListener("click", closeDrawer);
    $("#dr-close").addEventListener("click", closeDrawer);
    $("#dr-ack").addEventListener("click", () => act("ack"));
    $("#dr-resolve").addEventListener("click", () => act("resolve"));
    for (const id of ["#inc-q", "#inc-status", "#inc-sev"]) $(id).addEventListener("input", schedule);
    $("#inc-table thead").addEventListener("click", (e) => {
      const th = e.target.closest("th");
      if (!th) return;
      state.sort = { key: th.dataset.sort, dir: state.sort.key === th.dataset.sort ? -state.sort.dir : -1 };
      schedule();
    });
    $("#key-form").addEventListener("submit", async (e) => {
      e.preventDefault();
      state.token = $("#api-key").value.trim();
      state.who = $("#who").value.trim();
      local.set("kp-token", state.token);
      local.set("kp-who", state.who);
      toast("Saved", "", "ok");
      await reload();
      connect();
    });
    $("#theme-choice").addEventListener("click", (e) => {
      const b = e.target.closest("button");
      if (!b) return;
      const t = b.dataset.theme;
      local.set("kp-theme", t === "system" ? null : t);
      document.documentElement.dataset.theme = t === "system" ? (matchMedia("(prefers-color-scheme: dark)").matches ? "dark" : "light") : t;
      schedule();
    });
    document.addEventListener("keydown", (e) => {
      if ((e.ctrlKey || e.metaKey) && e.key.toLowerCase() === "k") { e.preventDefault(); openPalette(); return; }
      if (e.key === "Escape") {
        if (!$("#palette").hidden) closePalette();
        else if (state.drawer) closeDrawer();
        else if (state.zoom) { state.zoom = null; schedule(); }
        return;
      }
      if (/^(INPUT|TEXTAREA|SELECT)$/.test(document.activeElement.tagName) || e.ctrlKey || e.metaKey || e.altKey) return;
      if (e.key === "t") toggleTheme();
      else if (e.key === "p") togglePause();
    });
  }

  // ------------------------------------------------------------ start
  async function start() {
    bind();
    route();
    $("#cards").replaceChildren(...Array.from({ length: 5 }, () => h("div", { class: "card skeleton-card" }, h("div", { class: "skeleton" }), h("div", { class: "skeleton" }), h("div", { class: "skeleton" }))));
    try {
      await loadAll();
    } catch (e) {
      showError(e);
      $("#cards").replaceChildren(empty("Could not load data", (e && e.message) || ""));
    }
    schedule();
    connect();
  }
  start();
})();
