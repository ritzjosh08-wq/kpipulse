// Root Cause page (placeholder until its step lands).
import { emptyState } from "../ui.js";

export default {
  id: "rootcause",
  title: () => "Root Cause",
  crumbs: () => [{ label: "Root Cause" }],
  mount(el) {
    el.innerHTML = `<div class="page-head"><div><h1>Root Cause</h1><p>Coming up next.</p></div></div><div class="panel">${emptyState("Nothing here yet", "This page is being built.")}</div>`;
    return {};
  },
};
