// Metrics page (placeholder until its step lands).
import { emptyState } from "../ui.js";

export default {
  id: "metrics",
  title: () => "Metrics",
  crumbs: () => [{ label: "Metrics" }],
  mount(el) {
    el.innerHTML = `<div class="page-head"><div><h1>Metrics</h1><p>Coming up next.</p></div></div><div class="panel">${emptyState("Nothing here yet", "This page is being built.")}</div>`;
    return {};
  },
};
