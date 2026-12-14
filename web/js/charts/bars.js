// BarChart: vertical bars as SVG, plain or as a waterfall (a running
// total with floating delta bars, e.g. expected → segment contributions →
// actual). Nice y ticks, crisp gridlines, tooltips, resize, tweened
// updates and a visually hidden data table.

import { esc, value as fmtValue } from "../format.js";
import { linear, niceTicks } from "./scale.js";
import { reducedMotion, rafThrottle } from "../ui.js";

export class BarChart {
  /**
   * @param {HTMLElement} host  element with a height
   * @param {object} o  unit, label (accessible name), waterfall (bool),
   *   signed (show + on positive values), better ("up" | "down": which
   *   sign of change is good; colours steps green or red), onClick(item)
   */
  constructor(host, o = {}) {
    this.host = host;
    this.o = o;
    this.items = [];
    this.shown = []; // spans currently drawn, for tweening: [{a, b}]
    host.classList.add("chart");
    host.setAttribute("role", "figure");
    host.innerHTML = `<svg aria-hidden="true"></svg><div class="chart-tooltip" role="presentation"></div><div class="sr-only"><table></table></div>`; // a table ignores width: 1px, its wrapper does not
    this.svg = host.querySelector("svg");
    this.tip = host.querySelector(".chart-tooltip");
    this.table = host.querySelector("table");
    this.draw = rafThrottle(() => this.render(this.spans()));
    this.ro = new ResizeObserver(() => this.draw());
    this.ro.observe(host);
    this.svg.addEventListener("pointermove", (e) => this.hover(e));
    this.svg.addEventListener("pointerleave", () => this.unhover());
    this.svg.addEventListener("click", (e) => {
      const i = this.indexAt(e);
      if (i >= 0 && this.o.onClick && this.items[i].clickable !== false) this.o.onClick(this.items[i]);
    });
  }

  /**
   * setData draws items: [{label, value, kind?: "total"|"delta", color?,
   * detail?}]. In waterfall mode totals start at zero and deltas float on
   * the running total.
   */
  setData(items) {
    this.items = items;
    this.updateTable();
    const to = this.spans();
    const from = this.shown;
    if (from.length === to.length && from.length && !reducedMotion() && !document.hidden) {
      const t0 = performance.now(), ms = 300;
      cancelAnimationFrame(this.anim);
      const step = (t) => {
        const k = Math.min(1, (t - t0) / ms), e = 1 - Math.pow(1 - k, 3);
        this.render(to.map((s, i) => ({ a: from[i].a + (s.a - from[i].a) * e, b: from[i].b + (s.b - from[i].b) * e })));
        if (k < 1) this.anim = requestAnimationFrame(step);
      };
      this.anim = requestAnimationFrame(step);
    } else this.draw();
  }

  destroy() {
    this.ro.disconnect();
    cancelAnimationFrame(this.anim);
  }

  /** spans returns each bar as [a, b] in value space. */
  spans() {
    let run = 0;
    return this.items.map((it) => {
      if (!this.o.waterfall || it.kind === "total") {
        run = it.value;
        return { a: 0, b: it.value };
      }
      const s = { a: run, b: run + it.value };
      run += it.value;
      return s;
    });
  }

  render(spans) {
    this.shown = spans;
    const w = Math.max(160, this.host.clientWidth), h = Math.max(100, this.host.clientHeight);
    const fmt = (v) => fmtValue(v, this.o.unit);
    let lo = 0, hi = 0;
    for (const s of spans) { lo = Math.min(lo, s.a, s.b); hi = Math.max(hi, s.a, s.b); }
    if (this.o.waterfall) {
      // When the steps are small next to the totals, start the axis near
      // the lowest point the steps reach so they stay readable (the
      // totals' labels carry their full values).
      const steps = spans.filter((_, i) => this.items[i].kind !== "total");
      const floor = Math.min(...spans.map((s, i) => (this.items[i].kind === "total" ? s.b : Math.min(s.a, s.b))));
      const travel = Math.max(...steps.map((s) => Math.max(s.a, s.b)), floor) - floor;
      if (steps.length && floor > 0 && travel < hi * 0.5) lo = Math.max(0, floor - Math.max(travel, hi * 0.05) * 1.2);
    }
    const yt = niceTicks(lo, hi, Math.max(2, Math.round(h / 56)));
    this.broken = !!this.o.waterfall && yt.min > 0;
    const yLabels = yt.ticks.map(fmt);
    const m = { l: Math.min(72, 12 + Math.max(...yLabels.map((s) => s.length)) * 6.4), r: 8, t: 20, b: 30 };
    const n = Math.max(1, spans.length);
    const band = (w - m.l - m.r) / n;
    const bw = Math.min(56, Math.max(4, band * 0.62));
    const y = linear(yt.min, yt.max, h - m.b, m.t);
    const cx = (i) => m.l + band * i + band / 2;
    this.geom = { m, band, n, w, h };
    const every = Math.max(1, Math.ceil(46 / band));
    const maxChars = Math.max(3, Math.floor((band * every) / 6.6));
    const short = (s) => (s.length > maxChars ? s.slice(0, maxChars - 1) + "…" : s);

    let s = `<g class="grid">${yt.ticks.map((t) => `<line x1="${m.l}" x2="${w - m.r}" y1="${Math.round(y(t)) + 0.5}" y2="${Math.round(y(t)) + 0.5}"/>`).join("")}</g>`;
    s += `<g class="axis">${yt.ticks.map((t) => `<text x="${m.l - 8}" y="${y(t) + 3.5}" text-anchor="end">${esc(fmt(t))}</text>`).join("")}`;
    s += this.items.map((it, i) => (i % every ? "" : `<text x="${cx(i)}" y="${h - 10}" text-anchor="middle">${esc(short(it.label))}</text>`)).join("") + `</g>`;
    if (this.broken) s += `<text class="axis-note" x="${w - m.r}" y="11" text-anchor="end">axis starts at ${esc(fmt(yt.min))}</text>`;
    if (yt.min < 0) s += `<line class="zero" x1="${m.l}" x2="${w - m.r}" y1="${Math.round(y(0)) + 0.5}" y2="${Math.round(y(0)) + 0.5}"/>`;
    spans.forEach((sp, i) => {
      const it = this.items[i];
      const clamp = (v) => Math.max(m.t, Math.min(h - m.b, v));
      const top = clamp(y(Math.max(sp.a, sp.b))), bot = clamp(y(Math.min(sp.a, sp.b)));
      const color = it.color || (it.kind === "total" ? "var(--chart-expected)" : (it.value < 0) === (this.o.better !== "down") ? "var(--danger)" : "var(--success)");
      s += `<rect class="bar" data-i="${i}" x="${(cx(i) - bw / 2).toFixed(1)}" y="${top.toFixed(1)}" width="${bw.toFixed(1)}" height="${Math.max(1, bot - top).toFixed(1)}" rx="3" fill="${color}"${it.clickable === false || !this.o.onClick ? "" : ' style="cursor:pointer"'}/>`;
      if (this.o.waterfall && i < spans.length - 1) {
        const yy = Math.round(y(sp.b)) + 0.5;
        s += `<line x1="${cx(i) + bw / 2}" x2="${cx(i + 1) - bw / 2}" y1="${yy}" y2="${yy}" stroke="var(--border-strong)" stroke-dasharray="2 2"/>`;
      }
      if (band >= 34 && this.o.valueLabels !== false && it.value !== 0) {
        const v = it.kind === "total" || !this.o.signed ? fmt(it.value) : (it.value > 0 ? "+" : "") + fmt(it.value);
        const up = it.kind === "total" || it.value >= 0;
        s += `<text class="bar-label" x="${cx(i)}" y="${(up ? top - 6 : bot + 13).toFixed(1)}" text-anchor="middle">${esc(v.replace("-", "−"))}</text>`;
      }
    });
    this.svg.setAttribute("viewBox", `0 0 ${w} ${h}`);
    this.svg.setAttribute("width", w);
    this.svg.setAttribute("height", h);
    this.svg.innerHTML = s;
  }

  indexAt(e) {
    const g = this.geom;
    if (!g) return -1;
    const r = this.svg.getBoundingClientRect();
    const i = Math.floor((e.clientX - r.left - g.m.l) / g.band);
    return i >= 0 && i < this.items.length ? i : -1;
  }

  hover(e) {
    const i = this.indexAt(e);
    if (i < 0) return this.unhover();
    for (const b of this.svg.querySelectorAll(".bar")) b.style.opacity = Number(b.dataset.i) === i ? "1" : "0.55";
    const it = this.items[i];
    const v = fmtValue(it.value, this.o.unit, false);
    this.tip.innerHTML = `<div class="tt-time">${esc(it.label)}</div><div class="tt-row"><span>${esc(it.kind === "total" ? "Total" : this.o.valueName || "Value")}</span><b>${esc(it.kind !== "total" && this.o.signed && it.value > 0 ? "+" + v : v.replace("-", "−"))}</b></div>${it.detail || ""}`;
    this.tip.classList.add("is-visible");
    const g = this.geom;
    const x = g.m.l + g.band * i + g.band / 2;
    const tw = this.tip.offsetWidth;
    let left = x + g.band / 2;
    if (left + tw > g.w) left = x - g.band / 2 - tw;
    this.tip.style.transform = `translate(${Math.round(Math.max(0, left))}px, ${g.m.t}px)`;
  }

  unhover() {
    for (const b of this.svg.querySelectorAll(".bar")) b.style.opacity = "";
    this.tip.classList.remove("is-visible");
  }

  updateTable() {
    const label = this.o.label || "Bar chart";
    this.host.setAttribute("aria-label", `${label}, ${this.items.length} bars`);
    this.table.innerHTML = `<caption>${esc(label)}</caption><thead><tr><th scope="col">Item</th><th scope="col">${esc(this.o.valueName || "Value")}</th></tr></thead>
      <tbody>${this.items.map((it) => `<tr><td>${esc(it.label)}</td><td>${esc(fmtValue(it.value, this.o.unit, false))}</td></tr>`).join("")}</tbody>`;
  }
}
