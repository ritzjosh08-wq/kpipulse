// Fallback page for unknown client-side routes.
import { esc } from "../format.js";
import { emptyState } from "../ui.js";

export default {
  id: "notfound",
  title: () => "Not found",
  crumbs: () => [{ label: "Not found" }],
  mount(el, { path }) {
    el.innerHTML = `<div class="panel">${emptyState("Page not found", `There is nothing at <span class="mono">${esc(path)}</span>. <a href="/">Back to the overview</a>.`, "search")}</div>`;
    return {};
  },
};
