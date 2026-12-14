// Shared UI pieces: icons, badges, loading/empty/error states, toasts,
// count-up numbers and screen-reader announcements.

import { esc, parts, pct, isNum } from "./format.js";

export const reducedMotion = () => window.matchMedia("(prefers-reduced-motion: reduce)").matches;

/** icon returns an inline SVG referencing the sprite in index.html. */
export const icon = (name, cls = "") => `<svg class="icon ${cls}" aria-hidden="true"><use href="#i-${name}"/></svg>`;

const SEV = { critical: "Critical", warning: "Warning", info: "Info" };
export const sevBadge = (s) => `<span class="badge ${esc(s)}">${SEV[s] || esc(s)}</span>`;
const STATES = { open: "Open", acknowledged: "Acknowledged", resolved: "Resolved" };
export const stateBadge = (s) => `<span class="badge ${esc(s)}">${STATES[s] || esc(s)}</span>`;
const STATUS = { healthy: "Healthy", warning: "Warning", anomaly: "Anomaly" };
export const statusPill = (s) => `<span class="badge ${esc(s)}" title="${STATUS[s] || esc(s)}"><span class="badge-text">${STATUS[s] || esc(s)}</span></span>`;

/**
 * deltaHTML renders a change with an arrow, coloured by whether it is good
 * for the metric (better = "up" or "down").
 */
export function deltaHTML(ratio, betterDir, suffix = "") {
  if (!isNum(ratio)) return `<span class="delta flat">—${suffix ? " " + esc(suffix) : ""}</span>`;
  const flat = Math.abs(ratio) < 0.0005;
  const up = ratio > 0;
  const good = flat ? null : (up === (betterDir === "up"));
  const cls = flat ? "flat" : good ? "good" : "bad";
  const arrow = flat ? "" : icon(up ? "arrow-up" : "arrow-down");
  const word = flat ? "no change" : good ? "better" : "worse";
  return `<span class="delta ${cls}" title="${word}">${arrow}${pct(ratio)}<span class="sr-only"> (${word})</span>${suffix ? `<span class="subtle">&nbsp;${esc(suffix)}</span>` : ""}</span>`;
}

/** valueHTML renders a value with a smaller unit suffix. */
export function valueHTML(v, unit) {
  const p = parts(v, unit);
  return `${esc(p.pre)}<span class="num">${esc(p.num)}</span>${p.suf ? `<span class="unit">${esc(p.suf.trim())}</span>` : ""}`;
}

export const skeletonLines = (n = 3) => Array.from({ length: n }, (_, i) => `<div class="skeleton skel-line" style="width:${90 - i * 17}%"></div>`).join("");

/** emptyState renders a friendly empty panel. */
export function emptyState(title, text, iconName = "inbox", compact = false) {
  return `<div class="state${compact ? " compact" : ""}"><div class="state-icon">${icon(iconName)}</div><h3>${esc(title)}</h3>${text ? `<p>${text}</p>` : ""}</div>`;
}

/** errorState renders an inline error with a Retry button (data-retry) and the request ID. */
export function errorState(err, compact = false) {
  const msg = err && err.message ? err.message : "Something went wrong.";
  const rid = err && err.requestId ? `<p class="request-id">Request ID <span class="mono">${esc(err.requestId)}</span></p>` : "";
  const auth = err && err.status === 401 ? ` <a href="/settings">Set the access token in Settings.</a>` : "";
  return `<div class="state error${compact ? " compact" : ""}" role="alert"><div class="state-icon">${icon("alert")}</div><h3>Couldn’t load this</h3><p>${esc(msg)}${auth}</p>${rid}<button class="btn btn-secondary btn-sm" type="button" data-retry>Retry</button></div>`;
}

/** onRetry wires the Retry button inside el. */
export function onRetry(el, fn) {
  const b = el.querySelector("[data-retry]");
  if (b) b.addEventListener("click", fn, { once: true });
}

/** announce reads a message to screen readers. */
export function announce(msg) {
  const r = document.getElementById("live-region");
  if (!r) return;
  r.textContent = "";
  requestAnimationFrame(() => { r.textContent = msg; });
}

/**
 * countUp animates the number inside el from its previous value to v.
 * format(v) returns the text. Respects reduced motion.
 */
export function countUp(el, v, format, ms = 600) {
  const from = Number(el.dataset.value);
  el.dataset.value = String(v);
  if (!isNum(from) || !isNum(v) || from === v || reducedMotion() || document.hidden) {
    el.innerHTML = format(v);
    return;
  }
  const t0 = performance.now();
  cancelAnimationFrame(Number(el.dataset.raf) || 0);
  const step = (t) => {
    const k = Math.min(1, (t - t0) / ms);
    const e = 1 - Math.pow(1 - k, 3);
    el.innerHTML = format(from + (v - from) * e);
    if (k < 1) el.dataset.raf = String(requestAnimationFrame(step));
  };
  el.dataset.raf = String(requestAnimationFrame(step));
}

const toastIcons = { critical: "alert", error: "alert", warning: "incidents", success: "check", info: "pulse" };

/**
 * toast shows a notification top right. Options: title, body, tone
 * (critical|warning|success|error|info), action {label, onClick},
 * timeout (ms, 0 keeps it). At most four are shown.
 */
export function toast({ title, body = "", tone = "info", action, timeout = 6000 }) {
  const host = document.getElementById("toasts");
  if (!host) return;
  const el = document.createElement("div");
  el.className = `toast ${tone}`;
  el.setAttribute("role", tone === "critical" || tone === "error" ? "alert" : "status");
  el.innerHTML = `<span class="toast-icon">${icon(toastIcons[tone] || "pulse")}</span>
    <div><div class="toast-title">${esc(title)}</div>${body ? `<div class="toast-body">${esc(body)}</div>` : ""}
    ${action ? `<div class="toast-action"><button class="btn btn-secondary btn-sm" type="button">${esc(action.label)}</button></div>` : ""}</div>
    <button class="icon-btn" type="button" aria-label="Dismiss notification">${icon("x", "icon-sm")}</button>`;
  let timer = 0;
  const close = () => {
    clearTimeout(timer);
    el.classList.add("is-leaving");
    setTimeout(() => el.remove(), reducedMotion() ? 0 : 160);
  };
  el.querySelector(".icon-btn").addEventListener("click", close);
  if (action) el.querySelector(".toast-action button").addEventListener("click", () => { action.onClick(); close(); });
  const arm = () => { if (timeout) timer = setTimeout(close, timeout); };
  el.addEventListener("mouseenter", () => clearTimeout(timer));
  el.addEventListener("mouseleave", arm);
  el.addEventListener("focusin", () => clearTimeout(timer));
  host.prepend(el);
  while (host.children.length > 4) host.lastElementChild.remove();
  arm();
  return close;
}

/** rafThrottle coalesces calls into one per animation frame. */
export function rafThrottle(fn) {
  let id = 0;
  let args;
  return (...a) => {
    args = a;
    if (id) return;
    id = requestAnimationFrame(() => { id = 0; fn(...args); });
  };
}
