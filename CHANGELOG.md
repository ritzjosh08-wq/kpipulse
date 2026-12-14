# Changelog

All notable changes to this project. The format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and versions follow [Semantic Versioning](https://semver.org/).

## [Unreleased]: public demo, AI summaries, accuracy evaluation (2026-12-14)

### Added
- **Deployable public demo**:
  - configuration from environment variables (flag > env > file > default)
  - `KPIPULSE_PUBLIC_MODE` for synthetic data only, with per-visitor and global trigger limits and a banner
  - `/healthz` and `/readyz` probes, and graceful shutdown
  - a distroless image built from the root `Dockerfile`, `render.yaml` (Render Blueprint) and `fly.toml`
  - see `docs/DEPLOY.md`
- **Incident summaries** (`internal/summarize`):
  - a template summary from computed facts, always available
  - `ClaudeSummarizer` over raw `net/http`: structured JSON output, a grounding check against the facts, retries on 429/5xx/529 and an hourly call budget
  - asynchronous with a cache keyed by facts, refreshed when the incident materially changes
  - shown on the incident and root-cause views with copy as Markdown or Slack, `GET`/`POST /api/incidents/{id}/summary`, and Slack Block Kit webhooks
- **Accuracy evaluation**:
  - `kpigen -mode=eval` writes labelled datasets
  - `kpieval` replays them through the real pipeline and scores event- and point-level P/R/F1, false alarms per 10k clean points, delay, and root-cause top-1/top-3
  - a tuning sweep on a separate split, `-with-llm` for summary grounding and cost, and optional NAB
  - writes `docs/eval/results.json` and SVG charts
  - `make eval`, `make eval-update-baseline`, and a CI job that fails if F1 or root-cause top-1 drops by more than 0.02
  - see `docs/EVALUATION.md`
- `docs/architecture.svg`, `docs/record-demo.md` and `docs/CASE_STUDY.md`.

### Changed
- The summary's primary metric is the one the root cause explains, not the first in the incident.

## [Unreleased]: dashboard redesign and demo mode (2026-12-14)

### Added
- **Dashboard rebuilt** as a single-page app from HTML, CSS and ES modules, with no build step, embedded with `go:embed`:
  - design tokens for light and dark themes, and self-hosted Inter
  - app shell with collapsible sidebar, breadcrumbs, a global time range and live/pause
  - a command palette (⌘K) and keyboard shortcuts (`g o`, `g m`, `g i`, `g r`, `g s`, `/`, `t`, `p`, `?`)
- **Overview**: KPI cards with count-up values, change vs yesterday and sparklines. Also a main chart with the expected band, anomaly markers, drag-to-zoom and a crosshair, plus active incidents and detector health.
- **Metrics**: a metric list, plus a detail view with a per-detector band picker, stats, detector cards, an anomalies table and anomalies over time.
- **Incidents**: a sortable, filterable, searchable table with keyboard navigation. Clicking a row opens a slide-over with the root cause summary, the anomaly window per metric and the lifecycle timeline. Acknowledge and resolve update optimistically and roll back on error.
- **Root cause view**:
  - a plain-English headline
  - a drill breadcrumb (All → region = EU → channel = mobile)
  - a contribution waterfall from expected to actual
  - a segment table with share-of-change bars and surprise
  - correlated signal cards with r, lead/lag and an overlay chart
- **Hand-written SVG charts**: time series, sparklines, bars and a waterfall, each with a screen-reader table.
- **Demo mode**:
  - starts with `kpipulse -demo [-demo-speed 30]` or the Settings switch
  - a synthetic shop with six KPIs (revenue, orders, conversion_rate, signups, checkout_errors and p95_latency_ms) over region × channel × device, with seasonality, noise and three scripted incidents
  - 26 hours of history are generated first, then data streams live in compressed time
  - endpoints: `GET /api/demo` and `POST /api/demo/start`, `/stop` and `/incident`; status changes also go out as `demo` SSE events
- **Settings page**: the demo switch and **Trigger incident**, theme, API token, the name shown on acknowledgements, and server info.
- **Toasts for new critical incidents**, a nav badge with the active count, and `aria-live` announcements.
- **`max_points`** on the series API, using LTTB downsampling that always keeps anomaly points.
- **KPI fields** `better` (`up`/`down`) and `yesterday`.
- **`-web-dir`** serves the dashboard from disk while developing it.
- **Consistent API errors** as `{"error":{"code","message"},"request_id"}`, with the request ID shown in the UI.
- Favicon, web manifest, Open Graph image, and README screenshots in `docs/screenshots`.
- CI smoke test: `-demo` must detect and explain a triggered incident as `region=EU / channel=mobile` within 30 s.

### Changed
- The default metrics are the six demo KPIs. `sessions` and `latency_ms` were replaced by `conversion_rate`, `signups` and `p95_latency_ms`.
- `kpigen` uses the shared `internal/demo` model, and its CSV output gains a `device` column.
- Root cause drill-down: inside the top segment, the child dimension with the highest lift is chosen, rather than the most surprising one. A mobile-only failure is attributed to channel=mobile instead of an even split over devices.
- Root cause drill-down skips child dimensions with a single value under the parent (channel=mobile inside device=android), which are implied and explain nothing.
- The root-cause waterfall steps by each segment's share of the total change, so it reconciles expected to actual for averaged metrics such as latency, too.
- Detector history defaults to 2,880 buckets (two days of 1-minute buckets).
- `/metrics` serves the dashboard to browsers and Prometheus text to everything else (`?format=prometheus` forces it).
- Alert and acknowledgement timestamps follow the data clock when data runs ahead of wall time (replays, demo mode).

### Removed
- The previous single-file dashboard (`web/static`).

## [3.0.0] - unreleased, 2026-12-13: engine restructure

The engine was rebuilt around a streaming architecture; not tagged yet.

### Added
- Sharded generic ingestion pipeline with event-time watermarks and backpressure; NDJSON fast path with a differential fuzz test.
- Four detectors (EWMA, robust z, seasonal, CUSUM) with a weighted ensemble.
- Root cause engine: contributions, Jensen–Shannon surprise, lift-gated drill-down and lagged residual correlation.
- Incident manager with rules, auto-resolve, webhooks and an async dispatcher.
- Write-ahead log with CRC32C framing, snapshots, crash recovery and retention.
- REST and resumable SSE API with middleware (request ID, logging, recover, CORS, bearer auth, rate limiting, gzip).
- Hand-written Prometheus metrics, `kpigen` load generator and live demo driver, Docker image and CI.

## [2.0.0] - 2026-12-10

### Added
- Formula language for derived KPIs, pooled event-time windows, a Holt-Winters ensemble with a calibrator and precision/recall evaluation.
- Counterfactual root cause with lift-gated drill-down.
- Incident lifecycle, WAL store, alert routing and a replayable event hub.
- HTTP API with a middleware chain, resumable SSE and an observability dashboard.

## [1.0.0] - 2026-12-10

### Added
- First release: real-time KPI anomaly detection in one standard-library Go binary.

[Unreleased]: https://github.com/ritzjosh08-wq/kpipulse/compare/v2.0.0...HEAD
[2.0.0]: https://github.com/ritzjosh08-wq/kpipulse/releases/tag/v2.0.0
