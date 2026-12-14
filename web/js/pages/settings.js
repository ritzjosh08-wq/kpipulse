// Settings: demo mode (start/stop the built-in shop and inject incidents),
// appearance, access (API token, the name on acknowledgements) and what
// this server is running.

import { esc, stamp, relTime, compact } from "../format.js";
import { api, getToken, setToken } from "../api.js";
import { state, on, emit, load, save, now } from "../state.js";
import { icon, toast, announce } from "../ui.js";
import { navigate } from "../router.js";

const cap = (s) => s.charAt(0).toUpperCase() + s.slice(1);

export default {
  id: "settings",
  title: () => "Settings",
  crumbs: () => [{ label: "Settings" }],
  mount(el) {
    el.innerHTML = `
      <div class="page-head"><div><h1>Settings</h1><p>Demo data, appearance and access. Preferences are kept in this browser.</p></div></div>
      <div class="settings-grid">
        <section class="panel demo-card" aria-labelledby="demo-h">
          <div class="panel-head"><h2 id="demo-h">Demo mode</h2><span id="demo-state"></span></div>
          <div class="panel-body settings-section">
            <p class="muted">A built-in shop streams six KPIs (revenue, orders, conversion rate, signups, checkout errors and p95 latency) split by region, channel and device, with daily seasonality and noise. It first generates 26 hours of history so the detectors have a baseline, then runs at <span id="demo-speed">30</span>× speed.</p>
            <div class="settings-row">
              <div class="text"><b id="demo-switch-label">Demo data</b><span id="demo-sub">Checking…</span></div>
              <label class="switch"><input type="checkbox" role="switch" id="demo-switch" aria-labelledby="demo-switch-label" aria-describedby="demo-sub" disabled></label>
            </div>
            <div class="settings-row demo-trigger-row">
              <label class="field"><span>Incident to inject</span><select class="select" id="demo-scn" disabled></select></label>
              <button type="button" class="btn btn-primary" id="demo-trigger" disabled>${icon("bolt", "icon-sm")} Trigger incident</button>
            </div>
            <p class="field-hint" id="demo-scn-desc"></p>
            <div id="demo-incidents" aria-live="polite"></div>
          </div>
        </section>

        <div class="settings-section">
          <section class="panel" aria-labelledby="look-h">
            <div class="panel-head"><h2 id="look-h">Appearance</h2></div>
            <div class="panel-body">
              <div class="settings-row">
                <div class="text"><b id="theme-label">Theme</b><span>Shortcut: <kbd>t</kbd></span></div>
                <div class="segmented" role="group" aria-labelledby="theme-label">
                  <button type="button" data-theme-set="light">${icon("sun", "icon-sm")} Light</button>
                  <button type="button" data-theme-set="dark">${icon("moon", "icon-sm")} Dark</button>
                </div>
              </div>
            </div>
          </section>
          <section class="panel" aria-labelledby="access-h">
            <div class="panel-head"><h2 id="access-h">Access</h2></div>
            <div class="panel-body settings-section">
              <form id="token-form" class="settings-section" autocomplete="off">
                <label class="field"><span>API token</span>
                  <input type="password" id="token" placeholder="Only needed when the server sets -auth-token" spellcheck="false" autocomplete="off"></label>
                <p class="field-hint">Sent as <span class="mono">Authorization: Bearer …</span> on API calls and the event stream. Stored in this browser only.</p>
                <div class="row-actions"><button class="btn btn-secondary btn-sm" type="submit">Save token</button><button class="btn btn-ghost btn-sm" type="button" id="token-clear">Clear</button></div>
              </form>
              <form id="user-form" class="settings-section">
                <label class="field"><span>Your name</span><input type="text" id="user" maxlength="60" autocomplete="nickname" placeholder="dashboard"></label>
                <p class="field-hint">Shown on incidents you acknowledge or resolve.</p>
                <div class="row-actions"><button class="btn btn-secondary btn-sm" type="submit">Save name</button></div>
              </form>
            </div>
          </section>
          <section class="panel" aria-labelledby="about-h">
            <div class="panel-head"><h2 id="about-h">About this server</h2></div>
            <div class="panel-body"><dl class="kv" id="about"></dl></div>
          </section>
        </div>
      </div>`;
    const $ = (id) => el.querySelector("#" + id);
    const offs = [];
    let busy = false;

    function renderDemo() {
      const d = state.demo;
      const sw = $("demo-switch"), trig = $("demo-trigger"), scn = $("demo-scn");
      if (!d) {
        $("demo-sub").textContent = "Not available on this server.";
        $("demo-state").innerHTML = "";
        sw.disabled = trig.disabled = scn.disabled = true;
        return;
      }
      // the public demo keeps the generator on for everyone
      sw.disabled = busy || (state.publicMode && d.running);
      sw.title = state.publicMode && d.running ? "The public demo stays on" : "";
      sw.checked = d.running;
      $("demo-speed").textContent = d.speed;
      $("demo-state").innerHTML = d.warming_up ? `<span class="badge warning">Warming up</span>`
        : d.running ? `<span class="badge resolved">Running</span>` : `<span class="badge info">Off</span>`;
      $("demo-sub").textContent = d.error ? `Stopped: ${d.error}`
        : d.warming_up ? `Generating history… ${compact(d.points)} points so far`
        : d.running ? `Data clock ${d.sim_time ? stamp(Date.parse(d.sim_time)) : "–"} · ${compact(d.points)} points sent`
        : "Off. Turn it on to stream the demo shop into this server.";
      if (!scn.options.length && d.scenarios.length) {
        scn.innerHTML = d.scenarios.map((s) => `<option value="${esc(s.name)}"${s.name === "payment-outage" ? " selected" : ""}>${esc(s.title)}</option>`).join("");
      }
      const cur = d.scenarios.find((s) => s.name === scn.value);
      $("demo-scn-desc").textContent = cur ? cap(cur.description) + "." : "";
      scn.disabled = !d.running;
      trig.disabled = !d.running || d.warming_up || busy;
      const incs = (d.incidents || []).slice().reverse().slice(0, 4);
      $("demo-incidents").innerHTML = incs.length ? `<ul class="demo-list">${incs.map((i) => `
        <li><span class="badge ${i.active ? "critical" : "resolved"}">${i.active ? "Active" : "Ended"}</span>
          <span><b>${esc(i.title)}</b><span class="subtle"> · injected at ${esc(stamp(Date.parse(i.from)))}, data time</span></span></li>`).join("")}</ul>
        ${incs.some((i) => i.active) ? `<p class="field-hint">Detection usually takes about 10 seconds: follow it on the <a href="/">Overview</a> or in <a href="/incidents">Incidents</a>, then open <a href="/root-cause">Root cause</a>.</p>` : ""}` : "";
    }

    const call = (path, body) => api(path, { method: "POST", body });
    $("demo-scn").addEventListener("change", renderDemo);
    $("demo-switch").addEventListener("change", async () => {
      const d = state.demo;
      if (!d || busy) return;
      busy = true; renderDemo();
      try {
        state.demo = await call(d.running ? "/api/demo/stop" : "/api/demo/start");
        emit("demo", state.demo);
        announce(state.demo.running ? "Demo mode on." : "Demo mode off.");
      } catch (err) {
        toast({ title: "Could not change demo mode", body: err.message, tone: "error" });
      } finally {
        busy = false; renderDemo();
      }
    });
    $("demo-trigger").addEventListener("click", async () => {
      busy = true; renderDemo();
      try {
        const inc = await call("/api/demo/incident", { scenario: $("demo-scn").value });
        toast({ title: `${inc.title} injected`, body: "The detectors should open an incident within seconds.", tone: "info",
          action: { label: "Watch overview", onClick: () => navigate("/") } });
        state.demo = await api("/api/demo");
        emit("demo", state.demo);
      } catch (err) {
        const wait = err.status === 429 ? " Someone may already have one running: watch the Overview." : "";
        toast({ title: "Could not trigger the incident", body: err.message + "." + wait, tone: err.status === 429 ? "warning" : "error" });
      } finally {
        busy = false; renderDemo();
      }
    });

    function renderTheme() {
      const t = document.documentElement.dataset.theme === "light" ? "light" : "dark";
      for (const b of el.querySelectorAll("[data-theme-set]")) b.setAttribute("aria-pressed", String(b.dataset.themeSet === t));
    }
    el.addEventListener("click", (e) => {
      const b = e.target.closest("[data-theme-set]");
      if (!b) return;
      document.documentElement.dataset.theme = b.dataset.themeSet;
      try { localStorage.setItem("kp.theme", b.dataset.themeSet); } catch { /* storage disabled */ }
      emit("theme", b.dataset.themeSet);
    });

    $("token").value = getToken();
    $("token-form").addEventListener("submit", (e) => {
      e.preventDefault();
      const t = $("token").value.trim();
      setToken(t);
      toast({ title: t ? "Token saved" : "Token cleared", body: "Reconnecting with the new credentials.", tone: "success" });
      emit("auth");
    });
    $("token-clear").addEventListener("click", () => {
      $("token").value = "";
      setToken("");
      toast({ title: "Token cleared", tone: "success" });
      emit("auth");
    });
    $("user").value = load("kp.user", "");
    $("user-form").addEventListener("submit", (e) => {
      e.preventDefault();
      const name = $("user").value.trim();
      save("kp.user", name);
      toast({ title: "Name saved", body: `Acknowledgements will show “${name || "dashboard"}”.`, tone: "success" });
    });

    function renderAbout() {
      const ks = state.kpis || [];
      const newest = Math.max(0, ...ks.map((k) => (k.last ? Date.parse(k.last.ts) : 0)));
      const link = (href, label) => `<a href="${href}" data-external target="_blank" rel="noopener">${label}</a>`;
      $("about").innerHTML = [
        ["Version", esc(state.version || "–")],
        ["Metrics", ks.length ? `${ks.length}: ${esc(ks.map((k) => k.name).join(", "))}` : "–"],
        ["Bucket", `${state.bucketMs / 60000} min`],
        ["Newest data", newest ? esc(relTime(newest, now())) : "–"],
        ["Endpoints", `${link("/api/kpis", "/api/kpis")} · ${link("/metrics?format=prometheus", "/metrics")} · ${link("/healthz", "/healthz")}`],
      ].map(([k, v]) => `<dt>${esc(k)}</dt><dd>${v}</dd>`).join("");
    }

    offs.push(on("demo", renderDemo), on("theme", renderTheme), on("kpis", renderAbout), on("version", renderAbout));
    renderDemo(); renderTheme(); renderAbout();
    api("/api/demo").then((d) => { state.demo = d; emit("demo", d); }).catch(() => {});
    return { unmount() { offs.forEach((f) => f()); } };
  },
};
