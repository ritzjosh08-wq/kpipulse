// Overview page (placeholder until its step lands).
import { emptyState } from "../ui.js";

export default {
  id: "overview",
  title: () => "Overview",
  crumbs: () => [{ label: "Overview" }],
  mount(el) {
    el.innerHTML = `<div class="page-head"><div><h1>Overview</h1><p>Coming up next.</p></div></div><div class="panel">${emptyState("Nothing here yet", "This page is being built.")}</div>`;
    return {};
  },
};
