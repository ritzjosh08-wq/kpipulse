// Live updates over Server-Sent Events, with a connection indicator:
// Live (green), Reconnecting (amber), Offline (red).

import { streamURL } from "./api.js";
import { state, emit, applyPoint, upsertIncident, loadKPIs, loadIncidents } from "./state.js";

let es = null;
let lastId = 0;
let watchdog = 0;
let failures = 0;
let retryTimer = 0;
const SILENCE_MS = 45000; // the server sends a heartbeat every 15 s

function setConn(s) {
  if (state.conn === s) return;
  state.conn = s;
  emit("conn", s);
}

function feed() {
  clearTimeout(watchdog);
  watchdog = setTimeout(() => { setConn("reconnecting"); reconnect(); }, SILENCE_MS);
}

function track(e) {
  if (e.lastEventId) lastId = Number(e.lastEventId) || lastId;
  failures = 0;
  setConn("live");
  feed();
}

function parse(e) {
  try { return JSON.parse(e.data); } catch { return null; }
}

function reconnect() {
  if (es) es.close();
  es = null;
  clearTimeout(retryTimer);
  const delay = Math.min(30000, 1000 * 2 ** Math.min(failures, 5));
  retryTimer = setTimeout(connect, delay);
}

export function connect() {
  if (es) es.close();
  es = new EventSource(streamURL(lastId));
  es.addEventListener("open", () => feed());
  es.addEventListener("hello", (e) => {
    track(e);
    const d = parse(e);
    if (d && d.version) { state.version = d.version; emit("version", d.version); }
  });
  es.addEventListener("heartbeat", track);
  es.addEventListener("point", (e) => {
    track(e);
    const d = parse(e);
    if (!d) return;
    applyPoint(d.metric, d.point);
    emit("point", d);
  });
  es.addEventListener("anomaly", (e) => {
    track(e);
    const d = parse(e);
    if (d) emit("anomaly", d);
  });
  es.addEventListener("incident", (e) => {
    track(e);
    const d = parse(e);
    if (!d || !d.incident) return;
    const existed = upsertIncident(d.incident);
    emit("incident", { kind: d.kind, incident: d.incident, isNew: !existed });
  });
  es.addEventListener("summary", (e) => {
    // an AI summary (or its template fallback) finished in the background
    track(e);
    const d = parse(e);
    if (d && d.incident_id) emit("summary", d);
  });
  es.addEventListener("alert", track);
  es.addEventListener("demo", (e) => {
    track(e);
    const d = parse(e);
    if (d) { state.demo = d; emit("demo", d); }
  });
  es.addEventListener("reset", async (e) => {
    // Missed too many events to replay: reload everything.
    track(e);
    await Promise.all([loadKPIs(), loadIncidents()]);
    emit("reset");
  });
  es.addEventListener("error", () => {
    failures++;
    if (es && es.readyState === EventSource.CLOSED) {
      setConn("offline");
      reconnect();
    } else {
      setConn(failures > 3 ? "offline" : "reconnecting");
    }
  });
}

/** restart reconnects, e.g. after the bearer token changes. */
export function restart() {
  failures = 0;
  connect();
}
