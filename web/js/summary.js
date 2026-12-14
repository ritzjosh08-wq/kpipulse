// Incident summary card: a headline, 2-4 sentences, the likely cause and
// what to check next. It renders the template summary at once and swaps in
// the AI summary when the server pushes it over SSE ("summary" events).
// Used at the top of the incident detail and of Root Cause.

import { api } from "./api.js";
import { esc, stamp } from "./format.js";
import { on } from "./state.js";
import { icon, skeletonLines, toast, announce } from "./ui.js";

const link = (id) => `${location.origin}/incidents/${encodeURIComponent(id)}`;
const sourceLabel = (s) => (s.source === "claude" ? `AI · ${s.model || "claude"}` : "Template");

/** markdown renders a summary for docs, tickets and chat tools that take Markdown. */
export function markdown(id, s) {
  const lines = [`**${s.headline}**`, "", s.narrative, "", `**Likely cause:** ${s.likely_cause}`];
  if (s.suggested_checks && s.suggested_checks.length) lines.push("", "**Check next:**", ...s.suggested_checks.map((c) => `- ${c}`));
  lines.push("", `_${sourceLabel(s)} summary · KPI Pulse [${id}](${link(id)})_`);
  return lines.join("\n");
}

/** slack renders a summary as Slack mrkdwn (pasted into a message). */
export function slack(id, s) {
  const e = (t) => String(t).replace(/&/g, "&amp;").replace(/</g, "&lt;").replace(/>/g, "&gt;");
  const lines = [`*${e(s.headline)}*`, e(s.narrative), `*Likely cause:* ${e(s.likely_cause)}`];
  if (s.suggested_checks && s.suggested_checks.length) lines.push("*Check next:*", ...s.suggested_checks.map((c) => `• ${e(c)}`));
  lines.push(`_${e(sourceLabel(s))} summary_ · <${link(id)}|Open ${e(id)} in KPI Pulse>`);
  return lines.join("\n");
}

async function copy(text) {
  try {
    await navigator.clipboard.writeText(text);
  } catch {
    const ta = document.createElement("textarea"); // insecure origins, old browsers
    ta.value = text;
    ta.setAttribute("readonly", "");
    ta.style.position = "fixed";
    ta.style.opacity = "0";
    document.body.append(ta);
    ta.select();
    const ok = document.execCommand("copy");
    ta.remove();
    if (!ok) throw new Error("the browser blocked clipboard access");
  }
}

/**
 * summaryCard returns an element that loads and shows the summary of
 * incident id. Call el.destroy() when it is discarded.
 */
export function summaryCard(id, { headingId = "sum-h-" + id } = {}) {
  const el = document.createElement("section");
  el.className = "panel sum-card";
  el.setAttribute("aria-labelledby", headingId);
  el.setAttribute("aria-busy", "true");
  let data = null, err = null, regen = false, alive = true, inflight = false;

  function draw() {
    if (!alive) return;
    if (err && !data) {
      el.innerHTML = `<div class="sum-head"><h3 class="section-title" id="${esc(headingId)}">Summary</h3></div><p class="sum-error">Summary unavailable: ${esc(err.message)}</p>`;
      el.setAttribute("aria-busy", "false");
      return;
    }
    if (!data) {
      el.innerHTML = `<div class="sum-head"><h3 class="section-title" id="${esc(headingId)}">Summary</h3><span class="skeleton sum-badge-skel"></span></div>${skeletonLines(3)}`;
      return;
    }
    const s = data.summary;
    const ai = s.source === "claude";
    const pending = data.pending || regen;
    el.setAttribute("aria-busy", String(pending));
    el.classList.toggle("is-ai", ai);
    el.innerHTML = `
      <div class="sum-head">
        <h3 class="section-title" id="${esc(headingId)}">Summary</h3>
        <span class="badge no-dot sum-badge ${ai ? "ai" : "template"}" title="${ai ? "Written by Claude from the incident facts; every number was checked against them" : "Written from the incident facts by a fixed template"}">${ai ? icon("sparkle", "icon-sm") : ""}${esc(sourceLabel(s))}</span>
        ${pending ? `<span class="sum-pending" role="status">${data.ai_enabled ? "Writing AI summary…" : "Updating…"}</span>` : ""}
        ${!pending && data.stale ? `<span class="sum-asof" title="The incident has moved on since; the summary refreshes every few minutes or when its headline changes">as of ${esc(stamp(Date.parse(s.generated_at)))}</span>` : ""}
      </div>
      <p class="sum-headline">${esc(s.headline)}</p>
      <p class="sum-narrative">${esc(s.narrative)}</p>
      <dl class="sum-cause"><dt>Likely cause</dt><dd>${esc(s.likely_cause)}</dd></dl>
      ${s.suggested_checks && s.suggested_checks.length ? `<div class="sum-checks"><div class="sum-label">Check next</div><ul>${s.suggested_checks.map((c) => `<li>${esc(c)}</li>`).join("")}</ul></div>` : ""}
      <div class="sum-actions">
        <button class="btn btn-ghost btn-sm" type="button" data-copy="md">${icon("copy", "icon-sm")}Copy as Markdown</button>
        <button class="btn btn-ghost btn-sm" type="button" data-copy="slack">${icon("copy", "icon-sm")}Copy for Slack</button>
        ${data.ai_enabled ? `<button class="btn btn-ghost btn-sm" type="button" data-regen${pending ? " disabled" : ""}>${icon("refresh", "icon-sm")}Regenerate</button>` : ""}
      </div>`;
    for (const b of el.querySelectorAll("[data-copy]")) {
      b.addEventListener("click", async () => {
        const md = b.dataset.copy === "md";
        try {
          await copy(md ? markdown(id, s) : slack(id, s));
          toast({ title: md ? "Copied as Markdown" : "Copied for Slack", body: `Summary of ${id} is on the clipboard.`, tone: "success", timeout: 3000 });
        } catch (e) {
          toast({ title: "Could not copy", body: e.message, tone: "error" });
        }
      });
    }
    el.querySelector("[data-regen]")?.addEventListener("click", regenerate);
  }

  let last = "";
  async function load() {
    try {
      data = await api(`/api/incidents/${encodeURIComponent(id)}/summary`);
      err = null;
    } catch (e) {
      err = e;
    }
    // incident updates arrive every few seconds; redraw only on a real
    // change so buttons are not replaced under the pointer
    const key = err ? `err:${err.message}` : JSON.stringify([data, regen]);
    if (key === last) return;
    last = key;
    draw();
  }

  async function regenerate() {
    regen = true;
    draw();
    try {
      await api(`/api/incidents/${encodeURIComponent(id)}/summary:regenerate`, { method: "POST" });
      announce("Writing a new AI summary.");
    } catch (e) {
      regen = false;
      draw();
      toast({ title: "Could not regenerate the summary", body: e.message, tone: e.status === 429 ? "warning" : "error" });
    }
  }

  const offs = [
    on("summary", (d) => {
      if (d.incident_id !== id || !data) return;
      const was = data.summary.source;
      data = { ...data, summary: d.summary, pending: false, stale: false };
      regen = false;
      draw();
      if (d.summary.source === "claude" && was !== "claude") announce("AI summary ready.");
    }),
    // incident changes update the template text or the "as of" note; the
    // GET is cheap and never waits on the model
    on("incidents", () => { if (data && !regen && !inflight) { inflight = true; load().finally(() => { inflight = false; }); } }),
  ];
  el.destroy = () => { alive = false; offs.forEach((off) => off()); };
  draw();
  load();
  return el;
}
