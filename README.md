# KPI Pulse

[![Live demo](https://img.shields.io/badge/live%20demo-kpipulse.onrender.com-5b5bd6?logo=render)](https://kpipulse.onrender.com)
[![ci](https://github.com/ritzjosh08-wq/kpipulse/actions/workflows/ci.yml/badge.svg)](https://github.com/ritzjosh08-wq/kpipulse/actions/workflows/ci.yml)
![Go](https://img.shields.io/badge/go-1.22%2B-00ADD8?logo=go)
![dependencies](https://img.shields.io/badge/dependencies-0-success)
![coverage](https://img.shields.io/badge/coverage-87.7%25-brightgreen)
[![license](https://img.shields.io/badge/license-MIT-blue)](LICENSE)
[![accuracy](https://img.shields.io/badge/event%20F1-0.767-blueviolet)](docs/EVALUATION.md)

**Live demo: <https://kpipulse.onrender.com>.** Open **Settings → Trigger incident** to inject an EU mobile payment failure, then watch it get detected and explained. The data is synthetic, and the free instance sleeps when idle, so the first load can take about a minute.

[![Deploy to Render](https://render.com/images/deploy-to-render-button.svg)](https://render.com/deploy?repo=https://github.com/ritzjosh08-wq/kpipulse)

**Real-time anomaly detection for business KPIs that tells you which segment broke, by how much, and what moved with it. One Go binary, standard library only.**

It finds a KPI break in about 7 seconds, names the responsible segment correctly 84% of the time on a labelled benchmark, and writes the incident up in plain English, with Claude or a built-in template.

<!-- Hero: replace with docs/demo.gif once recorded (shot list: docs/record-demo.md). -->
![KPI Pulse overview in dark mode during an EU mobile payment outage: five KPI cards flagged, the revenue chart with its expected band, the active incident and detector health](docs/screenshots/overview-dark.png)

When a KPI breaks, KPI Pulse explains it in one sentence:

> **Checkout errors are up 456% vs expected. 97% of the rise comes from region = EU, channel = mobile.** p95 latency moves with it in the same minute (r = +0.91); conversion rate, orders and revenue move against it.

## Quick start

```bash
git clone https://github.com/ritzjosh08-wq/kpipulse && cd kpipulse
go run ./cmd/kpipulse -demo
# open http://localhost:8080/settings and click "Trigger incident"
```

`-demo` starts a built-in shop: six KPIs split by region, channel and device, with daily seasonality and noise. It generates 26 hours of history so the detectors are warm, then streams live at 30× speed. **Trigger incident** injects an EU mobile payment failure. It is detected and explained in about 7 seconds (CI asserts under 30).

Prefer Docker? `make demo` runs the same story through the external data generator.

## Features

- **Four detectors and a vote.** EWMA, robust z-score (median/MAD), a seasonal decomposition and CUSUM score every bucket. A weighted ensemble flags only what they agree on: 0.014% false positives on pure noise.
- **Root cause, not just alerts.** Segment contributions, Jensen–Shannon surprise to rank dimensions, a drill-down that only follows segments that concentrate the change, and lagged correlations between residuals.
- **Incidents with a lifecycle.** Anomalies across metrics are grouped into one incident with a timeline, acknowledge and resolve actions, and webhooks with retry and backoff.
- **A dashboard you can demo.** Overview, metric explorer, incidents table with slide-over detail, and the root-cause view: headline, waterfall, drill breadcrumb, segment table and correlated signals. It has a command palette (⌘K), keyboard shortcuts, live updates over SSE, and light and dark themes.
- **Built to run.** Sharded pipeline at 2M points/s with p99 detection latency around 3 ms, a crash-safe write-ahead log with snapshots, Prometheus metrics, pprof, bearer auth, rate limiting, and a distroless Docker image.

| Root cause | Incident detail (light theme) |
|---|---|
| ![Root cause view: plain-English headline, drill breadcrumb All → region = EU → channel = mobile, contribution waterfall and segment table](docs/screenshots/root-cause-dark.png) | ![Incident slide-over: root cause summary, anomaly window chart and lifecycle timeline](docs/screenshots/incident-light.png) |

![Overview in the light theme](docs/screenshots/overview-light.png)

## Architecture

```mermaid
flowchart LR
    subgraph sources[Sources]
      H[POST /api/ingest<br/>NDJSON · JSON array]
      R[CSV replay]
      T[TCP / HTTP NDJSON stream]
    end
    sources --> V[validator<br/>parse · validate · intern segment keys<br/>event-time watermark]
    V -->|FNV-1a metric hash| S1[shard 1] & S2[shard 2] & SN[shard N]
    subgraph shard[each shard: one goroutine, bounded channel]
      B[bucketer<br/>per metric × segment] --> E[ensemble<br/>EWMA · RobustZ · Seasonal · CUSUM]
    end
    S1 & S2 & SN --> SK[sink<br/>waits for related metrics'<br/>shards to reach the bucket]
    SK --> RC[root cause<br/>contribution · JS surprise ·<br/>drill-down · lagged correlation]
    RC --> AM[incident manager<br/>group · dedupe · auto-resolve]
    AM --> SUM[summarizer<br/>template now · Claude async<br/>grounding check · cache · budget]
    SUM --> D[async dispatcher<br/>log · webhooks · Slack blocks]
    SUM --> HUB
    SK & AM --> ST[(store<br/>ring buffers + WAL + snapshots)]
    SK & AM --> HUB{{SSE hub<br/>replay ring · Last-Event-ID}}
    DG[demo generator<br/>-demo · /api/demo] -.-> V
    ST & HUB --> API[REST + SSE API]
    API --> UI[dashboard<br/>ES modules · hand-written SVG]
```

An exported copy of this diagram for places that do not render Mermaid: [docs/architecture.svg](docs/architecture.svg).

| Package | Responsibility |
|---|---|
| `internal/model` | Points, dimensions, segment keys, anomalies, incidents, root-cause reports |
| `internal/ingest` | NDJSON/JSON/CSV parsing (fast path plus a fuzzed fallback), sources, the sharded generic `Pipeline[R]` with watermarks |
| `internal/window` | Ring buffer, rolling stats, sorted window for median/MAD, event-time bucketer |
| `internal/detect` | EWMA, RobustZ, Seasonal, CUSUM, weighted ensemble, per-shard processor, state export/import |
| `internal/rootcause` | Segment contributions, Jensen–Shannon surprise, drill-down, lagged cross-correlation |
| `internal/alert` | Incident manager, alert rules, async dispatcher, webhooks with backoff |
| `internal/store` | In-memory series, WAL with CRC32C framing, snapshots, crash recovery, retention |
| `internal/api` | Routes; middleware for request ID, logging, recover, CORS, bearer auth, rate limiting and gzip; SSE hub |
| `internal/metrics` | Hand-written Prometheus counters, gauges and histograms |
| `internal/config` | JSON configuration with strict validation; flag > env > file > default |
| `internal/summarize` | Incident facts, the template summary, `ClaudeSummarizer` over raw `net/http` (structured output, grounding check, retries, budget) and the async cache |
| `internal/eval` | Labelled datasets, replay through the real pipeline, event/point scoring, root-cause hit rates, tuning sweep, SVG charts |
| `internal/demo` | The synthetic shop (6 KPIs × region/channel/device, seasonality, scripted incidents) and the live demo runner |
| `cmd/kpipulse` · `cmd/kpigen` · `cmd/kpieval` | The server · the data generator, live demo driver and load tester · the accuracy evaluation and CI gate |
| `web` | Embedded dashboard: HTML, CSS and ES modules, served from the binary with `go:embed` |

## How each detector works

Every metric has its own detector state, and so does every segment of it; that state lives on the metric's shard. Each detector scores a bucket's value `x` as a z-like number. A detector *votes* when `|score| ≥ 4` and it is warm: it has seen 60 buckets, and the seasonal models also need one full day.

| Detector | Model | Catches | Misses (on purpose) |
|---|---|---|---|
| **EWMA** | Updates `mean += α·d` and `var = (1−β)(var + β·d²)`, with `d = x − mean`, α = 0.1 and a slower β = α/4 so the variance is not underestimated. Score `d/σ`. | Sudden spikes and drops on a stable level | Daily cycles (it lags them) |
| **RobustZ** | Computes `(x − median) / (1.4826·MAD)` over the last 120 buckets, using a sorted window (binary search plus one memmove per update). Falls back to the mean absolute deviation when more than half the window is identical. | Outliers, even right after other outliers. MAD has a 50% breakdown point, so a spike can't inflate the baseline the way it inflates a standard deviation | Seasonality |
| **Seasonal** | An online STL-style decomposition, `x = trend + seasonal + residual`. Uses 24 hour-of-day and 168 hour-of-week slots, interpolated between slot centres, plus a moving-average trend. Initialised from the first full day, then learns at a rate of α per hour of data. Scores the residual against its exponentially weighted spread. | "Normal for 3 a.m. but not for 8 p.m." and weekend vs weekday patterns | Anything in its first day |
| **CUSUM** | Accumulates `S⁺ = max(0, S⁺ + z − k)` and `S⁻ = max(0, S⁻ − z − k)` on the deseasonalised z, with k = 0.5 and h = 8. Restarts after an alarm. | Small persistent shifts. A 2.5σ shift is invisible to a 4σ point threshold but crosses h after about 16 buckets | Single spikes |

**Ensemble.** The four detectors take a weighted vote: Seasonal 1.5, EWMA 1, RobustZ 1, CUSUM 0.75. A bucket is anomalous when at least 45% of the *warm* weight votes in the same direction **and** at least two detectors agree.
- The expected value and band come from the most informed warm detector.
- Severity (info, warning, critical) grows with the score and with how much of the ensemble agreed.
- On pure Gaussian noise the ensemble flags **0.0139%** of buckets (12 of 86,400). Each detector on its own is held under 0.5% by a test.

## How root cause is computed

When the ensemble flags a top-level metric, the sink first waits until the shards that own the metric's related metrics have closed the same bucket (at most 2 s). Then four analyses run on that bucket's segment cells:

1. **Contribution.** For each dimension, each segment's share of the total deviation, with "expected" taken from the last 30 normal buckets:

   ```
   contribution(seg) = (actual_seg − expected_seg) / (actual_total − expected_total)
   ```

   Average metrics such as latency track sums and counts separately, so the counterfactual is exact.
2. **Surprise.** The Jensen–Shannon divergence between the expected and the actual share distribution of each dimension. Dimensions are ranked by it, so a small segment with a large relative shift beats a large segment that merely moved with the total.
3. **Drill-down.** The analysis recurses into the top segment of the top dimension, up to 2 levels deep. Inside it, the child dimension with the highest normalised lift `(contrib_child/contrib_parent − share_child) / (1 − share_child)` is chosen. Within region=EU, a mobile-only failure is then attributed to channel=mobile rather than to an even ios/android split. The child joins the path only if its lift is at least 0.5, so a uniform failure across a parent does not produce a misleading path.
4. **Correlation.** Pearson correlation between the **residuals** (actual − expected) of each related metric and those of the target, at lags −10 to +10 buckets. A non-zero lag must beat lag 0 by 0.05 to be reported. Residuals are already free of seasonality, and an incident is a *run* of residuals; differencing would reduce it to two noisy spikes.

**Incidents.** Anomalies that overlap an active incident's time span join it, so one outage moving revenue, orders and checkout_errors is one incident. The headline root cause is the most explanatory report seen so far:
- a dimensional path beats no path
- correlations add to a report's ranking
- ties go to the most pronounced change

An incident resolves automatically after 5 quiet buckets.

## Accuracy

Measured with `make eval`: 24 labelled two-day datasets (spikes, dips, level shifts, drifts and variance bursts, 60% confined to one segment, plus weekends, holidays and data gaps). They are replayed through the real pipeline and scored on the held-out test split. Method, per-detector tables and charts: [docs/EVALUATION.md](docs/EVALUATION.md).

| Ensemble, test split (80 anomaly windows) | Value |
|---|---:|
| Event precision | 0.964 |
| Event recall | 0.638 |
| Event F1 | 0.767 |
| False-alarm events (12 test days × 2 metrics) | 3 |
| Median time to detect | 1 min |
| Root cause top-1 (top-3), localized incidents | 84.2% (89.5%) |

- **Where it is strong.** Spikes and variance bursts are caught 32 of 32 within 2 minutes, and dips 12 of 16.
- **Where it is weak.** Gradual drifts are caught 0 of 16 and level shifts 7 of 16. EWMA, robust z and seasonal adapt to slow change, and CUSUM, which does see it, can't outvote them. Letting CUSUM vote alone finds 15 of 16 drifts but turns 3 false alarms into 66, so the shipped settings keep precision. The tuning sweep and that decision are in the evaluation doc.
- **Regression gate.** CI fails if F1 or root-cause top-1 falls more than 0.02 below [docs/eval/baseline.json](docs/eval/baseline.json).

## Benchmarks

Measured on an Apple M5 Pro (15 cores) with Go 1.27.5, using `make bench` and `make loadtest`.

**End to end** (`kpigen -mode load`). Setup:
- points are sent over HTTP as NDJSON
- 20 metrics × 8 segments
- 1 s buckets with 1 s lateness

Latency runs from the moment a bucket can close (its end plus the lateness) to the moment its scored result arrives on the SSE stream. It covers HTTP, parsing, queues, bucketing, all four detectors, root cause, the store and SSE fan-out.

| Offered load | Accepted | Dropped | Detection latency p50 / p99 |
|---:|---:|---:|---:|
| 50k points/s | 49,995/s | 0 | 2.49 ms / 3.01 ms |
| 400k points/s | 399,946/s | 0 | 2.66 ms / 3.14 ms |
| 1.5M points/s | 1,499,799/s | 0 | 1.98 ms / 2.25 ms |
| **2.0M points/s** | **1,999,729/s** | **0** | **2.87 ms / 3.05 ms** |
| 3.5M points/s (overload) | 2.2M/s | 37% (HTTP 503; the client may resend the tail) | 121 ms / 124 ms |

**Micro-benchmarks** (`go test -bench . -benchmem ./internal/...`):

| Operation | Time | Allocs |
|---|---:|---:|
| Ring buffer push | 2.6 ns | 0 |
| Rolling mean/variance add · bucketer add | 9.8 ns · 8.7 ns | 0 |
| Sorted window add + MAD | 246 ns | 0 |
| EWMA · RobustZ · Seasonal · CUSUM update | 24 · 256 · 108 · 119 ns | 0 |
| Ensemble (all four + vote) | 812 ns | 0 |
| Shard processor per point | 83 ns | 0 |
| NDJSON decode per point (fast path) | 221 ns, 479 MB/s | 3.0 |
| Pipeline submit (validate, intern, route) | 351 ns | 1 |
| Root-cause analysis (3 dims, drill, 4 correlations) | 9.2 µs | 262 |
| LTTB downsampling for charts (2,880 → 400 points) | 18 µs | 2 |
| WAL append (CRC32C, buffered) | 4.0 µs | 1 |
| Counter inc · histogram observe | 1.5 ns · 6.4 ns | 0 |

The NDJSON fast path parses the canonical shape directly and interns repeated strings per batch. Escapes, unknown keys and duplicate keys fall back to `encoding/json`.
- Speed: 2.7× faster than `encoding/json` alone (597 → 221 ns per point).
- Allocations: 57% fewer (6.9 → 3.0 per point).
- Safety: a differential fuzz test checks that the two paths agree on every input.

## Running it

Requires Go 1.22+ and nothing else.

```bash
make run                                                  # kpipulse on :8080, state in ./data
bin/kpipulse -demo -demo-speed 60                         # built-in demo shop, 60x time compression
bin/kpipulse -config my.json -data-dir /var/lib/kpipulse -pprof -auth-token "$TOKEN"
bin/kpipulse -replay history.csv -speed max               # backfill from CSV: ts,metric,value,dim...
bin/kpigen -mode csv -out demo.csv -backfill 48h -duration 2h -scenario payment-outage -incident-at 30m
bin/kpigen -mode live -target http://localhost:8080 -speed 30
make loadtest RATE=500000
```

Sending points:

```bash
curl -X POST localhost:8080/api/ingest --data-binary @- <<'EOF'
{"metric":"revenue","ts":"2026-03-02T12:00:03Z","value":31.5,"dims":{"region":"EU","channel":"mobile"}}
{"metric":"checkout_errors","ts":1772452803000,"value":1,"dims":{"region":"EU","channel":"mobile"}}
EOF
```

`ts` accepts RFC 3339 or unix seconds/milliseconds. The response is `202 {accepted, rejected, dropped, errors}`.

Every error has the same shape, and the request ID is also sent as `X-Request-ID` and shown in the dashboard's error states:

```json
{"error": {"code": "not_found", "message": "incident not found"}, "request_id": "f3a9c1d2e4b5a6c7"}
```

Under backpressure the handler stops at the first refused point and returns `503` with `Retry-After`. The dropped points are exactly the tail of the batch, so a client can resend that tail without creating duplicates.

| Method | Path | |
|---|---|---|
| `POST` | `/api/ingest` | NDJSON or JSON array |
| `GET` | `/api/kpis` · `/api/kpis/{name}` | Metric metadata, latest value, detector states |
| `GET` | `/api/kpis/{name}/series?from&to&step&detector&max_points` | Values with the expected band and anomalies; `max_points` downsamples with LTTB and always keeps anomalies |
| `GET` | `/api/anomalies?metric&severity&since&limit` | Newest first |
| `GET` | `/api/incidents?state` · `/api/incidents/{id}` | With root cause, timeline and anomalies |
| `POST` | `/api/incidents/{id}/ack` · `/api/incidents/{id}/resolve` | |
| `GET` | `/api/demo` | Demo mode status: running, data clock, scenarios, injected incidents |
| `POST` | `/api/demo/start` · `/api/demo/stop` · `/api/demo/incident {"scenario"}` | Control demo mode; scenarios are `payment-outage`, `traffic-drop` and `latency-regression` |
| `GET` | `/api/stream` | SSE events `point`, `anomaly`, `incident`, `alert`, `demo` and `reset`; resume with `Last-Event-ID` |
| `GET` | `/metrics` · `/healthz` · `/readyz` · `/debug/pprof/` | |

## Observability

`/metrics` is hand-written in the Prometheus text format and exports:
- `kpipulse_points_ingested_total`
- `kpipulse_points_dropped_total{reason=backpressure|invalid|late|cardinality|bucket_closed}`
- `kpipulse_anomalies_total{detector}` and `kpipulse_anomalies_by_severity_total`
- the `kpipulse_pipeline_latency_seconds` histogram (from a bucket's newest point to its detection)
- queue length, watermark, active incidents, notification results, SSE subscribers and drops
- `go_goroutines`, heap, process start time and build info

`-pprof` mounts `net/http/pprof`.

## Testing

- `go test -race ./...` passes with **87.7%** statement coverage, and every package has table-driven tests.
- **Dashboard.** A test walks the ES module graph from `js/main.js` and fails on a broken import or an orphaned file. Every page was audited in both themes for unnamed controls, duplicate IDs, heading order and WCAG AA text contrast.
- **End-to-end test.** Seven hours of data with an EU/mobile outage go through 4 shards. The test checks that:
  - the root-cause path is region=eu / channel=mobile
  - checkout_errors is correlated
  - detection lands within 3 buckets, with no false positives
  - the `/metrics` values are correct

  It then restarts from the WAL and snapshots and checks that series, acks and learned baselines survive.
- **WAL damage tests** cover torn tails, garbage lengths mid-file, CRC flips and damage in older segments. A torn tail is truncated only when no valid record follows it.
- **Fuzzing.** `FuzzDecodeNDJSON` checks for panics and consistent line errors. `FuzzFastParse` is differential: the fast path must agree with `encoding/json`.
- **CI** runs, in order:
  - a zero-dependency check, gofmt, vet and staticcheck
  - race tests with coverage on Go 1.22 and stable
  - fuzz smoke tests
  - a benchmark smoke run and a 10 s load test
  - a Docker build
  - two container smoke tests: the kpigen outage is attributed to `channel=mobile`, and `-demo` mode detects and explains a triggered incident as `region=EU / channel=mobile` within 30 s

## Design decisions and trade-offs

**Why stdlib-only.**
- *What it covers.* The domain needs HTTP, JSON, hashing, some statistics and concurrency, and Go's standard library has all of them.
- *What it buys.* Zero dependencies means no supply-chain risk, `go build` is the whole toolchain, and the static binary runs in a distroless container.
- *What it costs.* Some pieces a library would provide had to be written here: a Prometheus exposition writer (about 350 lines), a rate limiter, a sorted median window and an NDJSON fast path. Each one is small, tested and fitted to this workload (the histograms, for example, allocate nothing).
- *When it would stop paying.* With a binary protocol (gRPC, Kafka) or a query language, reimplementing stops being cheap.

**Why channels per shard.**
- *Single writer.* Detector state is the hot, mutable part of the system: per metric and segment, updated on every point. Hashing each metric to one shard goroutine gives that state a single writer. The detectors need no locks or atomics, and that is why they run in tens of nanoseconds with zero allocations.
- *Backpressure.* Bounded channels provide it. When a shard falls behind, `Submit` refuses, the HTTP handler returns `503` for exactly the batch tail, and nothing queues without bound.
- *Ordering.* Watermarks travel in-band through the same channels, so a shard closes a bucket only after it has seen every earlier point.
- *The price: cross-metric work.* Root cause needs related metrics that live on other shards, so the sink holds each anomaly (2 s at most) until those shards reach the same bucket.
- *The alternatives.* A global lock would serialise every update. Per-metric locks would contend on hot metrics and lose ordering.

**Why MAD over standard deviation.**
- *Breakdown point.* A standard deviation has a 0% breakdown point: one outage-sized value inflates σ for the whole window, and the next real anomaly looks normal. MAD has a 50% breakdown point, so the baseline barely moves until half the window is bad.
- *Effect.* RobustZ keeps firing through a multi-bucket incident instead of going quiet after the first bucket.
- *Costs.* A median needs an ordered window: 246 ns per update instead of O(1) running sums. MAD also collapses to 0 on mostly-constant data, so the detector falls back to the mean absolute deviation.
- *Balance.* EWMA keeps a variance, which reacts faster on clean data, and the ensemble benefits from both.

**WAL vs database.**
- *Why a log fits.* Writes are append-only and per bucket, and after startup reads come from memory.
- *Format.* The WAL frames each record as `[len][crc32c][type][seq][json]`, in daily segments.
- *Recovery.* Load the latest snapshot, then replay the WAL after its sequence number. Detector baselines are part of the snapshot, so a restart does not need another day of warmup.
- *What it avoids.* Running and operating a database for what is effectively a durable ring buffer.
- *What it gives up.* Ad-hoc queries over long history, concurrent writers and replication.
- *Next step at scale.* Beyond one node, or for months of history, keep the WAL as the ingest log and ship compacted segments to a columnar store (ClickHouse, or Parquet on object storage).

**Why no frontend framework or build step.**
- *What it buys.* The UI is about 4,400 lines of HTML, CSS and ES modules, 61 KB gzipped, embedded in the binary. There is no `node_modules`, no bundler and no CDN. The Go toolchain builds everything, and `-web-dir` serves the files from disk for live editing.
- *How it stays organised.* A small router with a page contract (`mount` → `{unmount, update}`), an event bus for shared state, design tokens in CSS custom properties for both themes, and container queries for layout.
- *Charts.* Hand-written SVG (time series with bands, zoom and crosshair; sparklines; bars and a waterfall), each with a screen-reader table. The server downsamples with LTTB, so the browser never draws more points than it has pixels.
- *What it costs.* No component library: focus traps, a command palette and toasts are written by hand. Past a few more pages, a typed component framework would pay for itself.

**Smaller choices.**
- Correlation uses residuals rather than raw values, so a shared daily cycle does not pass for causation.
- Detectors warm up for 60 buckets before voting, because early variance estimates run low.
- Buckets close on event time (watermark = max timestamp − lateness), not wall time, so replays, compressed demo time and live traffic behave the same.
- Demo mode mutes anomalies in its generated history: detectors still learning would only add noise to the incident list.

## Roadmap

- **Multi-node.** Shard by metric across nodes with a consistent-hash ring, and ship WAL segments to object storage.
- **Long history.** Downsampled tiers (1m → 1h → 1d) and a columnar export for months of data.
- **More context in root cause.** Deploys and feature flags as change events that can be correlated with incidents.
- **Alert routing.** Per-team rules, silences and maintenance windows; Slack and PagerDuty sinks.
- **Slow-change detection.** CUSUM on seasonally adjusted residuals with a calendar-aware baseline, so drifts are caught without weekend and holiday alarms (0/16 drifts today; see [docs/EVALUATION.md](docs/EVALUATION.md)).
- **"No data" alerts.** A stopped feed currently reads as a drop to zero on sum metrics; it should be its own alert.
- **Dashboard.** Saved views, sharing links that capture the time range and filters, and per-user preferences on the server.

## License

MIT. Inter is used under the SIL Open Font License (see `web/assets/fonts/OFL.txt`).
