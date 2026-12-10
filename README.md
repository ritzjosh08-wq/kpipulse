# KPI Pulse

**Real-time KPI anomaly detection and root-cause engine, written in pure Go (standard library only).**

KPI Pulse watches business metrics such as sessions, orders, revenue and conversion rate as events stream in. It flags abnormal minutes with an ensemble of statistical detectors, groups them into incidents, and explains *why* each one happened. For example, "conversion dropped because **device=android** collapsed (84% of the change), costing **−$182k** in revenue".

![KPI Pulse dashboard](docs/dashboard.jpg)

```
$ kpipulse replay -file events.ndjson
ID        KPI              WINDOW (UTC)  MIN  DIR    SEVERITY  IMPACT     TOP CAUSE
INC-0001  orders           05:00–05:25   25   drop   major     −$182,242  device=android (88%)
INC-0002  revenue          05:00–05:25   25   drop   major     −$182,242  device=android (87%)
INC-0003  conversion_rate  05:00–05:25   25   drop   major     −$182,242  device=android (84%)
INC-0004  sessions         07:30–07:50   20   spike  critical  –          channel=paid (100%)
INC-0005  conversion_rate  07:30–07:50   20   drop   major     +$1,262    channel=paid (83%)
```

## Features

| Area | What it does |
|---|---|
| **KPI formula language** | Define KPIs as formulas: `100 * sum(orders) / sum(sessions)`. Hand-written lexer and recursive-descent parser with position-aware errors. Division by zero returns NaN, which the whole system treats as "no data". |
| **Event-time windows** | Tumbling windows with a watermark and allowed lateness. Out-of-order events are handled, late events are counted, and gaps are filled with empty windows so an outage shows up as zero. |
| **Anomaly detection** | Holt (level + trend), MAD (robust median) and CUSUM (persistent shifts) vote on every point. Includes warmup, direction filters (`down` for revenue) and baseline protection so anomalies don't pollute the forecast. |
| **Root cause** | Counterfactual Adtributor ranks the dimension values (device, region, channel…) that explain the change. Works for **ratios** like conversion rate, not just sums, and handles brand-new segments. |
| **Incidents** | Consecutive anomalies become one incident with severity, escalation, cumulative business impact and the top cause. One-minute blips are dismissed. |
| **Live API and dashboard** | JSON API, Server-Sent Events stream, Prometheus `/metrics`, and an embedded single-file dark dashboard (vanilla JS + SVG). |
| **Ops-ready** | Bounded ingest queue with backpressure (HTTP 503 + `Retry-After`), graceful shutdown, structured `slog` logs, a ~10 MB distroless Docker image, and CI. |
| **Reports** | `replay` turns an NDJSON file into a text, JSON or **markdown stakeholder report**. Correlated incidents are grouped into "episodes" so the same lost revenue isn't counted three times. |

## Quick start

Requires Go 1.22 or newer. There are no dependencies to install.

```bash
make demo          # build, then open http://localhost:8080
```

The demo simulates 10,000 sessions/min with daily seasonality and two scripted incidents. Each simulated minute takes 250 ms, so the **Android payment outage** appears after ~75 s and the **paid bot traffic** after ~112 s. Use `-speed 40ms` to get there faster.

```bash
make replay        # generate 10 h of events and print the incident table
make report        # same, as a markdown stakeholder report (report.md)
make race          # all tests with the race detector
make bench         # throughput benchmarks
make docker        # container image
```

### CLI

```bash
kpipulse serve    [-config configs/kpis.example.json] [-addr :8080] [-simulate] [-speed 250ms] [-debug]
kpipulse replay   -file events.ndjson [-format text|markdown|json] [-config file]
kpipulse generate -out events.ndjson [-minutes 600] [-seed 42] [-quiet]
```

Send your own data:

```bash
curl -X POST localhost:8080/api/ingest --data-binary @- <<'EOF'
{"ts":"2026-01-05T12:00:03Z","dims":{"device":"ios","region":"eu"},"measures":{"sessions":120,"orders":4,"revenue":310.5}}
{"ts":"2026-01-05T12:00:04Z","dims":{"device":"android","region":"us"},"measures":{"sessions":95,"orders":3,"revenue":201}}
EOF
```

> `-simulate` runs on its own simulated clock, starting at midnight UTC. Don't mix it with real-time events: an event stamped "now" moves the watermark hours ahead of the simulator, and the skipped hours correctly show up as an outage.

## Architecture

```mermaid
flowchart LR
    A[POST /api/ingest<br/>NDJSON / JSON] -->|non-blocking,<br/>503 when full| Q[(bounded queue)]
    S[simulator] --> Q
    Q --> W[Windower<br/>event time + watermark]
    W -->|closed window| AN[Analyzer]
    subgraph AN[Analyzer]
      direction TB
      K1[KPI 1 ensemble] & K2[KPI 2 ensemble] & K3[KPI n ensemble]
      RC[root cause<br/>per anomaly]
    end
    AN --> I[Incident tracker]
    I --> ST[(Store<br/>RWMutex)]
    I --> H{{Hub<br/>pub/sub}}
    ST --> API[GET /api/kpis<br/>/anomalies /incidents]
    H --> SSE[GET /api/stream<br/>Server-Sent Events]
    SSE --> D[Dashboard]
    API --> D
```

* **One writer, many readers.** A single goroutine owns the pipeline (windower → analyzer → incidents), so the stateful parts need no locks. HTTP handlers only read the `Store` (RWMutex), `Metrics` (atomics) and `Hub`.
* **Fan-out where it pays off.** Inside each bucket, every KPI is scored in its own goroutine and every anomaly's root cause runs in parallel (`sync.WaitGroup`). Each ensemble is owned by exactly one goroutine.
* **Backpressure, not unbounded memory.** `Engine.Ingest` never blocks. When the queue is full it returns `ErrBackpressure` and the API answers `503 Retry-After: 1`.
* **Slow clients can't stall the engine.** The hub publishes with a non-blocking send and counts dropped messages (`kpipulse_stream_dropped_total`).

| Package | Responsibility |
|---|---|
| `internal/expr` | KPI formula lexer, parser and evaluator |
| `internal/stream` | `Event`, `Agg`, `Window`, `Windower` (watermark, lateness, gap filling) |
| `internal/detect` | `Holt`, `MAD`, `CUSUM`, `Ensemble`, `Severity` |
| `internal/rootcause` | Counterfactual Adtributor |
| `internal/engine` | Config, analyzer, incidents, metrics, hub, store, pipeline, engine |
| `internal/api` | HTTP + SSE server |
| `internal/sim` | Seeded traffic generator with scripted incidents |
| `internal/num` | JSON-safe float (NaN → `null`) |
| `web` | Embedded dashboard (`go:embed`) |
| `cmd/kpipulse` | CLI and reports |

## HTTP API

| Method | Path | Description |
|---|---|---|
| `POST` | `/api/ingest` | NDJSON or JSON array of events. Up to 16 MB. A missing `ts` means now. Returns `202 {"accepted":n,"rejected":m}`, `400` on bad JSON, `413` if too large, `503` + `Retry-After` on backpressure. |
| `GET` | `/api/kpis?points=180` | KPI definitions with their recent points (`v` value, `e` expected, `lo`/`hi` band, `a` anomaly). |
| `GET` | `/api/anomalies?limit=50` | Recent anomalies, newest first, with causes and impact. |
| `GET` | `/api/incidents` | Incidents: open first, then newest. |
| `GET` | `/api/stream` | Server-Sent Events: `event: bucket` for each analysed bucket, `event: heartbeat` every 15 s. |
| `GET` | `/metrics` | Prometheus text format. |
| `GET` | `/healthz` | Liveness probe. |
| `GET` | `/` | Dashboard. |

## Configuration

See [`configs/kpis.example.json`](configs/kpis.example.json). Durations accept `"1m"` or seconds (`60`). Unknown fields are rejected so typos fail fast.

```json
{
  "bucket": "1m", "allowed_lateness": "10s", "history": 240, "max_cardinality": 200,
  "incident_gap": 3, "min_incident_buckets": 2,
  "detector": { "threshold": 3.5, "warmup": 15, "min_votes": 2, "max_hold": 30 },
  "kpis": [
    { "name": "conversion_rate", "expr": "100 * sum(orders) / sum(sessions)",
      "unit": "%", "direction": "down", "impact_measure": "revenue" }
  ]
}
```

Formula grammar: `expr = term {(+|-) term}`, `term = factor {(*|/) factor}`, `factor = number | sum(m) | avg(m) | count() | (expr) | -factor`. Function names are case-insensitive.

## How detection works

Every KPI has its own **ensemble** of three detectors. Each one votes only when it is past the threshold (|z| ≥ 3.5) in the same direction, and a point is anomalous when at least **2 of 3** agree:

1. **Holt** (double exponential smoothing) forecasts `level + trend`. It keeps an EWMA of squared residuals to turn the error into a z-score, floored at 0.2% of the forecast so very smooth series don't give absurd scores. It follows trends and slow seasonality.
2. **MAD** compares the point with the median of the last 30 points, scaled by 1.4826 × MAD. It is robust to outliers already in the window.
3. **CUSUM** accumulates Holt z-scores (clamped to ±10) to catch small but *persistent* shifts that no single point reveals.

**Baseline protection:** anomalous points are not learned, so during a 25-minute outage the expected line stays where it should be (see the flat dashed line in the screenshot). If an "anomaly" lasts more than 30 buckets, it is the new normal: the detector re-baselines.

## How root cause works

KPI Pulse uses a counterfactual version of **Adtributor** (Bhagwan et al., NSDI 2014). Classic Adtributor needs additive metrics. Asking a counterfactual question instead makes it work for **any formula**, including ratios:

> *If only segment v had behaved as expected, what would the KPI be?*

For a dimension (e.g. `device`) with actual KPI `A`:

| Quantity | Formula | Meaning |
|---|---|---|
| Expected KPI | `E = KPI(total − Σ actual + Σ expected)` | The KPI if every value of this dimension had been normal |
| Counterfactual | `CF_v = KPI(total − actual_v + expected_v)` | Fix only segment `v` |
| Explanatory power | `EP_v = (A − CF_v) / (A − E)` | Share of the deviation that fixing `v` removes |
| Surprise | mean over the KPI's measures of JS-divergence(expected share, actual share) | How unexpected the segment's *mix* change is |

Values are taken in order of surprise (each needing EP ≥ 10%) until they explain ≥ 67%. A dimension is kept if it explains ≥ 50%. Dimensions are ranked by total surprise, so a sharp shift concentrated in one segment beats a change spread evenly across all of them.

Worked example, the Android outage: sessions are unchanged, but android orders fall from ~117 to ~5 per minute. Restoring android alone brings conversion back to normal, so android EP ≈ 0.84–0.95 (the rest is noise in other segments). Android's share of orders collapsed while its share of sessions didn't, so its surprise is high. `region` also "explains" the drop, but evenly across all regions, so its surprise is ≈ 0 and it ranks lower.

Expected values per segment come from a Holt forecaster for every measure of every dimension value, capped at `max_cardinality` values per dimension. Segments that disappear count as zero. New segments have an expected value of zero.

## Performance and accuracy

Measured on an Apple M5 Pro with Go 1.27 (`make bench`, and the measurement method below):

| Metric | Result |
|---|---|
| End-to-end pipeline (window → 5 KPIs → root cause → incidents → store) | **~1.0 million events/s** (~980 ns/event) |
| Replay from an NDJSON file, including JSON decoding | ~430,000 events/s |
| Detector ensemble, per point | ~700 ns, **0 allocations** |
| Formula evaluation | ~30 ns |
| Scripted incidents detected *and* attributed to the right segment | **150 / 150** (Android, bot sessions and bot conversion, over 50 seeds) |
| Detection latency | first bucket of the incident in 49 / 50 runs |
| Mean explanatory power of `device=android` | 0.82 |
| False alarms, quiet traffic (50 seeds × 10 h × 5 KPIs) | **0.075 %** of points; 4 false incidents in 2,500 KPI-hours |

Methodology: 50 seeds × 600 simulated minutes with incidents, and 50 seeds × 600 minutes without. An incident counts as correct if exactly one non-dismissed incident overlaps the scripted window and its top cause names the scripted segment. The residual false incidents come from the EWMA variance estimate (γ = 0.1) briefly underestimating noise. Raising `threshold` or `min_incident_buckets` trades sensitivity for fewer alerts.

## Testing

```bash
go test -race ./...
```

There are 56 test functions (84 test cases counting table-driven subtests), including:
- table-driven formula tests;
- watermark and lateness edge cases;
- detector property tests: fewer than 10 false alarms in 5,000 noisy points, trend following, ≥ 18/20 points flagged on a 30% drop, re-baselining;
- root-cause unit tests (android EP ≥ 0.95, a brand-new segment);
- end-to-end simulator scenarios;
- HTTP tests with `httptest` (NDJSON, arrays, bad input, 413, 503 backpressure, SSE);
- CLI tests.

CI runs gofmt, vet, race tests, a build and a replay smoke test on Go 1.22 and on the latest stable Go.

More detail: [docs/design.md](docs/design.md) (design decisions and trade-offs) and [docs/interview-guide.md](docs/interview-guide.md) (how to explain the project).

## License

MIT
