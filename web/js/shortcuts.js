// Keyboard shortcuts: "g o" style sequences, "/" search, "?" help, plus
// single keys. Ignored while typing in a field or with a dialog open.

const sequences = new Map();
const singles = new Map();
let pending = "";
let pendingTimer = 0;

function typing(e) {
  const t = e.target;
  return t && (t.isContentEditable || /^(INPUT|TEXTAREA|SELECT)$/.test(t.tagName));
}

/** bind registers a shortcut: "g o" (sequence) or "/" (single key). */
export function bind(keys, fn) {
  const parts = keys.split(" ");
  if (parts.length === 2) sequences.set(keys, fn);
  else singles.set(keys, fn);
}

export function initShortcuts({ palette }) {
  document.addEventListener("keydown", (e) => {
    if ((e.metaKey || e.ctrlKey) && e.key.toLowerCase() === "k") {
      e.preventDefault();
      palette();
      return;
    }
    if (e.metaKey || e.ctrlKey || e.altKey || typing(e) || document.querySelector("dialog[open]")) return;
    // Shift+/ is "?" on US layouts; some synthetic or IME events leave key empty
    const k = e.key || (e.code === "Slash" ? (e.shiftKey ? "?" : "/") : "");
    if (pending) {
      const fn = sequences.get(pending + " " + k);
      pending = "";
      clearTimeout(pendingTimer);
      if (fn) { e.preventDefault(); fn(); }
      return;
    }
    if ([...sequences.keys()].some((s) => s.startsWith(k + " "))) {
      pending = k;
      pendingTimer = setTimeout(() => { pending = ""; }, 1200);
      return;
    }
    const fn = singles.get(k);
    if (fn) { e.preventDefault(); fn(e); }
  });
}
