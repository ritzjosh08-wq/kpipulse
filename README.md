# KPI Pulse

[![ci](https://github.com/ritzjosh08-wq/kpipulse/actions/workflows/ci.yml/badge.svg)](https://github.com/ritzjosh08-wq/kpipulse/actions/workflows/ci.yml)
![Go](https://img.shields.io/badge/go-1.22%2B-00ADD8?logo=go)
![dependencies](https://img.shields.io/badge/dependencies-0-success)
![coverage](https://img.shields.io/badge/coverage-87.9%25-brightgreen)
[![license](https://img.shields.io/badge/license-MIT-blue)](LICENSE)

**A real-time KPI anomaly detection and root-cause engine in one Go binary, built on the standard library only.**

KPI Pulse ingests business metrics (revenue, orders, sessions, checkout errors, latency) with arbitrary dimensions. It aggregates them into event-time buckets and scores every bucket with four detectors and a weighted vote. When a KPI breaks, it explains why, in a sentence like this one:

> revenue dropped 19.7% ($8,600 vs $10,716 expected). **region=EU / channel=mobile** explains 82% of the change: $114 vs $1,838 expected (−93.8%). **checkout_errors** moves with revenue in the same bucket, r = −0.96.

It ships with:
- a live dashboard
- a REST and Server-Sent Events API
- a crash-safe write-ahead log
- incident management with webhooks
- Prometheus metrics
- a load generator that measures detection latency end to end

![Demo: a payment gateway outage in EU/mobile detected and explained live](docs/demo.gif)

<sub>*GIF placeholder: record `make demo` following [docs/DEMO.md](docs/DEMO.md) and save it as `docs/demo.gif`.*</sub>

```bash
make demo         # Docker: kpipulse + a live payment-outage scenario on http://localhost:8080
make demo-local   # the same without Docker
```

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
    AM --> D[async dispatcher<br/>log · webhooks]
    SK & AM --> ST[(store<br/>ring buffers + WAL + snapshots)]
    SK & AM --> HUB{{SSE hub<br/>replay ring · Last-Event-ID}}
    ST & HUB --> API[REST + SSE API]
    API --> UI[dashboard<br/>vanilla JS + SVG]
```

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
| `internal/config` | JSON configuration with strict validation |
| `cmd/kpipulse` · `cmd/kpigen` | The server · the data generator, live demo driver and load tester |
| `web` | Embedded dashboard |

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
3. **Drill-down.** The analysis recurses into the top segment of the top dimension, up to 2 levels deep. A child is added to the path only if it *concentrates* the problem: its normalised lift `(contrib_child/contrib_parent − share_child) / (1 − share_child)` must be at least 0.5. A uniform failure across a parent therefore does not produce a misleading path.
4. **Correlation.** Pearson correlation between the **residuals** (actual − expected) of each related metric and those of the target, at lags −10 to +10 buckets. A non-zero lag must beat lag 0 by 0.05 to be reported. Residuals are already free of seasonality, and an incident is a *run* of residuals; differencing would reduce it to two noisy spikes.

**Incidents.** Anomalies that overlap an active incident's time span join it, so one outage moving revenue, orders and checkout_errors is one incident. The headline root cause is the most explanatory report seen so far:
- a dimensional path beats no path
- correlations add to a report's ranking
- ties go to the most pronounced change

An incident resolves automatically after 5 quiet buckets.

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

Under backpressure the handler stops at the first refused point and returns `503` with `Retry-After`. The dropped points are exactly the tail of the batch, so a client can resend that tail without creating duplicates.

| Method | Path | |
|---|---|---|
| `POST` | `/api/ingest` | NDJSON or JSON array |
| `GET` | `/api/kpis` · `/api/kpis/{name}` | Metric metadata, latest value, detector states |
| `GET` | `/api/kpis/{name}/series?from&to&step&detector` | Values with the expected band and anomalies |
| `GET` | `/api/anomalies?metric&severity&since&limit` | Newest first |
| `GET` | `/api/incidents?state` · `/api/incidents/{id}` | With root cause, timeline and anomalies |
| `POST` | `/api/incidents/{id}/ack` · `/api/incidents/{id}/resolve` | |
| `GET` | `/api/stream` | SSE events `point`, `anomaly`, `incident`, `alert` and `reset`; resume with `Last-Event-ID` |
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

- `go test -race ./...` passes with **87.9%** statement coverage, and every package has table-driven tests.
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
  - a container demo smoke test that asserts the outage is attributed to `channel=mobile`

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

**Smaller choices.**
- Correlation uses residuals rather than raw values, so a shared daily cycle does not pass for causation.
- Detectors warm up for 60 buckets before voting, because early variance estimates run low.
- Buckets close on event time (watermark = max timestamp − lateness), not wall time, so replays and live traffic behave the same.

## License

MIT
