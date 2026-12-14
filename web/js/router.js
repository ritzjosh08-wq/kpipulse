// Client-side router on the History API. Each page has a real URL
// (/metrics/revenue, /incidents/INC-0042); the Go server answers every
// such path with index.html.
//
// A page module exports default { id, title(params), crumbs(params),
// mount(el, params) }; mount returns { unmount(), update?(params) } where
// update returns true if it handled a route change in place (for example
// opening an incident over the incidents table).

import { esc } from "./format.js";
import overview from "./pages/overview.js";
import metrics from "./pages/metrics.js";
import incidents from "./pages/incidents.js";
import rootcause from "./pages/rootcause.js";
import settings from "./pages/settings.js";
import notFound from "./pages/notfound.js";

const routes = [
  [/^\/$/, overview, () => ({})],
  [/^\/overview\/?$/, overview, () => ({})],
  [/^\/metrics\/?$/, metrics, () => ({})],
  [/^\/metrics\/([^/]+)\/?$/, metrics, (m) => ({ name: decodeURIComponent(m[1]) })],
  [/^\/incidents\/?$/, incidents, () => ({})],
  [/^\/incidents\/([^/]+)\/?$/, incidents, (m) => ({ id: decodeURIComponent(m[1]) })],
  [/^\/root-cause\/?$/, rootcause, () => ({})],
  [/^\/root-cause\/([^/]+)\/?$/, rootcause, (m) => ({ id: decodeURIComponent(m[1]) })],
  [/^\/settings\/?$/, settings, () => ({})],
];

let current = null; // { page, view, params }
const main = () => document.getElementById("main");

function match(path) {
  for (const [re, page, params] of routes) {
    const m = re.exec(path);
    if (m) return { page, params: params(m) };
  }
  return { page: notFound, params: { path } };
}

function setChrome(page, params) {
  const title = page.title(params);
  document.title = title ? `${title} · KPI Pulse` : "KPI Pulse";
  for (const a of document.querySelectorAll("[data-nav]")) {
    if (a.dataset.nav === page.id) a.setAttribute("aria-current", "page");
    else a.removeAttribute("aria-current");
  }
  const crumbs = page.crumbs ? page.crumbs(params) : [{ label: title }];
  document.getElementById("breadcrumb").innerHTML = `<ol>${crumbs
    .map((c, i) => (i === crumbs.length - 1 ? `<li><span aria-current="page">${esc(c.label)}</span></li>` : `<li><a href="${esc(c.href)}">${esc(c.label)}</a></li>`))
    .join("")}</ol>`;
}

/** render shows the page for the current URL. */
export function render({ focus = true } = {}) {
  const path = location.pathname;
  const { page, params } = match(path);
  if (current && current.page === page && current.view.update && current.view.update(params)) {
    current.params = params;
    setChrome(page, params);
    return;
  }
  if (current && current.view.unmount) current.view.unmount();
  const el = main();
  el.innerHTML = "";
  el.scrollTop = 0;
  window.scrollTo(0, 0);
  const view = page.mount(el, params) || {};
  current = { page, view, params };
  setChrome(page, params);
  if (focus) el.focus({ preventScroll: true });
}

/** navigate goes to a path, adding a history entry unless replace is set. */
export function navigate(path, { replace = false } = {}) {
  if (path === location.pathname + location.search) return;
  if (replace) history.replaceState(null, "", path);
  else history.pushState(null, "", path);
  render();
}

/** refreshTitle updates the title and breadcrumb (e.g. once data loaded). */
export function refreshChrome() {
  if (current) setChrome(current.page, current.params);
}

export function startRouter() {
  window.addEventListener("popstate", () => render());
  document.addEventListener("click", (e) => {
    if (e.defaultPrevented || e.button !== 0 || e.metaKey || e.ctrlKey || e.shiftKey || e.altKey) return;
    const a = e.target.closest("a[href]");
    if (!a || a.target || a.hasAttribute("download") || a.dataset.external !== undefined) return;
    const url = new URL(a.href, location.href);
    if (url.origin !== location.origin || url.pathname.startsWith("/api/") || url.pathname.startsWith("/debug/") || url.pathname.startsWith("/assets/")) return;
    if (url.pathname === "/metrics" && url.search.includes("format=prometheus")) return;
    e.preventDefault();
    if (url.hash && url.pathname === location.pathname) {
      // in-page link (the skip link): move focus, keep the URL clean
      const target = document.getElementById(url.hash.slice(1));
      if (target) target.focus();
      return;
    }
    navigate(url.pathname + url.search);
  });
  render({ focus: false });
}
