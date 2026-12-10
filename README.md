# KPI Pulse

[![ci](https://github.com/ritzjosh08-wq/kpipulse/actions/workflows/ci.yml/badge.svg)](https://github.com/ritzjosh08-wq/kpipulse/actions/workflows/ci.yml)
![Go](https://img.shields.io/badge/go-1.22%2B-00ADD8?logo=go)
![dependencies](https://img.shields.io/badge/dependencies-0-success)
![coverage](https://img.shields.io/badge/coverage-88.7%25-brightgreen)
[![license](https://img.shields.io/badge/license-MIT-blue)](LICENSE)

**Real-time KPI anomaly detection and root-cause analysis in one Go binary, using only the standard library.**

KPI Pulse watches business metrics (sessions, orders, revenue, conversion, latency) as events stream in. It learns what "normal" looks like for every minute of the day. When a KPI breaks, it opens an incident and tells you *why* in segment terms. For example: *"checkout latency spiked: **region=eu** explains all of it, and within EU it is **device=ios** and **device=android**."* It ships with a live dashboard, a JSON/SSE API, a write-ahead log, alert routing, and an offline replay tool that produces stakeholder reports.

![Overview during an Android payment outage](docs/screenshot-overview.png)

| Incident drawer: drill path, explanatory power, actions | KPI explorer: expected band, anomalies, incident shading |
|---|---|
| ![Incident drawer](docs/screenshot-incident.png) | ![KPI chart](docs/screenshot-kpi.jpg) |

```bash
make demo   # build, then open http://localhost:8080 (simulated traffic with 3 scripted incidents)
```

## Features

| Area | What it does |
|---|---|
| **KPI formulas** | `100 * sum(orders) / sum(sessions)`. A hand-written lexer and recursive-descent parser with constant folding and position-aware errors. Division by zero gives NaN, and NaN means "no data" everywhere, through to `null` in JSON. |
| **Event-time windows** | Tumbling windows with a watermark and allowed lateness. Late events are counted, gaps are filled, and windows are recycled through a `sync.Pool`. Windows also hold two-dimensional cells (`region × device`) for drill-down. |
| **Detection** | A voting ensemble (2 of 3): **Holt-Winters** with daily seasonality, **quickselect MAD**, and **CUSUM**. Includes direction filters, warmup and baseline protection, re-baselining after a sustained shift, and confidence and impact-aware severity. |
| **Feedback calibration** | Marking an incident a false positive raises that KPI's threshold by 10%; a true positive lowers it by 3%, bounded to 0.8–2×. Calibration is persisted. |
| **Root cause** | A counterfactual **Adtributor** that works for ratios. It reports explanatory power and JS-divergence surprise, then drills one level into the top segment, gated by normalised lift. |
| **Incidents** | Lifecycle open → acknowledged → resolved/dismissed, with a timeline, notes and labels. KPIs sharing a root cause are grouped into correlated incidents, and cumulative business impact is tracked. |
| **Durability** | A JSON-lines WAL with batched fsync, atomic snapshots plus WAL truncation, and crash recovery that tolerates a torn tail. Calibration and active incidents survive restarts. |
| **Alerting** | Rules on severity, tags, events and quiet hours (critical bypasses quiet hours). Includes 30-minute dedup, a non-blocking dispatcher, and webhooks (JSON or Slack) with exponential backoff and jitter. |
| **API** | REST, plus **Server-Sent Events with `Last-Event-ID` resume**. Middleware covers request IDs, slog access logs, panic recovery, an API key, per-client token-bucket rate limits, gzip and CORS. A hand-written OpenAPI 3.1 document is tested against the routes. |
| **Dashboard** | Vanilla JS and SVG with no build step. Light and dark themes, a Ctrl+K palette, drag-to-zoom charts, an incident drawer and live updates. WCAG AA, responsive layout. |
| **Ops** | Hot-reloaded config, `/healthz` and `/readyz`, Prometheus `/metrics` with latency histograms, pprof (`-debug`), graceful shutdown, and a distroless non-root image. |
| **Evaluation** | Ground-truth scoring of point precision, recall and F1, incident detection, cause and drill-down, via `kpipulse bench` and CI. |

## Architecture

```mermaid
flowchart LR
    subgraph In[Ingest]
      A[POST /api/ingest<br/>NDJSON / JSON] --> Q[(bounded queue<br/>503 on backpressure)]
      S[simulator] --> Q
    end
    Q --> W[Windower<br/>event time · watermark<br/>1-D slices + 2-D cells]
    W -->|closed window| AN
    subgraph AN[Analyzer · single writer]
      direction TB
      D[per-KPI ensemble<br/>Holt-Winters · MAD · CUSUM] --> RC[counterfactual Adtributor<br/>+ lift-gated drill-down]
      CAL[calibrator] -.threshold.-> D
    end
    AN --> IT[Incident tracker<br/>lifecycle · grouping]
    IT --> ST[(Store<br/>ring buffers + WAL + snapshots)]
    IT --> H{{Hub<br/>IDs + replay ring}}
    IT --> AL[Alert dispatcher<br/>rules · dedup · webhooks]
    ST --> API[JSON API]
    H --> SSE[SSE /api/stream<br/>Last-Event-ID resume]
    API & SSE --> UI[Dashboard]
```

**Concurrency model.** One goroutine owns all mutable analysis state (windower → analyzer → incidents), so that state needs no locks. Commands such as ack or feedback are closures executed on that goroutine via `Engine.Do`. Readers use the `Store` (RWMutex), `Metrics` (atomics), the `Hub` and an `atomic.Pointer` breakdown snapshot. Root-cause work fans out to a bounded worker pool; scoring stays inline below 32 KPIs, because waking goroutines cost more than the work itself (see [performance.md](docs/performance.md)).

| Package | Responsibility |
|---|---|
| `internal/expr` | KPI formula language (lexer, parser, evaluator, fuzz test) |
| `internal/stream` | Events, aggregates, windows, watermark, 2-D cells |
| `internal/detect` | Holt-Winters, MAD, CUSUM, ensemble, calibrator, severity, accuracy |
| `internal/rootcause` | Counterfactual Adtributor and drill-down |
| `internal/engine` | Config + hot reload, analyzer, incidents, pipeline, engine, hub, metrics |
| `internal/store` | Ring buffers, WAL, snapshots, recovery |
| `internal/alert` | Rules, dispatcher, webhooks |
| `internal/api` | HTTP API, middleware, SSE, OpenAPI |
| `internal/eval` · `internal/sim` | Ground-truth evaluation · seeded traffic with scripted incidents |
| `web` · `cmd/kpipulse` | Embedded dashboard · CLI and reports |

## Quick start

Requires Go 1.22+. There is nothing else to install.

```bash
make demo                      # live dashboard + simulator, state in ./data
make report                    # 10 h of events → report.md + self-contained report.html
make eval                      # throughput + precision/recall/F1 over 10 seeds
docker compose up --build      # same demo in a distroless container
```

```text
kpipulse serve    [-config f] [-addr :8080] [-simulate] [-speed 250ms] [-data ./data] [-debug]
                  [-alerts alerts.json] [-api-key k | $KPIPULSE_API_KEY] [-rate 50] [-cors origins]
kpipulse replay   -file events.ndjson [-format text|markdown|json|html] [-config f]
kpipulse generate -out events.ndjson [-minutes 600] [-seed 42] [-quiet]
kpipulse bench    [-seeds 5] [-minutes 600] [-json]
kpipulse version
```

The simulator runs at 10,000 sessions/min with daily and weekly seasonality. It injects three incidents: an **Android payment outage** (minute 300), **bot traffic on paid** (450) and **EU mobile checkout latency** (520). With `make demo` (100 ms per simulated minute) they appear after 30 s, 45 s and 52 s.

Send your own events:

```bash
curl -X POST localhost:8080/api/ingest -H 'Content-Type: application/x-ndjson' --data-binary @- <<'EOF'
{"ts":"2026-01-05T12:00:03Z","dims":{"device":"ios","region":"eu"},"measures":{"sessions":120,"orders":4,"revenue":310.5,"checkout_ms":3200}}
{"ts":"2026-01-05T12:00:04Z","dims":{"device":"android","region":"us"},"measures":{"sessions":95,"orders":3,"revenue":201,"checkout_ms":2250}}
EOF
```

Configuration lives in [`configs/kpis.example.json`](configs/kpis.example.json), and edits are applied live. Alert rules are in [`configs/alerts.example.json`](configs/alerts.example.json); webhook URLs may reference environment variables so secrets stay out of files. A sample self-contained report is in [docs/sample-report.html](docs/sample-report.html).

## HTTP API

Full contract: [`/api/openapi.json`](internal/api/openapi.json). With `-api-key`, every `/api` route except `openapi.json` and `version`, plus `/metrics`, needs `X-API-Key` (or `?api_key=` for EventSource).

| Method | Path | Description |
|---|---|---|
| `POST` | `/api/ingest` | NDJSON or JSON array, max 16 MB. `202 {accepted, rejected, errors}`. Malformed JSON → `400` naming the **line number**; `413` if too large; `503` + `Retry-After` on backpressure. |
| `GET` | `/api/kpis?points&from&to` | KPI metadata and points (`v`, `e` expected, `lo`/`hi` band, `a` anomaly). `from`/`to` take RFC 3339 or unix seconds. |
| `GET` | `/api/kpis/{name}` | One KPI with history. |
| `GET` | `/api/anomalies?limit&kpi&severity` | Newest first; `severity` is a minimum. |
| `GET` | `/api/incidents?status` | `active`, `open`, `acknowledged`, `resolved`, `dismissed`. Active incidents first. |
| `GET` | `/api/incidents/{id}` | Incident with causes, drill path, timeline and notes. |
| `POST` | `/api/incidents/{id}/ack` | `{by, note}` |
| `POST` | `/api/incidents/{id}/notes` | `{by, note}` |
| `POST` | `/api/incidents/{id}/feedback` | `{label: true_positive \| false_positive}`. Tunes that KPI's threshold. |
| `GET` | `/api/breakdown/{kpi}?dim=` | Latest bucket split by a dimension: actual vs expected, Δ and share per segment. |
| `GET` | `/api/calibration` | Feedback counts and effective thresholds. |
| `GET` | `/api/stream` | SSE: `hello`, `bucket`, `incident`, `heartbeat` (15 s), `reset`. Resume with `Last-Event-ID` / `?last_event_id=`. |
| `GET` | `/metrics` · `/healthz` · `/readyz` | Prometheus metrics · liveness · readiness (engine loop running). |

## Root cause: a worked example

From the replay of seed 42 (`make report`). Between 08:40 and 08:55, EU iOS and Android checkouts become 4× slower. `checkout_latency_ms = sum(checkout_ms) / sum(orders)` rises from an expected ~840 ms to ~1,500 ms (peak |z| ≈ 51).

**Step 1: which dimension?** For each dimension, the engine asks a counterfactual question: *if only this segment had behaved as expected, what would the KPI be?* With `A` the actual KPI, `E` the KPI if every segment were normal, and `CF_v` the KPI with only segment `v` restored:

```
EP_v = (A − CF_v) / (A − E)        explanatory power: share of the deviation that fixing v removes
```

| region | actual | expected | EP | share of `checkout_ms` (expected → actual) |
|---|---:|---:|---:|---:|
| **eu** | 3,072 ms | 837 ms | **1.01** | 30.5% → **63.0%** |

`region=eu` alone explains the whole deviation (EP slightly above 1 means the other regions were marginally *better* than usual). The share shift also gives it a high Jensen-Shannon surprise. `device` also has some explanatory power, but it is spread across devices with little surprise, so `region` ranks first.

**Step 2: drill down.** The engine re-runs the analysis inside `region=eu` using the 2-D cells (`region=eu × device`). A child dimension is only reported if its normalised **lift** `(EP − share) / (1 − share)` is at least 0.5, meaning the problem is *concentrated* in the child rather than spread evenly across it:

| within region=eu, device | actual | expected | EP |
|---|---:|---:|---:|
| **ios** | 3,532 ms | 835 ms | 0.51 |
| **android** | 3,373 ms | 840 ms | 0.43 |

Result: **`region=eu → device=ios`** (+ android). That is the scripted fault: the mobile apps, not web. When a failure is uniform inside the parent segment (for example Android failing equally in every region), lift stays below 0.5 and no misleading drill path is shown.

For the Android outage the same method gives `device=android` with EP 0.85: android's share of orders fell from 40% to 5% while its share of sessions held steady.

## Performance and accuracy

Measured on an Apple M5 Pro, Go 1.27.5. Reproduce with `make bench` and `make eval`. Details and a profiling walkthrough are in [docs/performance.md](docs/performance.md).

| Metric | Result |
|---|---:|
| Full pipeline (windows → 6 KPIs → detection → root cause + drill → incidents → store → hub) | **~530k events/s** (1.89 µs/event, 4 allocs) |
| `kpipulse bench`, simulated days with ground-truth scoring | ~420k events/s |
| Windower / detector ensemble per point | 988 ns / 499 ns, **0 allocs** |
| Formula evaluation · root-cause analysis | 25 ns · 1.7 µs |
| WAL append per bucket (batched fsync) | 684 ns |

| Accuracy (20 seeds × 600 min, 3 scripted incidents each) | Result |
|---|---:|
| Incidents detected | **60 / 60**, mean delay 0 min |
| Correct top root cause / correct drill-down | **60 / 60** / **60 / 60** |
| Point precision / recall / F1 | 0.983 / 0.974 / **0.978** |
| False incidents | **0** in 1,200 KPI-hours |
| Quiet traffic (no incidents, 720 min) | 0.08% anomalous points, 0 incidents |

## Testing and quality

- `go test -race ./...` passes with **88.7%** statement coverage.
- Tests cover table-driven formulas, watermark edge cases, detector property tests, root-cause unit tests (blame, new segment, uniform failure ⇒ no drill), WAL crash recovery (torn tail and mid-file corruption), alert dedup, retries and quiet hours, and end-to-end ground-truth scenarios.
- `httptest` covers every route: auth, rate limiting, gzip, CORS, panic recovery, SSE resume/reset, and graceful shutdown with an open stream.
- The formula parser has a fuzz test.
- CI runs gofmt, vet, staticcheck, race + coverage on Go 1.22 and stable, a fuzz smoke test, a build with an end-to-end replay and bench, a Docker build, and a container smoke test.

## Design decisions

Each step has an Architecture Decision Record:

1. [KPI formula language](docs/adr/0001-kpi-formula-language.md)
2. [Event-time windows](docs/adr/0002-event-time-windows.md)
3. [Voting ensemble and calibration](docs/adr/0003-voting-ensemble-and-calibration.md)
4. [Counterfactual Adtributor and drill-down](docs/adr/0004-counterfactual-adtributor-drilldown.md)
5. [Config hot reload and worker pool](docs/adr/0005-config-hot-reload-and-worker-pool.md)
6. [Incidents, WAL store and alerting](docs/adr/0006-incidents-wal-store-and-alerting.md)
7. [Ground-truth evaluation](docs/adr/0007-ground-truth-evaluation.md)
8. [HTTP API, middleware and SSE resume](docs/adr/0008-http-api-middleware-and-sse-resume.md)
9. [Dependency-free dashboard](docs/adr/0009-dependency-free-dashboard.md)
10. [CLI, packaging and CI](docs/adr/0010-cli-packaging-and-ci.md)

See also [docs/design.md](docs/design.md) and [docs/interview-notes.md](docs/interview-notes.md).

## What I would do next

- **Horizontal scale:** partition KPIs across instances by consistent hashing, with a shared log (Kafka or NATS) instead of HTTP ingest, and move rate limiting to the edge.
- **Seasonality beyond one period:** add weekly seasonality via STL-style decomposition, holiday calendars, and per-KPI automatic period detection.
- **Deeper drill-down:** search more than one level with a budget (e.g. HotSpot/Squeeze-style beam search) and support dimension hierarchies (country → city).
- **Learning from feedback:** today labels only scale thresholds. The next step is to use them to weight detectors per KPI, or to train a small ranker for causes.
- **Storage:** replace JSON-lines WAL and snapshots with a columnar segment format plus compaction, and expose PromQL-compatible queries.
- **Product:** SLO-style alert budgets, on-call integrations (PagerDuty, Opsgenie), shareable incident permalinks with annotations, and multi-tenant auth (OIDC).

## License

MIT
