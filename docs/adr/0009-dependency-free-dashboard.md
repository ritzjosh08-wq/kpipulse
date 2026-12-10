# ADR 0009: Dependency-free observability dashboard

- Status: accepted
- Step: 9

## Context

Operators need a live view: health of every KPI, incidents with their root
cause, and the controls to acknowledge or label them. The binary must stay
self-contained (embedded assets, no CDN, no build toolchain), and the UI
must meet WCAG AA and work on a phone during an on-call page.

## Decision

- **Vanilla HTML/CSS/JS** in `web/static`, embedded with `go:embed`. No
  framework, bundler or chart library; the whole UI is ~1.4k lines.
- **Design tokens** (CSS custom properties) for type scale, spacing,
  radii and two colour themes. Text tokens are chosen for ≥4.5:1 contrast
  in both themes. The theme follows `prefers-color-scheme` until the user
  picks one, which is saved in `localStorage`. A tiny inline script applies
  it before first paint to avoid a flash.
- **One model, one render loop.** The initial JSON load fills an in-memory
  model; SSE `bucket`/`incident` messages update it; every change calls
  `schedule()`, which coalesces into one `requestAnimationFrame`. Pausing
  holds messages and applies them on resume, so pausing never loses data.
- **Own SSE reconnect** with capped exponential backoff and jitter instead
  of `EventSource`'s fixed retry. It passes `last_event_id` so the server
  replays the gap; a `reset` event triggers a full reload.
- **Hand-rolled SVG charts**: expected band, dashed forecast, actual line
  with gaps for NaN ("no data"), severity-coloured anomaly markers,
  incident shading, crosshair tooltip, drag-to-zoom (double-click or Esc
  resets) and keyboard cursor (←/→, Shift for 10). Each chart has an
  `aria-label` summary.
- **Incident drawer** (`role=dialog`, focus trap, Esc, focus restore):
  facts, a chart around the incident, the drill path, explanatory-power
  bars (`role=meter`), a live breakdown of the latest bucket by the cause
  dimension, timeline, notes, and Ack / true positive / false positive
  buttons wired to the API.
- **Navigation**: hash routes (`#/incidents/INC-0003` is deep-linkable),
  left nav that becomes a bottom bar under 860 px, a Ctrl/⌘+K command
  palette (ARIA combobox/listbox), and single-key shortcuts (1–4, P, T, /).
- **States**: skeletons while loading, empty states with guidance, error
  states with retry, toasts for new, escalated and resolved incidents
  (`aria-live`), and `prefers-reduced-motion` support.

## Consequences

- No supply chain and no build step: `go build` produces the whole product.
- Charts re-render fully per bucket. That is cheap at 1,440 points × 6 KPIs
  but would need canvas or incremental updates for hundreds of KPIs.
- Without a component framework, render functions must take care to
  preserve user input (the drawer keeps a half-typed note across live
  re-renders).
