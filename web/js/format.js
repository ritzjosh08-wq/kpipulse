// Formatting helpers: numbers with units, deltas, times. Pure functions.

const nf = (min, max) => new Intl.NumberFormat("en-US", { minimumFractionDigits: min, maximumFractionDigits: max });
const F0 = nf(0, 0), F1 = nf(0, 1), F2 = nf(0, 2), F1x = nf(1, 1);

/** HTML-escape a value for use in templates. */
export function esc(v) {
  return String(v ?? "").replace(/[&<>"']/g, (c) => ({ "&": "&amp;", "<": "&lt;", ">": "&gt;", '"': "&quot;", "'": "&#39;" })[c]);
}

/** isNum reports a finite number (the API sends null for "no data"). */
export const isNum = (v) => typeof v === "number" && Number.isFinite(v);

/** compact formats 12400 as "12.4k", 1.2e6 as "1.2M". */
export function compact(v) {
  if (!isNum(v)) return "—";
  const a = Math.abs(v);
  if (a >= 1e9) return F1.format(v / 1e9) + "B";
  if (a >= 1e6) return F1.format(v / 1e6) + "M";
  if (a >= 1e4) return F1.format(v / 1e3) + "k";
  if (a >= 100) return F0.format(v);
  if (a >= 10) return F1.format(v);
  return F2.format(v);
}

/** full formats with grouping and sensible precision. */
export function full(v) {
  if (!isNum(v)) return "—";
  const a = Math.abs(v);
  return a >= 1000 ? F0.format(v) : a >= 10 ? F1.format(v) : F2.format(v);
}

/** Splits a value into a prefix, number and suffix for a unit. */
export function parts(v, unit, compactNum = true) {
  const n = compactNum ? compact(v) : full(v);
  if (!isNum(v)) return { pre: "", num: "—", suf: "" };
  switch (unit) {
    case "$": return { pre: v < 0 ? "−$" : "$", num: n.replace("-", ""), suf: "" };
    case "%": return { pre: "", num: isNum(v) ? F2.format(v) : n, suf: "%" };
    case "ms": return { pre: "", num: Math.abs(v) >= 1e4 ? n : F0.format(v), suf: " ms" };
    case "": case undefined: case null: return { pre: "", num: n, suf: "" };
    default: return { pre: "", num: n, suf: " " + unit };
  }
}

/** value formats a metric value with its unit, e.g. "$1.2M", "3.12%". */
export function value(v, unit, compactNum = true) {
  const p = parts(v, unit, compactNum);
  return p.pre + p.num + p.suf;
}

/** pct formats a ratio as a signed percentage: 0.123 → "+12.3%". */
export function pct(r, digits = 1) {
  if (!isNum(r)) return "—";
  const s = (Math.abs(r) * 100).toFixed(digits);
  if (Number(s) === 0) return "0%";
  return (r > 0 ? "+" : "−") + s + "%";
}

/** share formats a ratio as an unsigned percentage: 0.784 → "78%". */
export function share(r) {
  if (!isNum(r)) return "—";
  const p = r * 100;
  return (Math.abs(p) >= 10 ? Math.round(p) : p.toFixed(1)) + "%";
}

/** relTime formats ts relative to now: "just now", "4 min ago", "2 h ago". */
export function relTime(ts, now) {
  const t = typeof ts === "number" ? ts : Date.parse(ts);
  if (!isNum(t)) return "";
  const s = Math.round((now - t) / 1000);
  const ahead = s < 0;
  const a = Math.abs(s);
  let out;
  if (a < 45) return "just now";
  if (a < 3600) out = Math.round(a / 60) + " min";
  else if (a < 86400) out = Math.round(a / 3600) + " h";
  else out = Math.round(a / 86400) + " d";
  return ahead ? "in " + out : out + " ago";
}

/** duration formats milliseconds: "45 s", "25 min", "1 h 5 min", "2 d 3 h". */
export function duration(ms) {
  if (!isNum(ms) || ms < 0) return "—";
  const m = Math.round(ms / 60000);
  if (ms < 60000) return Math.round(ms / 1000) + " s";
  if (m < 60) return m + " min";
  if (m < 1440) return Math.floor(m / 60) + " h" + (m % 60 ? " " + (m % 60) + " min" : "");
  return Math.floor(m / 1440) + " d" + (Math.floor(m / 60) % 24 ? " " + (Math.floor(m / 60) % 24) + " h" : "");
}

const two = (n) => String(n).padStart(2, "0");
const MONTHS = ["Jan", "Feb", "Mar", "Apr", "May", "Jun", "Jul", "Aug", "Sep", "Oct", "Nov", "Dec"];

/** clock formats a time as "14:05" (or "14:05:30" with seconds). */
export function clock(t, seconds = false) {
  const d = new Date(t);
  return two(d.getHours()) + ":" + two(d.getMinutes()) + (seconds ? ":" + two(d.getSeconds()) : "");
}

/** day formats a date as "14 Dec". */
export function day(t) {
  const d = new Date(t);
  return d.getDate() + " " + MONTHS[d.getMonth()];
}

/** stamp formats a full timestamp: "14 Dec, 14:05". */
export function stamp(t) {
  return day(t) + ", " + clock(t);
}

/** humanize turns a metric name into a title: "p95_latency_ms" → "P95 latency". */
export function humanize(name) {
  const s = String(name).replace(/_(ms|pct)$/, "").replace(/_/g, " ");
  return s.charAt(0).toUpperCase() + s.slice(1);
}

/** segLabel renders a dimension path: "region = EU, channel = mobile". */
export function segLabel(path, sep = ", ") {
  if (!path || !path.length) return "all traffic";
  return path.map((d) => `${d.name} = ${d.value}`).join(sep);
}

/** segTags renders a dimension path as tags (HTML). */
export function segTags(path) {
  if (!path || !path.length) return `<span class="seg-tag">all</span>`;
  return path.map((d) => `<span class="seg-tag"><b>${esc(d.name)}=</b>${esc(d.value)}</span>`).join(" ");
}

/** parseDuration parses "15m", "6h", "7d" into milliseconds. */
export function parseDuration(s) {
  const m = /^(\d+(?:\.\d+)?)(ms|s|m|h|d)$/.exec(String(s).trim());
  if (!m) return NaN;
  return Number(m[1]) * { ms: 1, s: 1e3, m: 6e4, h: 3.6e6, d: 8.64e7 }[m[2]];
}

/** Go durations from the API ("1m0s", "10s") to milliseconds. */
export function goDuration(s) {
  let ms = 0, ok = false;
  for (const [, n, u] of String(s).matchAll(/(\d+(?:\.\d+)?)(ns|us|µs|ms|s|m|h)/g)) {
    ok = true;
    ms += Number(n) * { ns: 1e-6, us: 1e-3, "µs": 1e-3, ms: 1, s: 1e3, m: 6e4, h: 3.6e6 }[u];
  }
  return ok ? ms : NaN;
}
