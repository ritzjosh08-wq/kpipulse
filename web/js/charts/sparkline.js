// Sparkline: a tiny line with its expected band, as an SVG string. It
// scales to its container (preserveAspectRatio none, non-scaling strokes).

import { linear, linePath, bandPath, areaPath } from "./scale.js";

let gid = 0;

/**
 * sparkline renders chart points ({t, v, lo, hi, a}) as SVG. Options:
 * color (CSS colour), band (draw the expected band), label (aria-label).
 */
export function sparkline(pts, { color = "var(--chart-line)", band = true, label = "" } = {}) {
  const W = 200, H = 40, pad = 3;
  const ok = pts.filter((p) => Number.isFinite(p.v));
  if (ok.length < 2) {
    return `<svg viewBox="0 0 ${W} ${H}" preserveAspectRatio="none" role="img" aria-label="${label ? label + ": " : ""}not enough data yet"><line x1="0" x2="${W}" y1="${H / 2}" y2="${H / 2}" stroke="var(--chart-grid)" stroke-dasharray="3 3" vector-effect="non-scaling-stroke"/></svg>`;
  }
  let min = Infinity, max = -Infinity;
  for (const p of pts) {
    for (const v of band ? [p.v, p.lo, p.hi] : [p.v]) {
      if (Number.isFinite(v)) { if (v < min) min = v; if (v > max) max = v; }
    }
  }
  if (min === max) { min -= 1; max += 1; }
  const x = linear(pts[0].t, pts[pts.length - 1].t, 0, W);
  const y = linear(min, max, H - pad, pad);
  const id = "spk" + ++gid;
  const anomalies = pts.filter((p) => p.a && Number.isFinite(p.v));
  return `<svg viewBox="0 0 ${W} ${H}" preserveAspectRatio="none" role="img" aria-label="${label}">
    <defs><linearGradient id="${id}" x1="0" y1="0" x2="0" y2="1"><stop offset="0" stop-color="${color}" stop-opacity="0.22"/><stop offset="1" stop-color="${color}" stop-opacity="0"/></linearGradient></defs>
    ${band ? `<path d="${bandPath(pts, x, y, (p) => p.lo, (p) => p.hi)}" fill="var(--chart-band)"/>` : ""}
    <path d="${areaPath(pts, x, y, (p) => p.v, H)}" fill="url(#${id})"/>
    <path d="${linePath(pts, x, y, (p) => p.v)}" fill="none" stroke="${color}" stroke-width="1.5" stroke-linejoin="round" vector-effect="non-scaling-stroke"/>
    ${anomalies.map((p) => `<line x1="${x(p.t).toFixed(1)}" x2="${x(p.t).toFixed(1)}" y1="${y(p.v).toFixed(1)}" y2="${y(p.v).toFixed(1)}" stroke="var(--chart-anomaly)" stroke-width="5" stroke-linecap="round" vector-effect="non-scaling-stroke"/>`).join("")}
  </svg>`;
}

/**
 * overlay draws two series on one small chart, each scaled to its own
 * z-score so their shapes can be compared (for correlated signals). a and
 * b are chart points; mark is an optional time to draw a marker at.
 */
export function overlay(a, b, { colorA = "var(--chart-line)", colorB = "var(--series-3)", mark, label = "" } = {}) {
  const W = 260, H = 64, pad = 4;
  const z = (pts) => {
    const v = pts.map((p) => p.v).filter(Number.isFinite);
    if (v.length < 2) return pts.map((p) => ({ t: p.t, v: NaN }));
    const mean = v.reduce((s, x) => s + x, 0) / v.length;
    const sd = Math.sqrt(v.reduce((s, x) => s + (x - mean) ** 2, 0) / v.length) || 1;
    return pts.map((p) => ({ t: p.t, v: (p.v - mean) / sd }));
  };
  const za = z(a), zb = z(b);
  const all = [...za, ...zb].filter((p) => Number.isFinite(p.v));
  if (all.length < 4) return `<svg viewBox="0 0 ${W} ${H}" role="img" aria-label="${label}: not enough data"></svg>`;
  const t0 = Math.min(...all.map((p) => p.t)), t1 = Math.max(...all.map((p) => p.t));
  let lo = Math.min(...all.map((p) => p.v)), hi = Math.max(...all.map((p) => p.v));
  if (lo === hi) { lo -= 1; hi += 1; }
  const x = linear(t0, t1, 0, W), y = linear(lo, hi, H - pad, pad);
  const mk = Number.isFinite(mark) && mark >= t0 && mark <= t1 ? `<line x1="${x(mark).toFixed(1)}" x2="${x(mark).toFixed(1)}" y1="0" y2="${H}" stroke="var(--chart-anomaly)" stroke-dasharray="2 3" vector-effect="non-scaling-stroke"/>` : "";
  return `<svg viewBox="0 0 ${W} ${H}" preserveAspectRatio="none" role="img" aria-label="${label}">${mk}
    <path d="${linePath(zb, x, y, (p) => p.v)}" fill="none" stroke="${colorB}" stroke-width="1.5" stroke-linejoin="round" vector-effect="non-scaling-stroke"/>
    <path d="${linePath(za, x, y, (p) => p.v)}" fill="none" stroke="${colorA}" stroke-width="1.75" stroke-linejoin="round" vector-effect="non-scaling-stroke"/></svg>`;
}
