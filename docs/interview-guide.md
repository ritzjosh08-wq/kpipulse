# Interview guide

How to talk about KPI Pulse in 30 seconds, 2 minutes, and under deep questioning.

## The 30-second pitch

> "KPI Pulse is a real-time anomaly detection and root-cause engine for business KPIs, written in Go with only the standard library. It ingests event streams, windows them by event time with a watermark, scores each KPI with a voting ensemble of Holt, MAD and CUSUM detectors, and when something breaks it explains why. For example, 'conversion dropped because Android collapsed, which explains 84% of the change and cost about $180k'. It processes about a million events per second, and on simulated data it attributed 150 out of 150 injected incidents to the right segment."

## The 2-minute walkthrough (follow the data)

1. **Ingest.** `POST /api/ingest` accepts NDJSON. Events go into a bounded channel. If it is full the API returns 503 with `Retry-After`: that is backpressure instead of unbounded memory.
2. **Windowing.** One goroutine assigns events to 1-minute windows by *event time*. A watermark (max time seen minus allowed lateness) decides when a minute is complete. Late events are counted, not silently merged. Missing minutes become empty windows so outages show as zero.
3. **KPIs.** KPIs are formulas in a small language I wrote: lexer plus recursive-descent parser. `100*sum(orders)/sum(sessions)` is evaluated against each window. Divide-by-zero gives NaN, which means "no data" everywhere.
4. **Detection.** Each KPI has three detectors. Holt forecasts level and trend, MAD is a robust median check, and CUSUM catches small persistent shifts. Two must agree. Anomalous points are not learned, so the baseline isn't polluted during an outage.
5. **Root cause.** For each anomaly I run a counterfactual version of Microsoft's Adtributor: "if only Android had behaved normally, what would conversion be?" That gives explanatory power for any formula, including ratios. A Jensen-Shannon "surprise" score ranks dimensions.
6. **Incidents.** Consecutive anomalies become an incident with severity, revenue impact and the top cause. A dashboard fed by Server-Sent Events shows everything live.

## Likely questions and good answers

**Why Go, and why no dependencies?**
The problem is concurrent stream processing, which Go's goroutines and channels fit naturally. Using only the standard library (`net/http` with Go 1.22 routing, `log/slog`, `embed`, `sync/atomic`) shows I understand the primitives, and it makes the binary a single ~10 MB static file.

**How do you avoid race conditions?**
Ownership. One goroutine owns all mutable analysis state (windower, detectors, incident tracker), so it needs no locks. Shared read state is behind an RWMutex (the store) or atomics (metrics). The fan-out goroutines each write to their own slice index. CI runs every test with `-race`.

**Why an ensemble instead of one model?**
Each detector fails differently: Holt has noisy variance, MAD lags trends, CUSUM is slow on spikes. Requiring two to agree in the same direction cut false alarms to 0.075% of points while still catching every injected incident within its first minute.

**What happens if an anomaly never ends, like a permanent price change?**
After `max_hold` (30) consecutive anomalous buckets the detector accepts the new level and re-baselines. I test this explicitly.

**Why not just compare each segment's change, like a pivot table?**
That only works for additive metrics. For a ratio such as conversion, a big segment and a small one with the same rate drop have very different effects on the total. The counterfactual "replace this segment with its expected values and recompute the KPI" handles that correctly for any formula.

**How does it decide device beats region?**
Both can numerically explain a drop. But during the Android outage, Android's share of orders collapsed while every region shrank proportionally. Jensen-Shannon divergence between expected and actual shares measures that. Region's surprise is about 0, so device ranks first.

**How do you know it works?**
- Unit tests check the statistical properties: fewer than 10 false alarms in 5,000 noisy points, at least 18 of 20 points flagged on a 30% drop, re-baselining.
- End-to-end tests replay a seeded simulator with scripted incidents.
- A 50-seed evaluation gave 150/150 correct attributions and 4 false incidents in 2,500 KPI-hours. I report those false incidents honestly; they come from the EWMA variance estimate.

**How does it scale?**
About 1M events/s on one core-bound pipeline. Per-window memory depends on the number of segments, not on event volume, and `max_cardinality` caps segments. To scale out, I would partition by tenant or KPI group across instances. Each partition is independent.

**What would you add next?**
Persistence of baselines (restart without re-warming), Holt-Winters for weekly seasonality, multi-dimensional root cause (Android in EU), and alert routing to Slack or PagerDuty.

## Numbers to remember

| | |
|---|---|
| Throughput | ~1.0 M events/s end to end; ~700 ns and 0 allocations per detector observation |
| Accuracy | 150/150 incidents attributed correctly; first-minute detection in 49/50 runs |
| False alarms | 0.075% of points on quiet traffic |
| Code | ~4,800 lines of Go including tests, 0 dependencies |
