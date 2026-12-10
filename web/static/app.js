// KPI Pulse dashboard. Vanilla JS, no build step, no dependencies.
//
// Data flow: one initial load over the JSON API, then a Server-Sent Events
// stream applies "bucket" and "incident" messages to an in-memory model.
// All drawing is coalesced into one requestAnimationFrame per change.
"use strict";

(() => {
  // ------------------------------------------------------------ utilities
  const $ = (sel, root = document) => root.querySelector(sel);
  const $$ = (sel, root = document) => Array.from(root.querySelectorAll(sel));
  const SVGNS = "http://www.w3.org/2000/svg";
  const SEV_RANK = { minor: 1, major: 2, critical: 3 };
  const MAX_POINTS = 1440;

  function h(tag, attrs, ...children) {
    const el = document.createElement(tag);
    for (const [k, v] of Object.entries(attrs || {})) {
      if (v == null || v === false) continue;
      if (k === "class") el.className = v;
      else if (k.startsWith("on")) el.addEventListener(k.slice(2), v);
      else if (k === "html") el.innerHTML = v; // only for trusted, static markup
      else el.setAttribute(k, v === true ? "" : v);
    }
    for (const c of children.flat()) if (c != null && c !== false) el.append(c.nodeType ? c : String(c));
    return el;
  }
  function s(tag, attrs) {
    const el = document.createElementNS(SVGNS, tag);
    for (const [k, v] of Object.entries(attrs || {})) if (v != null) el.setAttribute(k, v);
    return el;
  }
  const store = {
    get(k, d) { try { const v = localStorage.getItem(k); return v == null ? d : v; } catch { return d; } },
    set(k, v) { try { v == null ? localStorage.removeItem(k) : localStorage.setItem(k, v); } catch { /* private mode */ } },
  };
  const valid = (v) => typeof v === "number" && Number.isFinite(v);
  const ms = (t) => (typeof t === "number" ? t : Date.parse(t));

  // Formatting -----------------------------------------------------------
  const nf0 = new Intl.NumberFormat(undefined, { maximumFractionDigits: 0 });
  const nf1 = new Intl.NumberFormat(undefined, { maximumFractionDigits: 1 });
  const nf2 = new Intl.NumberFormat(undefined, { minimumFractionDigits: 2, maximumFractionDigits: 2 });
  const nfc = new Intl.NumberFormat(undefined, { notation: "compact", maximumFractionDigits: 1 });
  const cur = new Intl.NumberFormat(undefined, { style: "currency", currency: "USD", maximumFractionDigits: 0 });
  const cur2 = new Intl.NumberFormat(undefined, { style: "currency", currency: "USD", maximumFractionDigits: 2 });
  function fmt(v, kpi, compact) {
    if (!valid(v)) return "—";
    const f = kpi && kpi.format;
    if (f === "percent") return (Math.abs(v) < 10 ? nf2.format(v) : nf1.format(v)) + "%"; // server values are already ×100
    if (f === "currency") return Math.abs(v) >= 1000 ? (compact ? "$" + nfc.format(v) : cur.format(v)) : cur2.format(v);
    const unit = kpi && kpi.unit ? " " + kpi.unit : "";
    if (Math.abs(v) >= 10000) return (compact ? nfc.format(v) : nf0.format(v)) + unit;
    return (Math.abs(v) >= 100 ? nf0.format(v) : nf1.format(v)) + unit;
  }
  const pct = (v) => (valid(v) ? (v > 0 ? "+" : "") + nf1.format(v * 100) + "%" : "—");
  const timeFmt = new Intl.DateTimeFormat(undefined, { hour: "2-digit", minute: "2-digit" });
  const dateTimeFmt = new Intl.DateTimeFormat(undefined, { month: "short", day: "numeric", hour: "2-digit", minute: "2-digit" });
  const tShort = (t) => timeFmt.format(new Date(t));
  const tLong = (t) => dateTimeFmt.format(new Date(t));
  function dur(a, b) {
    const m = Math.max(1, Math.round((ms(b) - ms(a)) / 60000));
    return m < 60 ? m + " min" : Math.floor(m / 60) + " h " + (m % 60) + " min";
  }
  const titleCase = (s) => s.replace(/_/g, " ").replace(/\b\w/g, (c) => c.toUpperCase());
  const label = (kpi) => titleCase(kpi.name || kpi);

  // ------------------------------------------------------------ state
  const state = {
    kpis: [], // [{name, format, unit, ..., points: [{t(ms), v, e, lo, hi, a}]}]
    byName: new Map(),
    incidents: new Map(), // id -> incident
    anomalies: [], // newest first
    range: Number(store.get("kp-range", "180")),
    paused: false,
    pending: [], // stream messages held while paused
    route: "overview",
    kpiSel: null,
    zoom: new Map(), // kpi -> [t0, t1]
    sort: { key: "start", dir: -1 },
    drawer: null, // incident id
    lastId: null,
    conn: "connecting",
    loaded: false,
    error: null,
    seenAnoms: new Set(),
  };

  // ------------------------------------------------------------ API
  function headers(extra) {
    const hd = Object.assign({ Accept: "application/json" }, extra);
    const key = store.get("kp-key", "");
    if (key) hd["X-API-Key"] = key;
    return hd;
  }
  async function api(path, opts = {}) {
    const res = await fetch(path, Object.assign({}, opts, { headers: headers(opts.headers) }));
    let body = null;
    try { body = await res.json(); } catch { /* empty */ }
    if (!res.ok) {
      const err = new Error((body && body.error) || res.status + " " + res.statusText);
      err.status = res.status;
      throw err;
    }
    return body;
  }
  const post = (path, data) => api(path, { method: "POST", body: JSON.stringify(data || {}), headers: { "Content-Type": "application/json" } });

  function normPoint(p) {
    return { t: ms(p.t), v: p.v, e: p.e, lo: p.lo, hi: p.hi, a: !!p.a };
  }

  async function loadAll() {
    state.error = null;
    try {
      const [kpis, incidents, anomalies, ver] = await Promise.all([
        api("/api/kpis?points=" + MAX_POINTS),
        api("/api/incidents"),
        api("/api/anomalies?limit=100"),
        api("/api/version").catch(() => ({ version: "dev" })),
      ]);
      state.kpis = kpis.map((k) => Object.assign({}, k, { points: (k.points || []).map(normPoint) }));
      state.byName = new Map(state.kpis.map((k) => [k.name, k]));
      state.incidents = new Map(incidents.map((i) => [i.id, i]));
      state.anomalies = anomalies;
      anomalies.forEach((a) => state.seenAnoms.add(a.id));
      if (!state.kpiSel || !state.byName.has(state.kpiSel)) state.kpiSel = state.kpis[0] && state.kpis[0].name;
      $("#version").textContent = "v" + String(ver.version).replace(/^v/, "");
      state.loaded = true;
    } catch (e) {
      state.error = e;
      if (e.status === 401) toast("API key required", "Add your API key in Settings.", "error");
    }
    schedule();
  }

  // ------------------------------------------------------------ live stream
  // EventSource's built-in retry has a fixed delay and cannot change the
  // URL; we reconnect ourselves with capped exponential backoff + jitter
  // and pass the last seen ID so the server replays what we missed.
  let es = null, retry = 0, retryTimer = null;
  function connect() {
    clearTimeout(retryTimer);
    if (es) es.close();
    const q = new URLSearchParams();
    const key = store.get("kp-key", "");
    if (key) q.set("api_key", key);
    if (state.lastId != null) q.set("last_event_id", state.lastId);
    es = new EventSource("/api/stream" + (q.toString() ? "?" + q : ""));
    setConn("connecting");
    es.addEventListener("open", () => { retry = 0; setConn(state.paused ? "paused" : "live"); });
    es.addEventListener("hello", (ev) => { state.lastId = Number(ev.lastEventId || 0); });
    es.addEventListener("reset", () => { state.lastId = null; loadAll(); });
    es.addEventListener("heartbeat", () => { if (state.conn !== "paused") setConn("live"); });
    for (const kind of ["bucket", "incident"]) {
      es.addEventListener(kind, (ev) => {
        if (ev.lastEventId) state.lastId = Number(ev.lastEventId);
        let data;
        try { data = JSON.parse(ev.data); } catch { return; }
        if (state.paused) { state.pending.push([kind, data]); if (state.pending.length > 2000) state.pending.shift(); return; }
        apply(kind, data);
      });
    }
    es.addEventListener("error", () => {
      es.close();
      setConn("down");
      const delay = Math.min(30000, 1000 * 2 ** retry) * (0.5 + Math.random() / 2);
      retry++;
      retryTimer = setTimeout(connect, delay);
      $("#conn-text").textContent = "Reconnecting in " + Math.ceil(delay / 1000) + "s…";
    });
  }
  function setConn(c) {
    state.conn = c;
    const dot = $("#conn-dot");
    dot.className = "dot " + (c === "live" ? "live" : c === "paused" ? "paused" : c === "down" ? "down" : "");
    $("#conn-text").textContent = { live: "Live", paused: "Paused", down: "Disconnected", connecting: "Connecting…" }[c];
  }

  function apply(kind, data) {
    if (kind === "bucket") applyBucket(data);
    else upsertIncident(data, true);
    schedule();
  }
  function applyBucket(b) {
    const t = ms(b.start);
    for (const k of state.kpis) {
      const p = b.points && b.points[k.name];
      if (!p) continue;
      const np = normPoint(Object.assign({}, p, { t }));
      const last = k.points[k.points.length - 1];
      if (last && last.t === t) k.points[k.points.length - 1] = np;
      else if (!last || last.t < t) k.points.push(np);
      if (k.points.length > MAX_POINTS) k.points.splice(0, k.points.length - MAX_POINTS);
    }
    for (const a of b.anomalies || []) {
      if (state.seenAnoms.has(a.id)) continue;
      state.seenAnoms.add(a.id);
      a._new = true;
      state.anomalies.unshift(a);
    }
    if (state.anomalies.length > 200) state.anomalies.length = 200;
    for (const inc of b.incidents || []) upsertIncident(inc, true);
  }
  function upsertIncident(inc, notify) {
    const prev = state.incidents.get(inc.id);
    state.incidents.set(inc.id, inc);
    if (!notify) return;
    const active = inc.status === "open" || inc.status === "acknowledged";
    if (!prev && active) {
      toast("New " + inc.severity + " incident: " + label(inc.kpi), (inc.direction === "drop" ? "Drop" : "Spike") + " · " + (inc.top_cause || "cause pending"), inc.severity, () => openDrawer(inc.id));
    } else if (prev && SEV_RANK[inc.severity] > SEV_RANK[prev.severity] && active) {
      toast(inc.id + " escalated to " + inc.severity, label(inc.kpi) + " · " + (inc.top_cause || ""), inc.severity, () => openDrawer(inc.id));
    } else if (prev && prev.status !== "resolved" && inc.status === "resolved") {
      toast(inc.id + " resolved", label(inc.kpi) + " is back within its expected range.", "ok");
    }
  }

  // ------------------------------------------------------------ rendering
  let frame = 0;
  function schedule() {
    if (!frame) frame = requestAnimationFrame(() => { frame = 0; render(); });
  }
  function render() {
    renderChrome();
    if (state.route === "overview") renderOverview();
    if (state.route === "incidents") renderIncidents();
    if (state.route === "kpis") renderKpis();
    if (state.route === "settings") renderSettings();
    if (state.drawer) renderDrawer();
  }

  function latestT() {
    let t = 0;
    for (const k of state.kpis) { const p = k.points[k.points.length - 1]; if (p && p.t > t) t = p.t; }
    return t || Date.now();
  }
  function visible(k, zoomKey) {
    const z = zoomKey && state.zoom.get(zoomKey);
    const end = latestT();
    const t0 = z ? z[0] : end - (state.range - 1) * 60000;
    const t1 = z ? z[1] : end;
    return k.points.filter((p) => p.t >= t0 && p.t <= t1);
  }
  const activeIncidents = () => [...state.incidents.values()].filter((i) => i.status === "open" || i.status === "acknowledged");
  function health(k) {
    const act = activeIncidents().filter((i) => i.kpi === k.name);
    if (act.length) return act.reduce((a, b) => (SEV_RANK[b.severity] > SEV_RANK[a] ? b.severity : a), "minor");
    const last = k.points[k.points.length - 1];
    if (!last || !valid(last.e)) return "warming";
    return last.a ? "minor" : "healthy";
  }

  function renderChrome() {
    const n = activeIncidents().length;
    const pill = $("#nav-active");
    pill.hidden = n === 0;
    pill.textContent = n;
    pill.setAttribute("aria-label", n + " active incidents");
    $$(".sidenav a[data-route]").forEach((a) => { if (a.dataset.route === state.route) a.setAttribute("aria-current", "page"); else a.removeAttribute("aria-current"); });
    $$("#range button").forEach((b) => b.setAttribute("aria-checked", String(Number(b.dataset.range) === state.range)));
    const t = latestT();
    $("#last-bucket").textContent = state.loaded && state.kpis.some((k) => k.points.length) ? "Last bucket " + tShort(t) : "";
    document.title = (n ? "(" + n + ") " : "") + "KPI Pulse";
  }

  function stateBlock(kind, title, text, action) {
    const icon = kind === "error"
      ? '<svg viewBox="0 0 24 24" aria-hidden="true"><circle cx="12" cy="12" r="9"/><path d="M12 7v6m0 3v.5"/></svg>'
      : '<svg viewBox="0 0 24 24" aria-hidden="true"><circle cx="12" cy="12" r="9"/><path d="m8 12 3 3 5-6"/></svg>';
    return h("div", { class: "empty " + kind, role: kind === "error" ? "alert" : null },
      h("div", { html: icon }), h("b", null, title), h("span", null, text),
      action ? h("div", { style: "margin-top:12px" }, h("button", { class: "btn", onclick: action[1] }, action[0])) : null);
  }

  // Overview ---------------------------------------------------------------
  function renderOverview() {
    const cards = $("#cards");
    if (state.error && !state.loaded) {
      cards.replaceChildren(stateBlock("error", "Could not load KPIs", state.error.message, ["Retry", loadAll]));
      return;
    }
    if (!state.loaded) {
      cards.replaceChildren(...Array.from({ length: 6 }, () => h("div", { class: "card skeleton-card", "aria-hidden": "true" }, h("div", { class: "skeleton" }), h("div", { class: "skeleton" }), h("div", { class: "skeleton" }))));
      return;
    }
    cards.setAttribute("aria-busy", "false");
    if (!state.kpis.length) {
      cards.replaceChildren(stateBlock("", "No KPIs configured", "Add KPIs to the config file; it is reloaded automatically."));
    } else {
      cards.replaceChildren(...state.kpis.map(kpiCard));
    }

    const act = activeIncidents().sort((a, b) => SEV_RANK[b.severity] - SEV_RANK[a.severity] || ms(b.start) - ms(a.start));
    const banner = $("#active-banner");
    const crit = act.filter((i) => i.severity === "critical");
    banner.hidden = crit.length === 0;
    if (crit.length) {
      banner.replaceChildren(h("strong", null, crit.length + " critical"), h("span", null, crit.map((i) => label(i.kpi) + " (" + (i.top_cause || "?") + ")").join(" · ")),
        h("span", { class: "spacer" }), h("button", { class: "btn", onclick: () => openDrawer(crit[0].id) }, "Investigate"));
    }

    const list = $("#active-list");
    list.replaceChildren(act.length ? h("div", null, act.slice(0, 6).map(incRow)) : stateBlock("", "All clear", "No active incidents. Every KPI is within its expected range."));

    const feed = $("#feed");
    if (!state.anomalies.length) { feed.replaceChildren(h("li", { style: "display:block" }, stateBlock("", "No anomalies yet", "Anomalies appear here as buckets are analysed."))); return; }
    feed.replaceChildren(...state.anomalies.slice(0, 40).map((a) => {
      const k = state.byName.get(a.kpi);
      const li = h("li", { class: a._new ? "new" : null },
        h("time", { datetime: a.time }, tShort(a.time)),
        h("span", null, h("b", null, label(a.kpi)), " ", fmt(a.value, k, true), " vs ", fmt(a.expected, k, true),
          a.causes && a.causes[0] ? h("span", { class: "stat" }, " · " + a.causes[0].dimension + "=" + a.causes[0].contributors[0].value) : null),
        h("span", { class: "badge " + a.severity }, a.severity));
      a._new = false;
      return li;
    }));
  }

  function kpiCard(k) {
    const pts = visible(k);
    const last = k.points[k.points.length - 1] || {};
    const hl = health(k);
    const delta = valid(last.v) && valid(last.e) && last.e !== 0 ? (last.v - last.e) / Math.abs(last.e) : NaN;
    const outside = last.a;
    const card = h("button", {
      class: "card" + (hl === "major" || hl === "critical" ? " alert" : ""),
      onclick: () => { state.kpiSel = k.name; location.hash = "#/kpis/" + k.name; },
      "aria-label": label(k) + ": " + fmt(last.v, k) + ", " + hl,
    },
    h("div", { class: "card-top" }, h("span", { class: "card-name", title: k.description || k.expr }, label(k)), h("span", { class: "badge " + hl }, hl)),
    h("div", { class: "card-value" }, fmt(last.v, k)),
    h("div", { class: "card-delta" + (outside ? " bad" : "") }, "expected ", fmt(last.e, k, true), " ",
      h("span", { class: "num " + (delta > 0 ? "up" : delta < 0 ? "down" : "") }, "(" + pct(delta) + ")")));
    card.append(sparkline(pts));
    return card;
  }

  function sparkline(pts) {
    const W = 240, H = 44;
    const svg = s("svg", { class: "spark", viewBox: `0 0 ${W} ${H}`, preserveAspectRatio: "none", "aria-hidden": "true" });
    const vals = pts.flatMap((p) => [p.v, p.lo, p.hi]).filter(valid);
    if (pts.length < 2 || !vals.length) return svg;
    let lo = Math.min(...vals), hi = Math.max(...vals);
    if (hi === lo) { hi += 1; lo -= 1; }
    const x = (i) => (i / (pts.length - 1)) * W;
    const y = (v) => H - 3 - ((v - lo) / (hi - lo)) * (H - 6);
    svg.append(s("path", { class: "b", d: bandPath(pts, x, y, true) }), s("path", { class: "v", d: linePath(pts, x, y, "v", true) }));
    pts.forEach((p, i) => { if (p.a && valid(p.v)) svg.append(s("circle", { class: "a", cx: x(i), cy: y(p.v), r: 2.6 })); });
    return svg;
  }
  // linePath draws key of pts, breaking the line where values are missing.
  function linePath(pts, x, y, key, byIndex) {
    let d = "", pen = false;
    pts.forEach((p, i) => {
      const v = p[key];
      if (!valid(v)) { pen = false; return; }
      d += (pen ? "L" : "M") + (byIndex ? x(i) : x(p.t)).toFixed(1) + "," + y(v).toFixed(1);
      pen = true;
    });
    return d;
  }
  function bandPath(pts, x, y, byIndex) {
    let d = "", seg = [];
    const flush = () => {
      if (seg.length > 1) {
        d += "M" + seg.map(([xx, p]) => xx.toFixed(1) + "," + y(p.hi).toFixed(1)).join("L");
        d += "L" + seg.slice().reverse().map(([xx, p]) => xx.toFixed(1) + "," + y(p.lo).toFixed(1)).join("L") + "Z";
      }
      seg = [];
    };
    pts.forEach((p, i) => { if (valid(p.lo) && valid(p.hi)) seg.push([byIndex ? x(i) : x(p.t), p]); else flush(); });
    flush();
    return d;
  }

  function incRow(inc) {
    return h("button", { class: "inc-row", onclick: () => openDrawer(inc.id), "aria-label": `${inc.id}, ${inc.severity} ${label(inc.kpi)} ${inc.direction}, ${inc.top_cause || ""}` },
      h("span", { class: "badge " + inc.severity }, inc.severity),
      h("span", null, h("div", { class: "title" }, label(inc.kpi), " ", inc.direction === "drop" ? "drop" : "spike"),
        h("div", { class: "meta" }, (inc.cause_key || inc.top_cause || "cause pending") + " · " + dur(inc.start, inc.end) + " · " + inc.id)),
      h("span", { class: "badge " + inc.status }, inc.status));
  }

  // Incidents table ----------------------------------------------------------
  function incidentFilter() {
    const q = $("#inc-q").value.trim().toLowerCase();
    const st = $("#inc-status").value;
    const sev = SEV_RANK[$("#inc-sev").value] || 0;
    return [...state.incidents.values()].filter((i) => {
      if (st === "active" && !(i.status === "open" || i.status === "acknowledged")) return false;
      if (st && st !== "active" && i.status !== st) return false;
      if (SEV_RANK[i.severity] < sev) return false;
      if (q && !(i.id + " " + i.kpi + " " + i.top_cause + " " + (i.cause_key || "") + " " + i.status).toLowerCase().includes(q)) return false;
      return true;
    });
  }
  function sortValue(i, key) {
    switch (key) {
      case "severity": return SEV_RANK[i.severity] || 0;
      case "start": return ms(i.start);
      case "duration": return ms(i.end) - ms(i.start);
      case "impact": return valid(i.impact) ? Math.abs(i.impact) : -1;
      default: return String(i[key] || "");
    }
  }
  function renderIncidents() {
    const tbody = $("#inc-table tbody");
    const rows = incidentFilter();
    const { key, dir } = state.sort;
    rows.sort((a, b) => { const x = sortValue(a, key), y = sortValue(b, key); return (x < y ? -1 : x > y ? 1 : 0) * dir || ms(b.start) - ms(a.start); });
    $$("#inc-table th").forEach((th) => th.setAttribute("aria-sort", th.dataset.sort === key ? (dir > 0 ? "ascending" : "descending") : "none"));
    $("#inc-count").textContent = rows.length + " of " + state.incidents.size + " incidents";
    if (!state.loaded) {
      tbody.replaceChildren(...Array.from({ length: 4 }, () => h("tr", null, h("td", { colspan: 8 }, h("div", { class: "skeleton", style: "height:16px" })))));
      return;
    }
    if (!rows.length) {
      tbody.replaceChildren(h("tr", null, h("td", { colspan: 8 }, stateBlock("", state.incidents.size ? "No incidents match" : "No incidents yet", state.incidents.size ? "Try clearing the filters." : "Incidents open when a KPI stays anomalous for several buckets."))));
      return;
    }
    tbody.replaceChildren(...rows.map((i) => {
      const k = state.byName.get(i.kpi);
      const tr = h("tr", { tabindex: "0", onclick: () => openDrawer(i.id), onkeydown: (e) => { if (e.key === "Enter" || e.key === " ") { e.preventDefault(); openDrawer(i.id); } } },
        h("td", null, h("span", { class: "badge " + i.severity }, i.severity)),
        h("td", null, i.id),
        h("td", null, label(i.kpi), " ", h("span", { class: "stat" }, i.direction)),
        h("td", { class: "cause", title: i.cause_key || i.top_cause }, i.cause_key || i.top_cause || "—"),
        h("td", null, h("time", { datetime: i.start }, tLong(i.start))),
        h("td", null, dur(i.start, i.end)),
        h("td", { class: "num" }, impactText(i, k)),
        h("td", null, h("span", { class: "badge " + i.status }, i.status), i.label ? " " : null, i.label ? h("span", { class: "badge " + i.label }, i.label.replace("_", " ")) : null));
      return tr;
    }));
  }
  function impactText(i) {
    if (!valid(i.impact) || !i.impact_measure) return "—";
    const m = i.impact_measure || "";
    const v = m === "revenue" ? cur.format(i.impact) : nf0.format(i.impact) + (m ? " " + m : "");
    return i.impact > 0 ? "+" + v : v;
  }

  // KPI charts ---------------------------------------------------------------
  function renderKpis() {
    const chips = $("#kpi-chips");
    const detail = $("#kpi-detail");
    if (!state.loaded) { detail.replaceChildren(h("div", { class: "panel" }, h("div", { class: "skeleton", style: "height:300px" }))); return; }
    if (state.error && !state.kpis.length) { detail.replaceChildren(stateBlock("error", "Could not load KPIs", state.error.message, ["Retry", loadAll])); return; }
    chips.replaceChildren(...state.kpis.map((k) => {
      const hl = health(k);
      return h("button", { class: "chip", role: "tab", "aria-selected": String(k.name === state.kpiSel), onclick: () => { location.hash = "#/kpis/" + k.name; } },
        label(k), hl !== "healthy" && hl !== "warming" ? h("span", { class: "warn", "aria-label": hl }, "●") : null);
    }));
    const k = state.byName.get(state.kpiSel);
    if (!k) { detail.replaceChildren(stateBlock("", "Choose a KPI", "")); return; }
    const z = state.zoom.get(k.name);
    const head = h("div", { class: "chart-head" },
      h("h2", null, label(k)), h("span", { class: "expr" }, k.expr),
      k.owner ? h("span", { class: "stat" }, "owner " + k.owner) : null,
      z ? h("button", { class: "btn zoomed", onclick: () => { state.zoom.delete(k.name); schedule(); } }, "Reset zoom (" + tShort(z[0]) + "–" + tShort(z[1]) + ")") : null);
    let panel = detail.firstElementChild;
    if (!panel || panel.dataset.kpi !== k.name) {
      panel = h("section", { class: "panel chart-panel", "data-kpi": k.name });
      detail.replaceChildren(panel);
    }
    const chartEl = panel.querySelector(".chart") || h("div", { class: "chart", tabindex: "0" });
    panel.replaceChildren(head, chartEl, h("div", { class: "legend", "aria-hidden": "true" },
      h("span", null, h("i", { style: "background:var(--line)" }), "Actual"),
      h("span", null, h("i", { style: "background:var(--expected)" }), "Expected"),
      h("span", null, h("i", { style: "background:var(--band);height:10px" }), "Expected range"),
      h("span", null, h("i", { style: "background:var(--incident);height:10px" }), "Incident"),
      h("span", null, h("i", { style: "background:var(--critical);width:8px;height:8px;border-radius:50%" }), "Anomaly")));
    drawChart(chartEl, k, visible(k, k.name), k.name);
    // Recent anomalies for this KPI under the chart.
    const list = state.anomalies.filter((a) => a.kpi === k.name).slice(0, 8);
    panel.append(h("h2", { style: "margin-top:16px" }, "Recent anomalies"), list.length
      ? h("table", { class: "mini-table" }, h("thead", null, h("tr", null, h("th", null, "Time"), h("th", { class: "num" }, "Actual"), h("th", { class: "num" }, "Expected"), h("th", { class: "num" }, "Score"), h("th", null, "Cause"), h("th", null, "Severity"))),
        h("tbody", null, list.map((a) => h("tr", null, h("td", null, tLong(a.time)), h("td", { class: "num" }, fmt(a.value, k)), h("td", { class: "num" }, fmt(a.expected, k)),
          h("td", { class: "num" }, valid(a.score) ? nf1.format(a.score) : "—"),
          h("td", null, a.causes && a.causes[0] ? causePath(a.causes[0]).join(" → ") : "—"), h("td", null, h("span", { class: "badge " + a.severity }, a.severity))))))
      : h("p", { class: "sub" }, "None in memory."));
  }
  function causePath(c) {
    const out = [];
    for (let x = c; x; x = x.drill) out.push(x.dimension + "=" + x.contributors[0].value);
    return out;
  }

  // drawChart renders an interactive SVG chart into el. Geometry is kept on
  // the element so pointer handlers (bound once) can map pixels to time.
  function drawChart(el, k, pts, zoomKey) {
    const W = Math.max(320, el.clientWidth || 800), H = el.clientHeight || 300;
    const M = { l: 58, r: 12, t: 10, b: 24 };
    const svg = s("svg", { viewBox: `0 0 ${W} ${H}`, role: "img" });
    const vals = pts.flatMap((p) => [p.v, p.lo, p.hi]).filter(valid);
    const t0 = pts.length ? pts[0].t : Date.now() - 3600e3, t1 = pts.length ? pts[pts.length - 1].t : Date.now();
    let lo = vals.length ? Math.min(...vals) : 0, hi = vals.length ? Math.max(...vals) : 1;
    const pad = (hi - lo || Math.abs(hi) || 1) * 0.08;
    lo -= pad; hi += pad;
    if (k.format === "percent" || lo > 0 && lo < (hi - lo) * 0.5) lo = Math.max(lo, 0);
    const x = (t) => M.l + ((t - t0) / Math.max(1, t1 - t0)) * (W - M.l - M.r);
    const y = (v) => M.t + (1 - (v - lo) / (hi - lo || 1)) * (H - M.t - M.b);
    el._geo = { pts, x, y, t0, t1, M, W, H, k, zoomKey };

    const last = pts[pts.length - 1];
    svg.setAttribute("aria-label", `${label(k)} chart, ${pts.length} points from ${tShort(t0)} to ${tShort(t1)}. Latest ${fmt(last && last.v, k)}, expected ${fmt(last && last.e, k)}. ${pts.filter((p) => p.a).length} anomalous points.`);

    const grid = s("g", { class: "grid" }), axis = s("g", { class: "axis" });
    for (let i = 0; i <= 4; i++) {
      const v = lo + ((hi - lo) * i) / 4, yy = y(v);
      grid.append(s("line", { x1: M.l, x2: W - M.r, y1: yy, y2: yy }));
      const tx = s("text", { x: M.l - 8, y: yy + 4, "text-anchor": "end" }); tx.textContent = fmt(v, k, true); axis.append(tx);
    }
    const span = t1 - t0, step = [5, 10, 15, 30, 60, 120, 180, 360].map((m) => m * 60000).find((st) => span / st <= Math.max(3, Math.floor(W / 110))) || 720 * 60000;
    for (let t = Math.ceil(t0 / step) * step; t <= t1; t += step) {
      const tx = s("text", { x: x(t), y: H - 6, "text-anchor": "middle" }); tx.textContent = tShort(t); axis.append(tx);
    }
    svg.append(grid);
    // Incident shading for this KPI.
    for (const inc of state.incidents.values()) {
      if (inc.kpi !== k.name) continue;
      const a = Math.max(ms(inc.start), t0), b = Math.min(ms(inc.end) + 60000, t1);
      if (b <= a) continue;
      const r = s("rect", { class: "inc", x: x(a), y: M.t, width: Math.max(2, x(b) - x(a)), height: H - M.t - M.b });
      const title = s("title"); title.textContent = `${inc.id} ${inc.severity}: ${inc.top_cause || ""}`; r.append(title);
      svg.append(r, s("line", { class: "inc-edge", x1: x(a), x2: x(a), y1: M.t, y2: H - M.b }));
    }
    svg.append(s("path", { class: "band", d: bandPath(pts, x, y) }), s("path", { class: "expected", d: linePath(pts, x, y, "e") }),
      s("path", { class: "value", d: linePath(pts, x, y, "v") }), axis);
    for (const p of pts) {
      if (!p.a || !valid(p.v)) continue;
      const an = state.anomalies.find((a) => a.kpi === k.name && ms(a.time) === p.t);
      svg.append(s("circle", { class: "mark " + (an ? an.severity : "minor"), cx: x(p.t), cy: y(p.v), r: 4 }));
    }
    const overlay = s("g", { class: "overlay" });
    svg.append(overlay);
    el._overlay = overlay;
    el.replaceChildren(svg);
    if (!pts.length) el.append(h("div", { class: "empty", style: "position:absolute;inset:0" }, h("b", null, "No data in this range"), "Choose a longer range or wait for the next bucket."));
    if (!el._bound) bindChart(el);
    if (el._cursor != null) cursorAt(el, el._cursor);
  }

  function nearest(geo, t) {
    let best = null, bd = Infinity;
    for (const p of geo.pts) { const d = Math.abs(p.t - t); if (d < bd) { bd = d; best = p; } }
    return best;
  }
  function cursorAt(el, t) {
    const geo = el._geo, ov = el._overlay;
    if (!geo || !ov) return;
    ov.replaceChildren();
    const p = nearest(geo, t);
    if (!p) return hideTip();
    el._cursor = p.t;
    const xx = geo.x(p.t);
    ov.append(s("line", { class: "cross", x1: xx, x2: xx, y1: geo.M.t, y2: geo.H - geo.M.b }));
    if (valid(p.v)) ov.append(s("circle", { class: "cross-dot", cx: xx, cy: geo.y(p.v), r: 4.5 }));
    const tip = $("#tooltip"), r = el.getBoundingClientRect();
    const k = geo.k;
    const delta = valid(p.v) && valid(p.e) && p.e ? (p.v - p.e) / Math.abs(p.e) : NaN;
    tip.replaceChildren(h("div", { class: "t" }, tLong(p.t)),
      h("div", { class: "row" }, h("span", null, "Actual"), h("b", null, fmt(p.v, k))),
      h("div", { class: "row" }, h("span", null, "Expected"), h("span", null, fmt(p.e, k))),
      h("div", { class: "row" }, h("span", null, "Range"), h("span", null, fmt(p.lo, k, true) + " – " + fmt(p.hi, k, true))),
      h("div", { class: "row" }, h("span", null, "Δ"), h("span", { class: delta < 0 ? "neg" : "pos" }, pct(delta))),
      p.a ? h("div", { class: "row" }, h("span", { class: "neg" }, "Anomaly"), h("span", null, "")) : "");
    tip.hidden = false;
    const sx = r.left + (xx / geo.W) * r.width;
    const tw = tip.offsetWidth;
    tip.style.left = Math.min(window.innerWidth - tw - 8, sx + 14 > window.innerWidth - tw - 8 ? sx - tw - 14 : sx + 14) + "px";
    tip.style.top = r.top + 12 + "px";
  }
  function hideTip() { $("#tooltip").hidden = true; }

  function bindChart(el) {
    el._bound = true;
    const tAt = (clientX) => {
      const geo = el._geo, r = el.getBoundingClientRect();
      const px = ((clientX - r.left) / r.width) * geo.W;
      return geo.t0 + ((px - geo.M.l) / (geo.W - geo.M.l - geo.M.r)) * (geo.t1 - geo.t0);
    };
    let drag = null;
    el.addEventListener("pointerdown", (e) => {
      if (e.button !== 0 || !el._geo || !el._geo.pts.length) return;
      drag = { a: tAt(e.clientX) };
      el.setPointerCapture(e.pointerId);
    });
    el.addEventListener("pointermove", (e) => {
      if (!el._geo) return;
      const t = tAt(e.clientX);
      cursorAt(el, t);
      if (drag) {
        drag.b = t;
        const geo = el._geo, a = Math.max(geo.t0, Math.min(drag.a, t)), b = Math.min(geo.t1, Math.max(drag.a, t));
        el._overlay.append(s("rect", { class: "sel", x: geo.x(a), y: geo.M.t, width: Math.max(1, geo.x(b) - geo.x(a)), height: geo.H - geo.M.t - geo.M.b }));
      }
    });
    el.addEventListener("pointerup", () => {
      if (drag && drag.b != null) {
        const a = Math.min(drag.a, drag.b), b = Math.max(drag.a, drag.b);
        if (b - a >= 4 * 60000) { state.zoom.set(el._geo.zoomKey, [a, b]); schedule(); }
      }
      drag = null;
    });
    el.addEventListener("pointerleave", () => { if (!drag) { el._cursor = null; el._overlay && el._overlay.replaceChildren(); hideTip(); } });
    el.addEventListener("dblclick", () => { state.zoom.delete(el._geo.zoomKey); schedule(); });
    el.addEventListener("blur", () => { el._cursor = null; el._overlay && el._overlay.replaceChildren(); hideTip(); });
    el.addEventListener("keydown", (e) => {
      const geo = el._geo;
      if (!geo || !geo.pts.length) return;
      const i = el._cursor == null ? geo.pts.length - 1 : geo.pts.findIndex((p) => p.t === el._cursor);
      if (e.key === "ArrowLeft" || e.key === "ArrowRight") {
        e.preventDefault();
        const j = Math.max(0, Math.min(geo.pts.length - 1, i + (e.key === "ArrowLeft" ? -1 : 1) * (e.shiftKey ? 10 : 1)));
        cursorAt(el, geo.pts[j].t);
      } else if (e.key === "Escape" && state.zoom.has(geo.zoomKey)) {
        e.stopPropagation(); state.zoom.delete(geo.zoomKey); schedule();
      }
    });
  }

  // Settings -------------------------------------------------------------------
  let calLoaded = false;
  async function renderSettings() {
    $("#api-key").value = $("#api-key").value || store.get("kp-key", "");
    $("#who").value = $("#who").value || store.get("kp-who", "");
    const pref = store.get("kp-theme", "system");
    $$("#theme-choice button").forEach((b) => b.setAttribute("aria-checked", String(b.dataset.theme === pref)));
    if (calLoaded) return;
    calLoaded = true;
    const box = $("#calibration");
    try {
      const cal = await api("/api/calibration");
      box.replaceChildren(cal.length
        ? h("table", { class: "mini-table" }, h("thead", null, h("tr", null, h("th", null, "KPI"), h("th", { class: "num" }, "True +"), h("th", { class: "num" }, "False +"), h("th", { class: "num" }, "Multiplier"), h("th", { class: "num" }, "|z| threshold"))),
          h("tbody", null, cal.map((c) => h("tr", null, h("td", null, label(c.kpi)), h("td", { class: "num" }, c.true_positives), h("td", { class: "num" }, c.false_positives), h("td", { class: "num" }, c.multiplier.toFixed(2) + "×"), h("td", { class: "num" }, c.threshold.toFixed(2))))))
        : h("p", { class: "sub" }, "No feedback recorded yet. Label incidents from the incident drawer."));
    } catch (e) {
      box.replaceChildren(stateBlock("error", "Could not load calibration", e.message));
    }
  }

  // ------------------------------------------------------------ drawer
  let lastFocus = null;
  let breakdownCache = { key: "", data: null, err: null };
  function openDrawer(id) {
    if (!state.incidents.has(id)) return;
    lastFocus = document.activeElement;
    state.drawer = id;
    breakdownCache = { key: "", data: null, err: null };
    $("#drawer").hidden = false;
    $("#scrim").hidden = false;
    document.body.classList.add("drawer-open");
    renderDrawer();
    $("#drawer").focus();
    if (location.hash !== "#/incidents/" + id) history.replaceState(null, "", "#/incidents/" + id);
    api("/api/incidents/" + encodeURIComponent(id)).then((inc) => { state.incidents.set(inc.id, inc); schedule(); }).catch(() => {});
  }
  function closeDrawer() {
    if (!state.drawer) return;
    state.drawer = null;
    $("#drawer").hidden = true;
    $("#scrim").hidden = true;
    document.body.classList.remove("drawer-open");
    hideTip();
    if (location.hash.startsWith("#/incidents/")) history.replaceState(null, "", "#/incidents");
    if (lastFocus && lastFocus.focus) lastFocus.focus();
  }
  function renderDrawer() {
    const inc = state.incidents.get(state.drawer);
    if (!inc) return closeDrawer();
    const k = state.byName.get(inc.kpi) || { name: inc.kpi };
    $("#dr-id").textContent = inc.id + (inc.group_id && inc.group_id !== inc.id ? " · group " + inc.group_id : "");
    $("#dr-title").textContent = label(inc.kpi) + " " + (inc.direction === "drop" ? "drop" : "spike");
    const active = inc.status === "open" || inc.status === "acknowledged";
    $("#dr-ack").disabled = inc.status !== "open";
    $("#dr-ack").textContent = inc.status === "acknowledged" ? "Acknowledged by " + (inc.acked_by || "someone") : "Acknowledge";
    $("#dr-tp").disabled = inc.label === "true_positive";
    $("#dr-fp").disabled = inc.label === "false_positive";

    const body = $("#dr-body");
    const cause = inc.causes && inc.causes[0];
    const sections = [];
    sections.push(h("div", { style: "display:flex;gap:8px;flex-wrap:wrap" },
      h("span", { class: "badge " + inc.severity }, inc.severity), h("span", { class: "badge " + inc.status }, inc.status),
      inc.label ? h("span", { class: "badge " + inc.label }, inc.label.replace("_", " ")) : null));
    sections.push(h("dl", { class: "facts" },
      fact("Started", tLong(inc.start)), fact("Duration", dur(inc.start, inc.end) + (active ? " (ongoing)" : "")),
      fact("Peak |z|", valid(inc.peak_score) ? nf1.format(Math.abs(inc.peak_score)) : "—"), fact("Confidence", Math.round((inc.confidence || 0) * 100) + "%"),
      fact("Impact", impactText(inc, k)), fact("Buckets", inc.buckets), fact("Owner", k.owner || "—"), fact("KPI", k.expr || inc.kpi)));

    // Mini chart around the incident.
    const chartBox = h("div", { class: "chart small", tabindex: "0", "aria-label": "Chart around the incident" });
    sections.push(h("section", null, h("h3", null, "Around the incident"), chartBox));

    if (cause) {
      const path = causePath(cause);
      sections.push(h("section", null, h("h3", null, "Root cause path"),
        h("div", { class: "drill" }, path.flatMap((p, i) => [i ? h("span", { class: "arrow", "aria-hidden": "true" }, "→") : null, h("span", { class: "step" }, p)]))));
      const contrib = cause.contributors || [];
      sections.push(h("section", null, h("h3", null, "Explanatory power · " + cause.dimension),
        h("div", { class: "ep" }, contrib.map((c) => h("div", { class: "ep-row" },
          h("span", null, c.value),
          h("div", { class: "bar", role: "meter", "aria-valuemin": "0", "aria-valuemax": "100", "aria-valuenow": Math.round(c.explanatory_power * 100), "aria-label": c.value + " explains " + Math.round(c.explanatory_power * 100) + "%" },
            h("span", { style: "width:" + Math.max(2, Math.min(100, c.explanatory_power * 100)) + "%" })),
          h("span", { class: "val" }, Math.round(c.explanatory_power * 100) + "%")))),
        h("p", { class: "ep-note" }, "Share of the KPI's deviation removed if the segment had behaved as expected. Surprise (JS divergence): " + (cause.surprise || 0).toFixed(3) + "."),
        cause.drill ? h("div", { class: "ep", style: "margin-top:12px" }, h("p", { class: "ep-note" }, "Drill-down within " + path[0] + " by " + cause.drill.dimension + ":"),
          (cause.drill.contributors || []).map((c) => h("div", { class: "ep-row" }, h("span", null, c.value),
            h("div", { class: "bar" }, h("span", { style: "width:" + Math.max(2, Math.min(100, c.explanatory_power * 100)) + "%;background:var(--major)" })),
            h("span", { class: "val" }, Math.round(c.explanatory_power * 100) + "%")))) : null));
    }

    // Breakdown of the latest bucket by the cause dimension.
    const dim = cause ? cause.dimension : "";
    const bkey = inc.kpi + "|" + dim;
    const bbox = h("div", null, h("div", { class: "skeleton", style: "height:90px" }));
    sections.push(h("section", null, h("h3", null, "Latest bucket by " + (dim || "dimension")), bbox));
    if (breakdownCache.key !== bkey) {
      breakdownCache = { key: bkey, data: null, err: null };
      api("/api/breakdown/" + encodeURIComponent(inc.kpi) + (dim ? "?dim=" + encodeURIComponent(dim) : ""))
        .then((d) => { breakdownCache.data = d; }).catch((e) => { breakdownCache.err = e; }).finally(schedule);
    }
    if (breakdownCache.err) bbox.replaceChildren(h("p", { class: "sub" }, breakdownCache.err.message));
    else if (breakdownCache.data) {
      const hot = new Set((cause && cause.contributors || []).map((c) => c.value));
      bbox.replaceChildren(h("table", { class: "mini-table" },
        h("thead", null, h("tr", null, h("th", null, breakdownCache.data.dimension), h("th", { class: "num" }, "Actual"), h("th", { class: "num" }, "Expected"), h("th", { class: "num" }, "Δ"), h("th", { class: "num" }, "Share"))),
        h("tbody", null, breakdownCache.data.segments.slice(0, 10).map((sg) => h("tr", { class: hot.has(sg.value) ? "hot" : null },
          h("td", null, sg.value), h("td", { class: "num" }, fmt(sg.actual, k)), h("td", { class: "num" }, fmt(sg.expected, k)),
          h("td", { class: "num " + (sg.delta < 0 ? "neg" : "pos") }, pct(sg.delta)), h("td", { class: "num" }, nf1.format(sg.share * 100) + "%"))))));
    }

    sections.push(h("section", null, h("h3", null, "Timeline"),
      h("ol", { class: "timeline" }, (inc.timeline || []).map((e) => h("li", { class: e.kind }, h("time", { datetime: e.time }, tLong(e.time) + " · " + e.kind), e.message)))));
    sections.push(h("section", null, h("h3", null, "Notes"),
      (inc.notes || []).length ? h("ul", { class: "timeline" }, inc.notes.map((n) => h("li", { class: "note" }, h("time", { datetime: n.time }, tLong(n.time) + " · " + (n.author || "anonymous")), n.text))) : h("p", { class: "sub" }, "No notes yet."),
      h("form", { class: "note-form", style: "margin-top:12px", onsubmit: addNote },
        h("label", { class: "sr-only", for: "note-text" }, "Add a note"),
        h("textarea", { id: "note-text", rows: "2", placeholder: "Add a note for the timeline…", required: true }),
        h("div", null, h("button", { class: "btn", type: "submit" }, "Add note")))));

    // Preserve a half-typed note across live re-renders.
    const typed = $("#note-text") ? $("#note-text").value : "";
    const hadFocus = document.activeElement && document.activeElement.id === "note-text";
    body.replaceChildren(...sections);
    if (typed) $("#note-text").value = typed;
    if (hadFocus) $("#note-text").focus();

    if (k.points) {
      const pad = 45 * 60000, a = ms(inc.start) - pad, b = ms(inc.end) + pad;
      drawChart(chartBox, k, k.points.filter((p) => p.t >= a && p.t <= b), "drawer:" + inc.id);
    }
  }
  function fact(dt, dd) { return h("div", { class: "fact" }, h("dt", null, dt), h("dd", null, dd)); }

  async function incidentAction(path, body, okMsg) {
    const id = state.drawer;
    try {
      const inc = await post("/api/incidents/" + encodeURIComponent(id) + path, Object.assign({ by: store.get("kp-who", "") }, body));
      state.incidents.set(inc.id, inc);
      calLoaded = false;
      toast(okMsg, inc.id + " · " + label(inc.kpi), "ok");
      schedule();
      return true;
    } catch (e) {
      toast("Action failed", e.message, "error");
      return false;
    }
  }
  async function addNote(e) {
    e.preventDefault();
    const ta = $("#note-text");
    const text = ta.value.trim();
    if (!text) return;
    if (await incidentAction("/notes", { note: text }, "Note added")) ta.value = "";
  }

  // ------------------------------------------------------------ palette
  let palItems = [], palSel = 0;
  function openPalette() {
    $("#palette").hidden = false;
    const inp = $("#pal-input");
    inp.value = "";
    renderPalette();
    inp.focus();
  }
  function closePalette() { $("#palette").hidden = true; }
  function paletteEntries() {
    const out = [
      { label: "Go to Overview", kind: "page", run: () => (location.hash = "#/overview") },
      { label: "Go to Incidents", kind: "page", run: () => (location.hash = "#/incidents") },
      { label: "Go to KPIs", kind: "page", run: () => (location.hash = "#/kpis") },
      { label: "Go to Settings", kind: "page", run: () => (location.hash = "#/settings") },
      { label: state.paused ? "Resume live updates" : "Pause live updates", kind: "command", run: togglePause },
      { label: "Toggle dark / light theme", kind: "command", run: toggleTheme },
      { label: "Reload data", kind: "command", run: loadAll },
    ];
    for (const r of [60, 180, 360, 1440]) out.push({ label: "Range: last " + (r < 60 * 2 ? r / 60 + " hour" : r / 60 + " hours"), kind: "range", run: () => setRange(r) });
    for (const k of state.kpis) out.push({ label: label(k), sub: k.expr, kind: "kpi", run: () => (location.hash = "#/kpis/" + k.name) });
    for (const i of [...state.incidents.values()].sort((a, b) => ms(b.start) - ms(a.start)).slice(0, 50))
      out.push({ label: i.id + " · " + label(i.kpi) + " " + i.direction, sub: i.top_cause, kind: i.status, run: () => openDrawer(i.id) });
    return out;
  }
  function renderPalette() {
    const q = $("#pal-input").value.trim().toLowerCase();
    const words = q.split(/\s+/).filter(Boolean);
    palItems = paletteEntries().filter((e) => words.every((w) => (e.label + " " + (e.sub || "") + " " + e.kind).toLowerCase().includes(w))).slice(0, 30);
    palSel = Math.min(palSel, Math.max(0, palItems.length - 1));
    const list = $("#pal-list");
    list.replaceChildren(...(palItems.length ? palItems.map((e, i) => h("li", {
      role: "option", id: "pal-" + i, "aria-selected": String(i === palSel),
      onmousemove: () => { if (palSel !== i) { palSel = i; renderPalette(); } },
      onclick: () => runPalette(i),
    }, h("span", null, e.label), e.sub ? h("span", { class: "stat" }, e.sub) : null, h("span", { class: "kind" }, e.kind))) : [h("li", { role: "option", "aria-disabled": "true" }, "No matches")]));
    $("#pal-input").setAttribute("aria-activedescendant", palItems.length ? "pal-" + palSel : "");
    const cur = $("#pal-" + palSel);
    if (cur) cur.scrollIntoView({ block: "nearest" });
  }
  function runPalette(i) {
    const e = palItems[i];
    if (!e) return;
    closePalette();
    e.run();
  }

  // ------------------------------------------------------------ toasts
  function toast(title, text, kind, onClick) {
    const box = $("#toasts");
    const el = h("div", { class: "toast " + (kind || ""), role: kind === "error" || kind === "critical" ? "alert" : "status" },
      h("div", { style: onClick ? "cursor:pointer" : null, onclick: onClick ? () => { onClick(); el.remove(); } : null }, h("b", null, title), text ? h("p", null, text) : null),
      h("button", { "aria-label": "Dismiss notification", onclick: () => el.remove() }, "×"));
    box.append(el);
    const cap = matchMedia("(max-width: 860px)").matches ? 2 : 4;
    while (box.children.length > cap) box.firstElementChild.remove();
    setTimeout(() => el.remove(), kind === "critical" || kind === "error" ? 12000 : 6000);
  }

  // ------------------------------------------------------------ controls
  function setRange(r) {
    state.range = r;
    store.set("kp-range", String(r));
    state.zoom.clear();
    schedule();
  }
  function togglePause() {
    state.paused = !state.paused;
    $("#pause").setAttribute("aria-pressed", String(state.paused));
    $("#pause .sr-only").textContent = state.paused ? "Resume live updates" : "Pause live updates";
    if (!state.paused) {
      const held = state.pending.splice(0);
      held.forEach(([kind, data]) => (kind === "bucket" ? applyBucket(data) : upsertIncident(data, false)));
      if (held.length) toast("Resumed", held.length + " held updates applied.", "ok");
      setConn(state.conn === "down" ? "down" : "live");
    } else if (state.conn !== "down") setConn("paused");
    schedule();
  }
  function applyTheme(pref) {
    store.set("kp-theme", pref === "system" ? null : pref);
    const t = pref === "system" ? (matchMedia("(prefers-color-scheme: dark)").matches ? "dark" : "light") : pref;
    document.documentElement.dataset.theme = t;
    schedule();
  }
  function toggleTheme() { applyTheme(document.documentElement.dataset.theme === "dark" ? "light" : "dark"); }

  function route() {
    const parts = location.hash.replace(/^#\/?/, "").split("/");
    const r = ["overview", "incidents", "kpis", "settings"].includes(parts[0]) ? parts[0] : "overview";
    const changed = r !== state.route;
    state.route = r;
    $$(".view").forEach((v) => (v.hidden = v.dataset.view !== r));
    if (r === "kpis" && parts[1]) state.kpiSel = decodeURIComponent(parts[1]);
    if (r === "incidents" && parts[1]) {
      const id = decodeURIComponent(parts[1]);
      if (state.incidents.has(id)) { if (state.drawer !== id) openDrawer(id); }
      else state.pendingDrawer = id;
    } else if (state.drawer && !(r === "incidents" && parts[1])) closeDrawer();
    if (r === "settings") calLoaded = false;
    if (changed) { $("#main").focus({ preventScroll: true }); window.scrollTo(0, 0); }
    schedule();
  }

  function bind() {
    $$("#range button").forEach((b) => b.addEventListener("click", () => setRange(Number(b.dataset.range))));
    $("#range").addEventListener("keydown", (e) => {
      if (e.key !== "ArrowLeft" && e.key !== "ArrowRight") return;
      const rs = [60, 180, 360, 1440], i = rs.indexOf(state.range);
      setRange(rs[Math.max(0, Math.min(3, i + (e.key === "ArrowLeft" ? -1 : 1)))]);
      requestAnimationFrame(() => $(`#range button[data-range="${state.range}"]`).focus());
    });
    $("#pause").addEventListener("click", togglePause);
    $("#theme").addEventListener("click", toggleTheme);
    $$("#theme-choice button").forEach((b) => b.addEventListener("click", () => applyTheme(b.dataset.theme)));
    matchMedia("(prefers-color-scheme: dark)").addEventListener("change", () => { if (!store.get("kp-theme", null)) applyTheme("system"); });
    $("#open-palette").addEventListener("click", openPalette);
    $("#pal-input").addEventListener("input", () => { palSel = 0; renderPalette(); });
    $("#pal-input").addEventListener("keydown", (e) => {
      if (e.key === "ArrowDown") { e.preventDefault(); palSel = Math.min(palItems.length - 1, palSel + 1); renderPalette(); }
      else if (e.key === "ArrowUp") { e.preventDefault(); palSel = Math.max(0, palSel - 1); renderPalette(); }
      else if (e.key === "Enter") { e.preventDefault(); runPalette(palSel); }
      else if (e.key === "Escape") { e.preventDefault(); closePalette(); }
    });
    $("#palette").addEventListener("click", (e) => { if (e.target.id === "palette") closePalette(); });

    $("#dr-close").addEventListener("click", closeDrawer);
    $("#scrim").addEventListener("click", closeDrawer);
    $("#dr-ack").addEventListener("click", () => incidentAction("/ack", {}, "Incident acknowledged"));
    $("#dr-tp").addEventListener("click", () => incidentAction("/feedback", { label: "true_positive" }, "Marked as true positive"));
    $("#dr-fp").addEventListener("click", () => incidentAction("/feedback", { label: "false_positive" }, "Marked as false positive; threshold raised 10%"));
    $("#drawer").addEventListener("keydown", (e) => {
      if (e.key !== "Tab") return; // focus trap
      const f = $$("#drawer button:not([disabled]), #drawer textarea, #drawer [tabindex='0']").filter((x) => x.offsetParent);
      if (!f.length) return;
      if (e.shiftKey && document.activeElement === f[0]) { e.preventDefault(); f[f.length - 1].focus(); }
      else if (!e.shiftKey && document.activeElement === f[f.length - 1]) { e.preventDefault(); f[0].focus(); }
    });

    ["#inc-q", "#inc-status", "#inc-sev"].forEach((sel) => $(sel).addEventListener("input", schedule));
    $$("#inc-table th button").forEach((b) => b.addEventListener("click", () => {
      const key = b.parentElement.dataset.sort;
      state.sort = state.sort.key === key ? { key, dir: -state.sort.dir } : { key, dir: key === "id" || key === "kpi" || key === "top_cause" || key === "status" ? 1 : -1 };
      schedule();
    }));

    $("#key-form").addEventListener("submit", (e) => {
      e.preventDefault();
      store.set("kp-key", $("#api-key").value.trim() || null);
      store.set("kp-who", $("#who").value.trim() || null);
      toast("Settings saved", "Reconnecting with the new credentials.", "ok");
      calLoaded = false;
      loadAll().then(connect);
    });

    document.addEventListener("keydown", (e) => {
      const typing = /^(INPUT|TEXTAREA|SELECT)$/.test(e.target.tagName);
      if ((e.ctrlKey || e.metaKey) && e.key.toLowerCase() === "k") { e.preventDefault(); $("#palette").hidden ? openPalette() : closePalette(); return; }
      if (e.key === "Escape") {
        if (!$("#palette").hidden) closePalette();
        else if (state.drawer) closeDrawer();
        return;
      }
      if (typing || e.ctrlKey || e.metaKey || e.altKey) return;
      if (e.key === "/") { e.preventDefault(); openPalette(); }
      else if (e.key === "p" || e.key === "P") togglePause();
      else if (e.key === "t" || e.key === "T") toggleTheme();
      else if (e.key >= "1" && e.key <= "4") location.hash = "#/" + ["overview", "incidents", "kpis", "settings"][Number(e.key) - 1];
    });
    window.addEventListener("hashchange", route);
    let rz = 0;
    window.addEventListener("resize", () => { cancelAnimationFrame(rz); rz = requestAnimationFrame(schedule); });
    document.addEventListener("visibilitychange", () => { if (!document.hidden && state.conn === "down") connect(); });
  }

  // ------------------------------------------------------------ boot
  bind();
  route();
  loadAll().then(() => {
    if (state.pendingDrawer && state.incidents.has(state.pendingDrawer)) openDrawer(state.pendingDrawer);
    state.pendingDrawer = null;
    connect();
  });
})();
