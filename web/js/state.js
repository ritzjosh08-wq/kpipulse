// Shared client state, a tiny event bus, and the loaders that fill it.

import { api } from "./api.js";
import { goDuration, parseDuration, isNum } from "./format.js";

const listeners = new Map();

/** on subscribes to an event and returns the unsubscribe function. */
export function on(event, fn) {
  if (!listeners.has(event)) listeners.set(event, new Set());
  listeners.get(event).add(fn);
  return () => listeners.get(event).delete(fn);
}

/** emit calls every listener of event. */
export function emit(event, data) {
  for (const fn of listeners.get(event) || []) {
    try { fn(data); } catch (err) { console.error(`listener for ${event}`, err); }
  }
}

export function load(key, def) {
  try { const v = localStorage.getItem(key); return v === null ? def : JSON.parse(v); } catch { return def; }
}
export function save(key, v) {
  try { localStorage.setItem(key, JSON.stringify(v)); } catch { /* storage disabled */ }
}

export const RANGES = ["15m", "1h", "6h", "24h", "7d"];

export const state = {
  version: "",
  publicMode: false, // hosted demo: synthetic data, throttled triggers
  bucketMs: 60000,
  detectors: [],
  kpis: [],
  kpi: new Map(),
  kpisLoaded: false,
  kpisError: null,
  incidents: [],
  incident: new Map(),
  incidentsLoaded: false,
  incidentsError: null,
  range: load("kp.range", { key: "6h" }),
  live: true,
  conn: "connecting",
  latest: 0, // start of the newest closed bucket seen, ms
  selected: load("kp.metric", ""),
  band: load("kp.band", "ensemble"),
  demo: null,
};
if (state.range.key !== "custom" && !RANGES.includes(state.range.key)) state.range = { key: "6h" };

const LOWER_IS_BETTER = /error|fail|latency|_ms$|churn|bounce|cost|drop|refund|timeout/i;

/** better returns "up" or "down": the direction that is good for a metric. */
export function better(kpi) {
  if (kpi && (kpi.better === "up" || kpi.better === "down")) return kpi.better;
  return LOWER_IS_BETTER.test(kpi ? kpi.name : "") ? "down" : "up";
}

/** now is the reference clock: wall time, or the data clock when data runs ahead (replays, compressed demo time). */
export function now() {
  return Math.max(Date.now(), state.latest ? state.latest + state.bucketMs : 0);
}

/** timeWindow is the selected time range as {from, to} in ms. */
export function timeWindow() {
  if (state.range.key === "custom" && isNum(state.range.from) && isNum(state.range.to)) {
    return { from: state.range.from, to: state.range.to };
  }
  const dur = parseDuration(state.range.key) || 6 * 3.6e6;
  let to = now();
  // Data that stopped long ago (an old replay): anchor the window to it so
  // charts are not empty.
  if (state.latest && state.latest + state.bucketMs < Date.now() - dur) to = state.latest + state.bucketMs;
  return { from: to - dur, to };
}

export function setRange(range) {
  state.range = range;
  save("kp.range", range);
  emit("range", range);
}

export function setLive(live) {
  state.live = live;
  emit("live", live);
}

export function setBand(band) {
  state.band = band;
  save("kp.band", band);
  emit("band", band);
}

export function selectMetric(name) {
  state.selected = name;
  save("kp.metric", name);
  emit("select", name);
}

function noteLatest(ts) {
  const t = typeof ts === "number" ? ts : Date.parse(ts);
  if (isNum(t) && t > state.latest) state.latest = t;
}

export async function loadKPIs() {
  try {
    const res = await api("/api/kpis");
    state.bucketMs = goDuration(res.bucket) || 60000;
    state.detectors = res.detectors || [];
    state.kpis = (res.metrics || []).slice().sort((a, b) => a.name.localeCompare(b.name));
    state.kpi = new Map(state.kpis.map((k) => [k.name, k]));
    for (const k of state.kpis) if (k.points > 0 && k.last) noteLatest(k.last.ts);
    if (!state.kpi.has(state.selected)) state.selected = (state.kpis.find((k) => k.name === "revenue") || state.kpis[0] || {}).name || "";
    state.kpisError = null;
  } catch (err) {
    state.kpisError = err;
  }
  state.kpisLoaded = true;
  emit("kpis");
}

export async function loadIncidents() {
  try {
    const list = await api("/api/incidents?limit=1000");
    state.incidents = list;
    state.incident = new Map(list.map((i) => [i.id, i]));
    // an incident's last anomalous bucket is data-clock evidence too, so
    // "x min ago" is right even before the KPIs arrive
    for (const i of list) noteLatest(i.end);
    state.incidentsError = null;
  } catch (err) {
    state.incidentsError = err;
  }
  state.incidentsLoaded = true;
  emit("incidents");
}

/** upsertIncident applies an incident update (from SSE or an action). */
export function upsertIncident(inc) {
  noteLatest(inc.end);
  const had = state.incident.has(inc.id);
  state.incident.set(inc.id, inc);
  if (had) state.incidents = state.incidents.map((i) => (i.id === inc.id ? inc : i));
  else state.incidents = [inc, ...state.incidents];
  emit("incidents");
  return had;
}

/** applyPoint updates a metric's latest value from a streamed point. */
export function applyPoint(metric, point) {
  noteLatest(point.ts);
  let k = state.kpi.get(metric);
  if (!k) {
    k = { name: metric, agg: "sum", points: 0, anomalies: 0, detectors: state.detectors };
    state.kpi.set(metric, k);
    state.kpis = [...state.kpis, k].sort((a, b) => a.name.localeCompare(b.name));
    if (!state.selected) state.selected = metric;
  }
  k.last = point;
  k.points = (k.points || 0) + 1;
  if (point.anomaly) k.anomalies = (k.anomalies || 0) + 1;
}

export const activeIncidents = () => state.incidents.filter((i) => i.state !== "resolved");

/** metricStatus is healthy, warning or anomaly for a KPI card. */
export function metricStatus(name) {
  let worst = 0;
  for (const i of state.incidents) {
    if (i.state !== "resolved" && i.metrics.includes(name)) worst = Math.max(worst, i.severity === "critical" ? 2 : 1);
  }
  if (worst === 2) return "anomaly";
  const k = state.kpi.get(name);
  if (worst === 1 || (k && k.last && k.last.anomaly)) return "warning";
  return "healthy";
}

/** seriesURL builds a series request for the current window. */
export function seriesURL(name, { from, to, maxPoints, detector } = {}) {
  const q = new URLSearchParams();
  if (from) q.set("from", String(Math.floor(from / 1000)));
  if (to) q.set("to", String(Math.ceil(to / 1000)));
  if (maxPoints) q.set("max_points", String(maxPoints));
  if (detector && detector !== "ensemble") q.set("detector", detector);
  return `/api/kpis/${encodeURIComponent(name)}/series?${q}`;
}

export function loadSeries(name, opts) {
  return api(seriesURL(name, opts), { signal: opts && opts.signal });
}
