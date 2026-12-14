// TimeSeriesChart: the main SVG chart. Draws the expected band, the
// expected line, the actual line with a soft area, anomaly markers and
// incident windows; shows a crosshair tooltip; supports drag-to-zoom
// (double-click resets) and legend toggles; resizes with its container;
// tweens the axes when live points stream in; and keeps a visually hidden
// data table for screen readers.

import { esc, stamp, clock, pct, value as fmtValue, isNum } from "../format.js";
import { linear, niceTicks, timeTicks, linePath, bandPath, areaPath, nearest } from "./scale.js";
import { reducedMotion, rafThrottle } from "../ui.js";

let uid = 0;
const SERIES = [
  { key: "actual", label: "Actual", swatch: "var(--chart-line)" },
  { key: "expected", label: "Expected", swatch: "var(--chart-expected)", dashed: true },
  { key: "band", label: "Expected band", swatch: "var(--chart-band)" },
  { key: "anomalies", label: "Anomalies", swatch: "var(--chart-anomaly)" },
];

export class TimeSeriesChart {
  /**
   * @param {HTMLElement} host  element with class "chart" and a height
   * @param {object} o  unit, label (accessible name), legend (element for
   *   legend buttons), zoomReset (button shown while zoomed), onZoom(range|null),
   *   detectorAt(t) → string, compact (fewer ticks)
   */
  constructor(host, o = {}) {
    this.host = host;
    this.o = o;
    this.id = ++uid;
    this.pts = [];
    this.incidents = [];
    this.domain = null; // requested {from, to}
    this.zoom = null; // {from, to} while zoomed
    this.hidden = new Set();
    this.view = null; // drawn {x0, x1, y0, y1}
    this.anim = 0;
    host.classList.add("chart");
    host.innerHTML = `<svg aria-hidden="true"></svg><div class="chart-tooltip" role="presentation"></div><div class="sr-only"><table></table></div>`; // a table ignores width: 1px, its wrapper does not
    host.setAttribute("role", "figure");
    this.svg = host.querySelector("svg");
    this.tip = host.querySelector(".chart-tooltip");
    this.table = host.querySelector("table");
    this.draw = rafThrottle(() => this.render());
    this.ro = new ResizeObserver(() => this.draw());
    this.ro.observe(host);
    this.bindPointer();
    if (o.legend) this.renderLegend();
    if (o.zoomReset) o.zoomReset.addEventListener("click", () => this.resetZoom());
  }

  /** setData replaces the points: {points, from, to, incidents: [{from, to}]}. */
  setData({ points, from, to, incidents = [] }, { animate = false } = {}) {
    // A series that never goes negative (counts, money) gets its band
    // floored at zero: "between −6 and 18 errors" reads as a bug.
    if (points.length && points.every((p) => !(p.v < 0))) {
      for (const p of points) if (p.lo < 0) p.lo = 0;
    }
    this.pts = points;
    this.incidents = incidents;
    this.domain = { from, to };
    this.label = this.o.label || "Time series";
    this.updateTable();
    if (animate && this.view && !reducedMotion() && !document.hidden) this.tween();
    else this.draw();
  }

  destroy() {
    this.ro.disconnect();
    cancelAnimationFrame(this.anim);
  }

  /**
   * refine swaps in full-resolution points for a zoomed window when the
   * chart was given fetchRange(from, to) → Promise<points>: long ranges
   * arrive downsampled, so zooming fetches the detail.
   */
  async refine(from, to) {
    if (!this.o.fetchRange) return;
    const seq = (this.refineSeq = (this.refineSeq || 0) + 1);
    try {
      const fine = await this.o.fetchRange(from, to);
      if (seq !== this.refineSeq || !this.zoom || !fine.length) return;
      this.pts = [...this.pts.filter((p) => p.t < fine[0].t), ...fine, ...this.pts.filter((p) => p.t > fine[fine.length - 1].t)];
      this.updateTable();
      this.draw();
    } catch { /* keep the coarse points */ }
  }

  resetZoom() {
    if (!this.zoom) return;
    this.zoom = null;
    if (this.o.zoomReset) this.o.zoomReset.hidden = true;
    if (this.o.onZoom) this.o.onZoom(null);
    this.draw();
  }

  /* ---------- geometry ---------- */

  size() {
    return { w: Math.max(120, this.host.clientWidth), h: Math.max(80, this.host.clientHeight) };
  }

  targetView() {
    const d = this.zoom || this.domain || { from: 0, to: 1 };
    const vis = this.pts.filter((p) => p.t >= d.from && p.t <= d.to);
    let min = Infinity, max = -Infinity;
    const take = (v) => { if (Number.isFinite(v)) { if (v < min) min = v; if (v > max) max = v; } };
    for (const p of vis) {
      if (!this.hidden.has("actual")) take(p.v);
      if (!this.hidden.has("expected")) take(p.e);
      if (!this.hidden.has("band")) { take(p.lo); take(p.hi); }
    }
    if (min === Infinity) { min = 0; max = 1; }
    const pad = (max - min) * 0.06 || Math.abs(max) * 0.05 || 1;
    if (min >= 0 && min - pad < 0) min = 0;
    else min -= pad;
    max += pad;
    const yt = niceTicks(min, max, this.yTickCount());
    return { x0: d.from, x1: d.to, y0: yt.min, y1: yt.max };
  }

  yTickCount() {
    return Math.max(2, Math.round(this.size().h / 60));
  }

  tween() {
    const from = this.view, to = this.targetView();
    const t0 = performance.now(), ms = 250;
    cancelAnimationFrame(this.anim);
    const step = (t) => {
      const k = Math.min(1, (t - t0) / ms);
      const e = 1 - Math.pow(1 - k, 3);
      const lerp = (a, b) => a + (b - a) * e;
      this.render({ x0: lerp(from.x0, to.x0), x1: lerp(from.x1, to.x1), y0: lerp(from.y0, to.y0), y1: lerp(from.y1, to.y1) });
      if (k < 1) this.anim = requestAnimationFrame(step);
    };
    this.anim = requestAnimationFrame(step);
  }

  /* ---------- drawing ---------- */

  render(view) {
    const { w, h } = this.size();
    const v = view || this.targetView();
    // ticks at the nice step of the range on screen (mid-tween too)
    const step = niceTicks(v.y0, v.y1, this.yTickCount()).step;
    const yt = { ticks: [] };
    for (let t = Math.ceil(v.y0 / step - 1e-9) * step; t <= v.y1 + step * 1e-9; t += step) yt.ticks.push(+t.toPrecision(12));
    this.view = v;
    const fmt = (n) => fmtValue(n, this.o.unit);
    const yLabels = yt.ticks.map(fmt);
    const left = Math.min(72, 10 + Math.max(...yLabels.map((s) => s.length)) * 6.4);
    const m = { l: left, r: 12, t: 10, b: 26 };
    const x = linear(v.x0, v.x1, m.l, w - m.r);
    const y = linear(v.y0, v.y1, h - m.b, m.t);
    this.geom = { x, y, m, w, h };
    const vis = this.visiblePoints(v);
    const H = this.hidden;
    const gid = `tsg${this.id}`;
    const xt = timeTicks(v.x0, v.x1, w - m.l - m.r, this.o.compact ? 120 : 96);
    const clip = `tsc${this.id}`;

    let s = `<defs><clipPath id="${clip}"><rect x="${m.l}" y="${m.t - 4}" width="${w - m.l - m.r}" height="${h - m.t - m.b + 8}"/></clipPath>
      <linearGradient id="${gid}" x1="0" y1="0" x2="0" y2="1"><stop offset="0" stop-color="var(--chart-line)" stop-opacity="0.18"/><stop offset="1" stop-color="var(--chart-line)" stop-opacity="0"/></linearGradient></defs>`;
    s += `<g class="grid">${yt.ticks.map((t) => `<line x1="${m.l}" x2="${w - m.r}" y1="${Math.round(y(t)) + 0.5}" y2="${Math.round(y(t)) + 0.5}"/>`).join("")}</g>`;
    s += `<g class="axis">${yt.ticks.map((t) => `<text x="${m.l - 8}" y="${y(t) + 3.5}" text-anchor="end">${esc(fmt(t))}</text>`).join("")}`;
    s += xt.map((t) => `<text x="${x(t.t)}" y="${h - 8}" text-anchor="middle"${t.major ? ' font-weight="600"' : ""}>${esc(t.label)}</text>`).join("") + `</g>`;
    s += `<g clip-path="url(#${clip})">`;
    for (const inc of this.incidents) {
      const a = Math.max(v.x0, inc.from), b = Math.min(v.x1, inc.to || v.x1);
      if (b <= a) continue;
      s += `<rect class="incident" x="${x(a)}" y="${m.t}" width="${Math.max(2, x(b) - x(a))}" height="${h - m.t - m.b}"><title>${esc(inc.label || "Incident")}</title></rect>`;
      s += `<line class="incident-edge" x1="${Math.round(x(a)) + 0.5}" x2="${Math.round(x(a)) + 0.5}" y1="${m.t}" y2="${h - m.b}"/>`;
    }
    if (!H.has("band")) s += `<path class="band" d="${bandPath(vis, x, y, (p) => p.lo, (p) => p.hi)}"/>`;
    if (!H.has("expected")) s += `<path class="expected" d="${linePath(vis, x, y, (p) => p.e)}"/>`;
    if (!H.has("actual")) {
      s += `<path d="${areaPath(vis, x, y, (p) => p.v, h - m.b)}" fill="url(#${gid})"/>`;
      s += `<path class="line" stroke="var(--chart-line)" d="${linePath(vis, x, y, (p) => p.v)}"/>`;
    }
    if (!H.has("anomalies")) {
      s += vis.filter((p) => p.a && Number.isFinite(p.v)).map((p) => `<circle class="marker" cx="${x(p.t).toFixed(1)}" cy="${y(p.v).toFixed(1)}" r="4"/>`).join("");
    }
    s += `</g>`;
    s += `<line class="crosshair" x1="0" x2="0" y1="${m.t}" y2="${h - m.b}" visibility="hidden"/>`;
    s += `<circle class="hover-dot" r="4.5" fill="var(--chart-line)" visibility="hidden"/>`;
    s += `<rect class="brush" y="${m.t}" height="${h - m.b - m.t}" width="0" visibility="hidden"/>`;
    this.svg.setAttribute("viewBox", `0 0 ${w} ${h}`);
    this.svg.setAttribute("width", w);
    this.svg.setAttribute("height", h);
    this.svg.innerHTML = s;
    this.cross = this.svg.querySelector(".crosshair");
    this.dot = this.svg.querySelector(".hover-dot");
    this.brush = this.svg.querySelector(".brush");
    this.empty(vis.every((p) => !Number.isFinite(p.v)));
    if (this.hoverT != null) this.showHover(this.hoverT);
  }

  visiblePoints(v) {
    // one point either side keeps lines running to the edges
    const p = this.pts;
    let a = 0, b = p.length;
    while (a < p.length && p[a].t < v.x0) a++;
    while (b > 0 && p[b - 1].t > v.x1) b--;
    return p.slice(Math.max(0, a - 1), Math.min(p.length, b + 1));
  }

  empty(on) {
    let e = this.host.querySelector(".chart-empty");
    if (on && !e) {
      e = document.createElement("div");
      e.className = "chart-empty";
      e.textContent = this.o.emptyText || "No data in this time range yet";
      this.host.append(e);
    } else if (!on && e) e.remove();
  }

  /* ---------- hover, tooltip, zoom ---------- */

  bindPointer() {
    const svg = this.svg;
    let drag = null;
    const tAt = (ev) => {
      const r = svg.getBoundingClientRect();
      const { x, m, w } = this.geom || {};
      if (!x) return null;
      const px = Math.max(m.l, Math.min(w - m.r, ev.clientX - r.left));
      return { px, t: x.invert(px) };
    };
    svg.addEventListener("pointermove", (ev) => {
      const at = tAt(ev);
      if (!at) return;
      if (drag) {
        const a = Math.min(drag.px, at.px), b = Math.max(drag.px, at.px);
        this.brush.setAttribute("x", a);
        this.brush.setAttribute("width", b - a);
        this.brush.setAttribute("visibility", b - a > 3 ? "visible" : "hidden");
      }
      this.hoverT = at.t;
      this.showHover(at.t, ev);
    });
    svg.addEventListener("pointerleave", () => {
      this.hoverT = null;
      this.hideHover();
    });
    svg.addEventListener("pointerdown", (ev) => {
      if (ev.button !== 0 || ev.pointerType === "touch") return;
      const at = tAt(ev);
      if (!at) return;
      drag = { px: at.px, t: at.t };
      svg.setPointerCapture(ev.pointerId);
    });
    svg.addEventListener("pointerup", (ev) => {
      if (!drag) return;
      const at = tAt(ev);
      const d = drag;
      drag = null;
      this.brush.setAttribute("visibility", "hidden");
      if (!at || Math.abs(at.px - d.px) < 8) return;
      const from = Math.min(d.t, at.t), to = Math.max(d.t, at.t);
      if (to - from < 2 * 60000) return; // less than two buckets: ignore
      this.zoom = { from, to };
      if (this.o.zoomReset) this.o.zoomReset.hidden = false;
      if (this.o.onZoom) this.o.onZoom(this.zoom);
      if (!reducedMotion() && this.view) this.tween();
      else this.draw();
      this.refine(from, to);
    });
    svg.addEventListener("dblclick", () => this.resetZoom());
  }

  showHover(t, ev) {
    const g = this.geom;
    if (!g || !this.view) return;
    const vis = this.pts.filter((p) => p.t >= this.view.x0 && p.t <= this.view.x1);
    const i = nearest(vis, t);
    if (i < 0) return this.hideHover();
    const p = vis[i];
    const px = g.x(p.t);
    this.cross.setAttribute("x1", Math.round(px) + 0.5);
    this.cross.setAttribute("x2", Math.round(px) + 0.5);
    this.cross.setAttribute("visibility", "visible");
    if (Number.isFinite(p.v) && !this.hidden.has("actual")) {
      this.dot.setAttribute("cx", px);
      this.dot.setAttribute("cy", g.y(p.v));
      this.dot.setAttribute("fill", p.a ? "var(--chart-anomaly)" : "var(--chart-line)");
      this.dot.setAttribute("visibility", "visible");
    } else this.dot.setAttribute("visibility", "hidden");

    const u = this.o.unit;
    const dev = Number.isFinite(p.v) && Number.isFinite(p.e) && p.e !== 0 ? (p.v - p.e) / Math.abs(p.e) : NaN;
    const det = p.a && this.o.detectorAt ? this.o.detectorAt(p.t) : "";
    this.tip.innerHTML = `<div class="tt-time">${esc(stamp(p.t))}</div>
      <div class="tt-row"><span><i class="swatch" style="background:var(--chart-line)"></i>Actual</span><b>${esc(fmtValue(p.v, u, false))}</b></div>
      <div class="tt-row"><span><i class="swatch" style="background:var(--chart-expected)"></i>Expected</span><b>${esc(fmtValue(p.e, u, false))}</b></div>
      ${Number.isFinite(p.lo) ? `<div class="tt-row"><span><i class="swatch" style="background:var(--chart-band)"></i>Band</span><span>${esc(fmtValue(p.lo, u))} – ${esc(fmtValue(p.hi, u))}</span></div>` : ""}
      <div class="tt-row"><span>Deviation</span><b>${esc(pct(dev))}</b></div>
      ${p.a ? `<div class="tt-flag">Anomaly${det ? " · " + esc(det) : ""}</div>` : ""}`;
    this.tip.classList.add("is-visible");
    const tw = this.tip.offsetWidth, th = this.tip.offsetHeight;
    let left = px + 14;
    if (left + tw > g.w - 4) left = px - tw - 14;
    const top = Math.max(4, Math.min(g.h - th - 4, (Number.isFinite(p.v) ? g.y(p.v) : g.h / 2) - th / 2));
    this.tip.style.transform = `translate(${Math.round(Math.max(4, left))}px, ${Math.round(top)}px)`;
  }

  hideHover() {
    if (!this.cross) return;
    this.cross.setAttribute("visibility", "hidden");
    this.dot.setAttribute("visibility", "hidden");
    this.tip.classList.remove("is-visible");
  }

  /* ---------- legend and accessible table ---------- */

  renderLegend() {
    const el = this.o.legend;
    el.classList.add("legend");
    el.setAttribute("role", "group");
    el.setAttribute("aria-label", "Show or hide series");
    el.innerHTML = SERIES.map((s) => `<button type="button" data-series="${s.key}" aria-pressed="true"><i class="swatch${s.dashed ? " dashed" : ""}" style="${s.dashed ? "color" : "background"}:${s.swatch}"></i>${s.label}</button>`).join("");
    el.addEventListener("click", (ev) => {
      const b = ev.target.closest("button[data-series]");
      if (!b) return;
      const k = b.dataset.series;
      if (this.hidden.has(k)) this.hidden.delete(k);
      else this.hidden.add(k);
      b.setAttribute("aria-pressed", String(!this.hidden.has(k)));
      if (this.view && !reducedMotion()) this.tween();
      else this.draw();
    });
  }

  updateTable() {
    const u = this.o.unit;
    const anomalies = this.pts.filter((p) => p.a);
    const recent = this.pts.slice(-6);
    const rows = [...new Set([...anomalies.slice(-10), ...recent])].sort((a, b) => a.t - b.t);
    const valid = this.pts.filter((p) => isNum(p.v));
    const min = valid.length ? Math.min(...valid.map((p) => p.v)) : NaN;
    const max = valid.length ? Math.max(...valid.map((p) => p.v)) : NaN;
    this.host.setAttribute("aria-label", `${this.label}: ${valid.length} points, from ${fmtValue(min, u)} to ${fmtValue(max, u)}, ${anomalies.length} anomal${anomalies.length === 1 ? "y" : "ies"}.`);
    this.table.innerHTML = `<caption>${esc(this.label)}: anomalies and the latest points</caption>
      <thead><tr><th scope="col">Time</th><th scope="col">Actual</th><th scope="col">Expected</th><th scope="col">Anomaly</th></tr></thead>
      <tbody>${rows.map((p) => `<tr><td>${esc(clock(p.t))}</td><td>${esc(fmtValue(p.v, u, false))}</td><td>${esc(fmtValue(p.e, u, false))}</td><td>${p.a ? "yes" : "no"}</td></tr>`).join("")}</tbody>`;
  }
}
