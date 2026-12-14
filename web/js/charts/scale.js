// Scales, ticks and SVG path builders shared by the charts.

import { clock, day } from "../format.js";

/** linear maps [d0, d1] onto [r0, r1]. */
export function linear(d0, d1, r0, r1) {
  const k = d1 === d0 ? 0 : (r1 - r0) / (d1 - d0);
  const f = (v) => r0 + (v - d0) * k;
  f.invert = (r) => (k === 0 ? d0 : d0 + (r - r0) / k);
  return f;
}

/** niceStep rounds a raw step up to 1, 2 or 5 × 10^n. */
export function niceStep(raw) {
  if (!(raw > 0)) return 1;
  const p = Math.pow(10, Math.floor(Math.log10(raw)));
  const m = raw / p;
  return (m <= 1 ? 1 : m <= 2 ? 2 : m <= 5 ? 5 : 10) * p;
}

/**
 * niceTicks returns about count ticks covering [min, max] at a 1/2/5 step,
 * and the domain widened to the outer ticks.
 */
export function niceTicks(min, max, count = 5) {
  if (!Number.isFinite(min) || !Number.isFinite(max)) return { ticks: [0, 1], min: 0, max: 1, step: 1 };
  if (min === max) {
    const pad = Math.abs(min) * 0.1 || 1;
    min -= pad;
    max += pad;
  }
  const step = niceStep((max - min) / Math.max(1, count));
  const lo = Math.floor(min / step) * step;
  const hi = Math.ceil(max / step) * step;
  const ticks = [];
  for (let v = lo; v <= hi + step / 2; v += step) ticks.push(Math.abs(v) < step / 1e6 ? 0 : +v.toPrecision(12));
  return { ticks, min: lo, max: hi, step };
}

const MIN = 6e4, HOUR = 3.6e6, DAY = 8.64e7;
const TIME_STEPS = [MIN, 2 * MIN, 5 * MIN, 10 * MIN, 15 * MIN, 30 * MIN, HOUR, 2 * HOUR, 3 * HOUR, 6 * HOUR, 12 * HOUR, DAY, 2 * DAY, 7 * DAY];

/**
 * timeTicks picks round local times between from and to, about one per
 * minPx pixels, labelled "14:00", or with the date at midnight and for
 * day steps.
 */
export function timeTicks(from, to, width, minPx = 96) {
  const span = to - from;
  const want = Math.max(2, Math.floor(width / minPx));
  const step = TIME_STEPS.find((s) => span / s <= want) || TIME_STEPS[TIME_STEPS.length - 1];
  const tz = new Date(from).getTimezoneOffset() * MIN;
  let t = Math.ceil((from - tz) / step) * step + tz;
  if (step >= DAY) {
    const d = new Date(from);
    d.setHours(0, 0, 0, 0);
    t = d.getTime();
    while (t < from) t += step;
  }
  const out = [];
  for (; t <= to; t += step) {
    const d = new Date(t);
    const midnight = d.getHours() === 0 && d.getMinutes() === 0;
    out.push({ t, label: step >= DAY || midnight ? day(t) : clock(t), major: midnight });
  }
  return out;
}

/** linePath draws a polyline through points, breaking at gaps (y not finite). */
export function linePath(pts, x, y, get) {
  let d = "", pen = false;
  for (const p of pts) {
    const v = get(p);
    if (!Number.isFinite(v)) { pen = false; continue; }
    d += (pen ? "L" : "M") + x(p.t).toFixed(1) + " " + y(v).toFixed(1);
    pen = true;
  }
  return d;
}

/** bandPath draws closed areas between lo(p) and hi(p) for each run without gaps. */
export function bandPath(pts, x, y, lo, hi) {
  let d = "";
  let run = [];
  const flush = () => {
    if (run.length > 1) {
      d += "M" + run.map((p) => x(p.t).toFixed(1) + " " + y(hi(p)).toFixed(1)).join("L");
      d += "L" + run.slice().reverse().map((p) => x(p.t).toFixed(1) + " " + y(lo(p)).toFixed(1)).join("L") + "Z";
    }
    run = [];
  };
  for (const p of pts) {
    if (Number.isFinite(lo(p)) && Number.isFinite(hi(p))) run.push(p);
    else flush();
  }
  flush();
  return d;
}

/** areaPath fills from the line down to y0. */
export function areaPath(pts, x, y, get, y0) {
  let d = "";
  let run = [];
  const flush = () => {
    if (run.length > 1) {
      d += "M" + x(run[0].t).toFixed(1) + " " + y0.toFixed(1);
      d += "L" + run.map((p) => x(p.t).toFixed(1) + " " + y(get(p)).toFixed(1)).join("L");
      d += "L" + x(run[run.length - 1].t).toFixed(1) + " " + y0.toFixed(1) + "Z";
    }
    run = [];
  };
  for (const p of pts) {
    if (Number.isFinite(get(p))) run.push(p);
    else flush();
  }
  flush();
  return d;
}

/** nearest returns the index of the point closest to t (points sorted by t). */
export function nearest(pts, t) {
  let lo = 0, hi = pts.length - 1;
  if (hi < 0) return -1;
  while (lo < hi) {
    const mid = (lo + hi) >> 1;
    if (pts[mid].t < t) lo = mid + 1;
    else hi = mid;
  }
  if (lo > 0 && Math.abs(pts[lo - 1].t - t) <= Math.abs(pts[lo].t - t)) return lo - 1;
  return lo;
}

/** toPoints converts API series points into chart points. */
export function toPoints(apiPoints) {
  const n = (v) => (typeof v === "number" && Number.isFinite(v) ? v : NaN);
  return (apiPoints || []).map((p) => ({ t: Date.parse(p.ts), v: n(p.value), e: n(p.expected), lo: n(p.lower), hi: n(p.upper), a: !!p.anomaly }));
}
