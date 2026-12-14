// Command palette (Ctrl/⌘+K): fuzzy search over pages, metrics, incidents
// and actions. Arrow keys move, Enter opens, Esc closes.

import { esc, humanize } from "./format.js";
import { state } from "./state.js";
import { navigate } from "./router.js";
import { icon } from "./ui.js";

let dialog, input, list;
let items = [];
let results = [];
let sel = 0;
let actions = {};

/**
 * fuzzy scores how well query matches text as a subsequence: consecutive
 * characters and word starts score higher. Returns null when it does not
 * match, else { score, hits } with the matched character positions.
 */
export function fuzzy(query, text) {
  const q = query.toLowerCase().replace(/\s+/g, "");
  if (!q) return { score: 0, hits: [] };
  const t = text.toLowerCase();
  let ti = 0, score = 0, prev = -2;
  const hits = [];
  for (const ch of q) {
    const i = t.indexOf(ch, ti);
    if (i < 0) return null;
    let s = 1;
    if (i === prev + 1) s += 4;
    if (i === 0 || /[\s_\-/=.]/.test(t[i - 1])) s += 3;
    score += s - Math.min(3, (i - ti) * 0.1);
    hits.push(i);
    prev = i;
    ti = i + 1;
  }
  if (t.startsWith(q)) score += 6;
  return { score: score - t.length * 0.01, hits };
}

function highlight(text, hits) {
  if (!hits || !hits.length) return esc(text);
  const set = new Set(hits);
  let out = "";
  for (let i = 0; i < text.length; i++) out += set.has(i) ? `<mark>${esc(text[i])}</mark>` : esc(text[i]);
  return out;
}

function build() {
  const pages = [
    { group: "Pages", label: "Overview", hint: "g o", icon: "overview", run: () => navigate("/") },
    { group: "Pages", label: "Metrics", hint: "g m", icon: "metrics", run: () => navigate("/metrics") },
    { group: "Pages", label: "Incidents", hint: "g i", icon: "incidents", run: () => navigate("/incidents") },
    { group: "Pages", label: "Root Cause", hint: "g r", icon: "rootcause", run: () => navigate("/root-cause") },
    { group: "Pages", label: "Settings", hint: "g s", icon: "settings", run: () => navigate("/settings") },
  ];
  const metrics = state.kpis.map((k) => ({
    group: "Metrics", label: k.name, sub: k.description || humanize(k.name), icon: "metrics",
    run: () => navigate("/metrics/" + encodeURIComponent(k.name)),
  }));
  const incidents = state.incidents.slice(0, 200).map((i) => ({
    group: "Incidents",
    label: `${i.id} · ${(i.root_cause && i.root_cause.summary ? i.root_cause.summary.split(". ")[0] : i.metrics.join(", "))}`,
    hint: i.state, icon: "incidents",
    run: () => navigate("/incidents/" + encodeURIComponent(i.id)),
  }));
  const acts = [
    { group: "Actions", label: "Toggle theme", hint: "t", icon: "sun", run: () => actions.toggleTheme && actions.toggleTheme() },
    { group: "Actions", label: state.live ? "Pause live updates" : "Resume live updates", hint: "p", icon: "pause", run: () => actions.toggleLive && actions.toggleLive() },
    { group: "Actions", label: "Keyboard shortcuts", hint: "?", icon: "keyboard", run: () => actions.help && actions.help() },
  ];
  if (state.demo && state.demo.running) {
    acts.push({ group: "Actions", label: "Trigger demo incident (EU mobile payment failure)", icon: "bolt", run: () => actions.triggerDemo && actions.triggerDemo() });
  } else if (state.demo) {
    acts.push({ group: "Actions", label: "Start demo mode", icon: "bolt", run: () => actions.startDemo && actions.startDemo() });
  }
  items = [...pages, ...metrics, ...incidents, ...acts];
}

function search(q) {
  if (!q.trim()) {
    results = items.filter((i) => i.group !== "Incidents" || items.indexOf(i) < items.findIndex((x) => x.group === "Incidents") + 5).map((it) => ({ it, hits: [] }));
    return;
  }
  results = [];
  for (const it of items) {
    const m = fuzzy(q, it.label) || (it.sub && fuzzy(q, it.sub));
    if (m) results.push({ it, hits: fuzzy(q, it.label) ? m.hits : [], score: m.score + (it.group === "Pages" ? 2 : 0) });
  }
  results.sort((a, b) => b.score - a.score);
  results = results.slice(0, 50);
}

function paint() {
  if (!results.length) {
    list.innerHTML = `<li class="palette-empty" role="presentation">No results. Try a metric name like “revenue”.</li>`;
    input.removeAttribute("aria-activedescendant");
    return;
  }
  let html = "";
  let group = "";
  const grouped = !input.value.trim();
  results.forEach((r, i) => {
    if (grouped && r.it.group !== group) {
      group = r.it.group;
      html += `<li class="palette-group" role="presentation">${esc(group)}</li>`;
    }
    html += `<li class="palette-item" id="pal-${i}" role="option" aria-selected="${i === sel}" data-i="${i}">
      ${icon(r.it.icon)}<span class="label">${highlight(r.it.label, r.hits)}</span>
      <span class="hint">${esc(r.it.hint || (grouped ? "" : r.it.group))}</span></li>`;
  });
  list.innerHTML = html;
  input.setAttribute("aria-activedescendant", "pal-" + sel);
  const s = list.querySelector('[aria-selected="true"]');
  if (s) s.scrollIntoView({ block: "nearest" });
}

function choose(i) {
  const r = results[i];
  if (!r) return;
  dialog.close();
  r.it.run();
}

export function openPalette() {
  if (dialog.open) return;
  build();
  input.value = "";
  sel = 0;
  search("");
  paint();
  dialog.showModal();
  input.focus();
}

export function initPalette(acts) {
  actions = acts;
  dialog = document.getElementById("palette");
  input = document.getElementById("palette-input");
  list = document.getElementById("palette-list");
  document.getElementById("palette-btn").addEventListener("click", openPalette);
  if (!/Mac|iPhone|iPad/.test(navigator.platform || navigator.userAgent)) document.getElementById("palette-kbd").textContent = "Ctrl K";
  input.addEventListener("input", () => { sel = 0; search(input.value); paint(); });
  input.addEventListener("keydown", (e) => {
    if (e.key === "ArrowDown") { e.preventDefault(); sel = Math.min(results.length - 1, sel + 1); paint(); }
    else if (e.key === "ArrowUp") { e.preventDefault(); sel = Math.max(0, sel - 1); paint(); }
    else if (e.key === "Enter") { e.preventDefault(); choose(sel); }
  });
  list.addEventListener("click", (e) => {
    const li = e.target.closest("[data-i]");
    if (li) choose(Number(li.dataset.i));
  });
  list.addEventListener("mousemove", (e) => {
    const li = e.target.closest("[data-i]");
    if (li && Number(li.dataset.i) !== sel) { sel = Number(li.dataset.i); for (const x of list.querySelectorAll("[aria-selected]")) x.setAttribute("aria-selected", String(Number(x.dataset.i) === sel)); input.setAttribute("aria-activedescendant", "pal-" + sel); }
  });
  dialog.addEventListener("click", (e) => { if (e.target === dialog) dialog.close(); });
}
