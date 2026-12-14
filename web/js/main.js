// Entry point: wires the app shell (sidebar, top bar, theme, time range,
// live toggle, palette, shortcuts, notifications) and starts the router
// and the live event stream.

import { api } from "./api.js";
import { relTime } from "./format.js";
import { state, on, emit, loadKPIs, loadIncidents, setRange, setLive, RANGES, activeIncidents, now, save } from "./state.js";
import { connect } from "./sse.js";
import { startRouter, navigate, refreshChrome } from "./router.js";
import { initPalette, openPalette } from "./palette.js";
import { initShortcuts, bind } from "./shortcuts.js";
import { toast, announce, icon } from "./ui.js";

const $ = (id) => document.getElementById(id);
const app = $("app");

/* ---------- theme ---------- */
function applyThemeButton() {
  const light = document.documentElement.dataset.theme === "light";
  const b = $("theme-toggle");
  b.setAttribute("aria-label", light ? "Switch to dark theme" : "Switch to light theme");
  b.innerHTML = icon(light ? "moon" : "sun");
}
function toggleTheme() {
  const next = document.documentElement.dataset.theme === "light" ? "dark" : "light";
  document.documentElement.dataset.theme = next;
  try { localStorage.setItem("kp.theme", next); } catch { /* storage disabled */ }
  applyThemeButton();
  emit("theme", next);
}

/* ---------- sidebar ---------- */
function setCollapsed(c) {
  app.classList.toggle("is-collapsed", c);
  const b = $("sidebar-collapse");
  b.setAttribute("aria-expanded", String(!c));
  b.setAttribute("aria-label", c ? "Expand sidebar" : "Collapse sidebar");
  b.title = b.getAttribute("aria-label");
  save("kp.sidebar", c);
  emit("resize");
}
function setDrawer(open) {
  app.classList.toggle("is-drawer-open", open);
  $("scrim").hidden = !open;
  $("menu-btn").setAttribute("aria-expanded", String(open));
  if (open) $("sidebar").querySelector("a").focus();
}

/* ---------- time range ---------- */
function paintRange() {
  for (const b of $("range-picker").querySelectorAll("button")) b.setAttribute("aria-pressed", String(b.dataset.range === state.range.key));
  for (const b of document.querySelectorAll(".mobile-range button")) b.setAttribute("aria-pressed", String(b.dataset.range === state.range.key));
}
const toLocalInput = (t) => {
  const d = new Date(t - new Date(t).getTimezoneOffset() * 60000);
  return d.toISOString().slice(0, 16);
};
function openCustomRange() {
  const dlg = $("custom-range");
  const f = $("custom-range-form");
  const to = state.range.key === "custom" ? state.range.to : now();
  const from = state.range.key === "custom" ? state.range.from : to - 6 * 3.6e6;
  f.from.value = toLocalInput(from);
  f.to.value = toLocalInput(to);
  $("custom-range-error").textContent = "";
  dlg.showModal();
}
function initRange() {
  $("range-picker").addEventListener("click", (e) => {
    const b = e.target.closest("button[data-range]");
    if (!b) return;
    if (b.dataset.range === "custom") openCustomRange();
    else setRange({ key: b.dataset.range });
  });
  document.addEventListener("click", (e) => {
    const b = e.target.closest(".mobile-range button[data-range]");
    if (b) setRange({ key: b.dataset.range });
  });
  const f = $("custom-range-form");
  f.addEventListener("submit", (e) => {
    const from = Date.parse(f.from.value), to = Date.parse(f.to.value);
    if (!(from < to)) {
      e.preventDefault();
      $("custom-range-error").textContent = "“From” must be before “To”.";
      return;
    }
    setRange({ key: "custom", from, to });
  });
  for (const d of document.querySelectorAll("dialog")) {
    d.addEventListener("click", (e) => { if (e.target.closest("[data-close]")) d.close(); });
  }
  on("range", paintRange);
  paintRange();
}

/* ---------- live toggle ---------- */
function toggleLive() {
  setLive(!state.live);
}
function paintLive() {
  const b = $("live-toggle");
  b.setAttribute("aria-pressed", String(state.live));
  b.innerHTML = icon(state.live ? "pause" : "play", "icon-sm") + `<span class="live-toggle-label">${state.live ? "Live" : "Paused"}</span>`;
  b.title = state.live ? "Live updates on: click to pause (p)" : "Live updates paused: click to resume (p)";
}

/* ---------- connection, badge, version ---------- */
const CONN = { live: "Live", reconnecting: "Reconnecting", offline: "Offline", connecting: "Connecting" };
function paintConn() {
  const c = $("conn");
  c.dataset.state = state.conn;
  c.querySelector(".conn-label").textContent = CONN[state.conn];
  c.title = { live: "Connected to the live event stream", reconnecting: "Lost the event stream, reconnecting…", offline: "Offline: the server is unreachable", connecting: "Connecting to the event stream" }[state.conn];
}
function paintBadge() {
  const active = activeIncidents();
  const b = $("nav-badge");
  b.hidden = active.length === 0;
  b.textContent = String(active.length);
  b.classList.toggle("is-warning", active.length > 0 && !active.some((i) => i.severity === "critical"));
  b.setAttribute("aria-label", `${active.length} active incident${active.length === 1 ? "" : "s"}`);
}
function paintVersion() {
  const v = state.version || "";
  $("version").textContent = !v ? "" : /^v?\d/.test(v) ? "v" + v.replace(/^v/, "") : v;
}

/* ---------- notifications ---------- */
function onIncident({ kind, incident, isNew }) {
  if (!incident) return;
  const summary = incident.root_cause && incident.root_cause.summary ? incident.root_cause.summary : incident.metrics.join(", ");
  const open = () => navigate("/incidents/" + encodeURIComponent(incident.id));
  if (isNew && incident.severity === "critical") {
    toast({ title: `Critical incident ${incident.id}`, body: summary, tone: "critical", timeout: 12000, action: { label: "Investigate", onClick: open } });
    announce(`New critical incident ${incident.id}. ${summary}`);
  } else if (isNew) {
    toast({ title: `New ${incident.severity} incident ${incident.id}`, body: summary, tone: "warning", action: { label: "View", onClick: open } });
    announce(`New ${incident.severity} incident ${incident.id}.`);
  } else if (kind === "escalated" && incident.severity === "critical") {
    toast({ title: `${incident.id} escalated to critical`, body: summary, tone: "critical", timeout: 12000, action: { label: "Investigate", onClick: open } });
    announce(`Incident ${incident.id} escalated to critical.`);
  } else if (kind === "resolved") {
    announce(`Incident ${incident.id} resolved.`);
  }
}

/* ---------- demo ---------- */
async function loadDemo() {
  try {
    state.demo = await api("/api/demo");
  } catch {
    state.demo = null;
  }
  emit("demo", state.demo);
}
function renderDemoPill(d) {
  const pill = $("demo-pill");
  pill.hidden = !(d && d.running);
  if (d && d.running) pill.querySelector(".demo-pill-label").textContent = d.warming_up ? "Demo warming up" : `Demo data · ${d.speed}×`;
}
async function startDemo() {
  try {
    state.demo = await api("/api/demo/start", { method: "POST" });
    emit("demo", state.demo);
    toast({ title: "Demo mode on", body: "Generating 26 hours of history, then streaming live.", tone: "success" });
  } catch (err) {
    toast({ title: "Could not start demo mode", body: err.message, tone: "error" });
  }
}
async function triggerDemo() {
  try {
    await api("/api/demo/incident", { method: "POST", body: { scenario: "payment-outage" } });
    toast({ title: "Incident injected", body: "EU mobile payments start failing now. Watch revenue and checkout_errors.", tone: "info" });
    loadDemo();
  } catch (err) {
    toast({ title: "Could not trigger the incident", body: err.message, tone: "error" });
  }
}

/* ---------- boot ---------- */
function init() {
  applyThemeButton();
  $("theme-toggle").addEventListener("click", toggleTheme);
  let collapsed = false;
  try { collapsed = JSON.parse(localStorage.getItem("kp.sidebar") || "false") === true; } catch { /* storage disabled */ }
  setCollapsed(collapsed);
  $("sidebar-collapse").addEventListener("click", () => setCollapsed(!app.classList.contains("is-collapsed")));
  $("menu-btn").addEventListener("click", () => setDrawer(!app.classList.contains("is-drawer-open")));
  $("scrim").addEventListener("click", () => setDrawer(false));
  $("sidebar").addEventListener("click", (e) => { if (e.target.closest("a")) setDrawer(false); });
  document.addEventListener("keydown", (e) => { if (e.key === "Escape" && app.classList.contains("is-drawer-open")) { setDrawer(false); $("menu-btn").focus(); } });

  initRange();
  $("live-toggle").addEventListener("click", toggleLive);
  on("live", paintLive);
  paintLive();
  on("conn", paintConn);
  paintConn();
  on("incidents", paintBadge);
  on("incident", onIncident);
  on("version", paintVersion);

  const help = () => $("help").showModal();
  initPalette({ toggleTheme, toggleLive, help, triggerDemo, startDemo });
  on("demo", renderDemoPill);
  on("theme", applyThemeButton);
  on("auth", () => { connect(); loadKPIs(); loadIncidents(); loadDemo(); });
  initShortcuts({ palette: openPalette });
  bind("g o", () => navigate("/"));
  bind("g m", () => navigate("/metrics"));
  bind("g i", () => navigate("/incidents"));
  bind("g r", () => navigate("/root-cause"));
  bind("g s", () => navigate("/settings"));
  bind("?", help);
  bind("t", toggleTheme);
  bind("p", toggleLive);
  bind("/", () => {
    const s = document.querySelector("[data-search]");
    if (s) s.focus();
    else openPalette();
  });

  window.addEventListener("resize", () => emit("resize"));
  on("kpis", refreshChrome);
  on("incidents", refreshChrome);

  startRouter();
  Promise.all([loadKPIs(), loadIncidents()]).then(connect);
  api("/api/version").then((v) => { state.version = v.version; paintVersion(); }).catch(() => {});
  loadDemo();
  // relative times ("4 min ago") stay fresh
  setInterval(() => emit("tick", relTime), 30000);
}

init();
