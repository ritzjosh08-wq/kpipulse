# Case study: KPI Pulse

**Problem.** A business KPI such as revenue, orders or checkout errors breaks. Dashboards show *that* it moved. On-call then spends the first half hour slicing by region, channel and device to find *where*, and checking other charts for *what moved with it*.

**Goal.** One Go binary, standard library only, that:
- detects the break within a minute or two
- names the responsible segment
- writes a summary someone can paste into Slack
- has published, reproducible accuracy numbers instead of a claim

## What was built

| Part | Approach | Result |
|---|---|---|
| Ingest and detection | Sharded pipeline with event-time buckets. Four detectors (EWMA, robust z, seasonal decomposition, CUSUM) and a weighted vote. | 2.0M points/s with 0 drops; detection latency p99 3.05 ms (M5 Pro, `make loadtest`). |
| Root cause | Segment contributions, Jensen–Shannon surprise to rank dimensions, a drill-down that only follows concentrating segments, and lagged correlation of residuals. | 9.2 µs per analysis. Top-1 segment correct 84.2% on labelled data (top-3 89.5%). |
| Incidents | Cross-metric grouping, lifecycle, webhooks with retry, Slack blocks. | One outage across 5 KPIs is one incident. |
| Summaries | A template that is always available, plus Claude over raw `net/http` with structured output. A grounding check rejects any number, time or segment not in the facts. Cached, with an hourly budget. | Never blocks the alert; falls back to the template on any failure. |
| Evaluation | 24 labelled datasets replayed through the production pipeline. Event-level scoring, a tune/test split by seed, and a CI regression gate. | Ensemble event P 0.964, R 0.638, F1 0.767; median delay 1 min. |
| Delivery | 25 MB distroless image, Render Blueprint and Fly config, public demo mode with per-visitor limits. | Deployable with a few clicks; no database. |

## Decisions worth explaining

- **Event-level scoring, not point-level.** One alarm at the start of a 3-hour level shift is the right behaviour. Point-level F1 scores that same behaviour around 0.1, so it is reported but not optimised.
- **Precision over recall in the shipped settings.**
  - Tuning for F1 alone on the tune split reaches 0.856 F1 on test.
  - The cost is 66 false-alarm events instead of 3, mostly weekend and holiday level changes.
  - The shipped settings stay. The gap is documented: gradual drifts are caught 0 of 16, the main thing to improve next.
- **The LLM is optional and checked.** Alerts are built from computed facts. Claude only rewrites them, and the grounding check stops it from adding numbers.
  - The template is good enough to ship alone: in the eval, its drill-down text names the true segment as often as the incident's root cause does.
- **Standard library only.** HTTP, JSON, SSE, Prometheus text format, the WAL, SVG charts and the Claude client are all hand-written. `go.mod` has no `require` lines, and CI enforces that.

## What's next

- A slow-change detector (CUSUM on seasonally adjusted residuals with a calendar baseline), judged by `make eval`.
- "No data" alerts separated from drops: all 8 test-set data gaps currently alarm as drops.
- Per-team routing, silences and maintenance windows.
