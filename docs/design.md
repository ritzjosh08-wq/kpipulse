# Design notes

This document explains the main design decisions in KPI Pulse and the trade-offs behind them.

## 1. Data model: pre-aggregated rows

An `Event` is one row: a timestamp, string dimensions and numeric measures.

```json
{"ts":"2026-01-05T05:00:03Z","dims":{"region":"us","device":"android","channel":"paid"},
 "measures":{"sessions":412,"orders":2,"revenue":168.4}}
```

Rows can be raw (one per order) or pre-aggregated (one per segment per minute). KPIs are formulas over **sums** and **row counts**, so both work. A window keeps one `Agg` for the total and one per `(dimension, value)`. Memory per window is therefore *O(dimensions × values)* and does not grow with the number of events.

## 2. Event time, watermark and gap filling

Data arrives out of order. Windows are assigned by the event's own timestamp, truncated to the bucket in UTC, not by arrival time.

* `watermark = max event time seen − allowed_lateness`
* A window closes when `End ≤ watermark`.
* Every window ending at or before the truncated watermark counts as closed, including windows that never received data. An event for such a window is **late**: it is dropped and counted (`kpipulse_events_late_total`) rather than silently reopening history.
* If data stops for 5 minutes and then resumes, the 5 missing minutes are emitted as **empty windows** (capped at 1,440). Without this, a total outage would simply be invisible: no data means no window, so nothing to score.

Trade-off: a larger `allowed_lateness` tolerates more disorder but delays detection by the same amount.

## 3. NaN means "no data"

`sum(orders)/sum(sessions)` when sessions = 0 is undefined. Returning `+Inf`, or crashing, would trigger false alarms. Instead:

* the formula evaluator returns **NaN** on any division by zero;
* the ensemble neither scores nor learns NaN;
* root cause skips counterfactuals that are NaN;
* JSON encodes NaN as `null` (`internal/num`), because `encoding/json` refuses NaN.

## 4. Why three detectors and voting

| Detector | Strength | Weakness |
|---|---|---|
| Holt | Follows trends and slow seasonality; gives a forecast and a band | Its variance estimate is noisy, so occasional spurious z-scores |
| MAD | Robust; ignores outliers already in the window | Lags behind trends |
| CUSUM | Catches small persistent shifts | Slow to react to big spikes; stays alarmed for a while afterwards |

Requiring 2 of 3 to agree *in the same direction* cancels the individual weaknesses. On pure noise, false positives need two detectors to be wrong at once.

**Baseline protection.** If anomalous points were learned, a 25-minute outage would drag the forecast down and the detector would "accept" the outage after a few minutes. So anomalies are not learned. If they last more than `max_hold` (30) buckets, the change is treated as permanent and learning resumes (re-baseline). The CUSUM is reset at that moment.

**Warm start.** Holt's residual EWMA uses 1/n for the first points (a plain mean), and the trend uses `max(beta, 1/(n+1))`. This lets estimates converge quickly instead of staying stuck at their seed values.

## 5. Root cause: why counterfactual

Classic Adtributor computes explanatory power as `(actual_v − expected_v) / (actual_total − expected_total)`, which only makes sense for additive metrics. Conversion rate is a ratio: a segment can lose orders while the total *rate* barely moves (if it is small), or vice versa.

The counterfactual form `EP_v = (A − KPI(total − actual_v + expected_v)) / (A − E)` asks the business question directly ("how much of the problem goes away if this segment is fixed?"). It works for any formula the expression language can express. It is evaluated lazily with a linear-combination `Env`, so no aggregates are copied.

**Surprise** (Jensen-Shannon divergence of shares) separates "the segment changed in proportion to everyone else" (surprise ≈ 0) from "the segment's *share* changed" (high surprise). That is how `device` beats `region` for the Android outage even though both dimensions "explain" the drop numerically.

## 6. Concurrency model

```
HTTP handlers ──Ingest()──▶ bounded chan ──▶ [one pipeline goroutine]
     │                                          │  windower (no locks)
     │                                          │  analyzer ── fan-out: 1 goroutine per KPI
     │                                          │            └─ fan-out: 1 goroutine per anomaly
     │                                          │  incident tracker (no locks)
     ◀──────── Store (RWMutex), Metrics (atomics), Hub (mutex, non-blocking send)
```

* All mutable analysis state belongs to one goroutine. That removes a whole class of races, and `go test -race` verifies it.
* Fan-out inside a bucket parallelises independent CPU work. Each goroutine writes only to its own slice index.
* The ingest queue is bounded. When it is full the API says so (503) instead of growing memory without limit.
* SSE subscribers have 64-message buffers. A slow browser loses messages, never stalls the engine.
* `Run(ctx)` drains the queue and flushes open windows on cancel. The HTTP server's `BaseContext` is the same context, so open SSE streams end immediately on Ctrl+C.

## 7. Incidents

* Anomalies of one KPI within `incident_gap` (3) quiet buckets of each other belong to one incident.
* An incident needs `min_incident_buckets` (2) **consecutive** anomalous buckets. Otherwise it is *dismissed* (hidden by the dashboard and reports). Two unrelated one-minute blips 2 minutes apart are noise, not a 2-minute incident.
* Severity is the maximum seen, escalated to at least *major* after 10 buckets. The causes shown are those from the **peak** bucket, where the signal is strongest.
* Impact is cumulative `actual − expected` of the impact measure (revenue). Reports group overlapping incidents into *episodes* and take the largest impact, not the sum, because orders, revenue and conversion incidents describe the same lost money.

## 8. Things deliberately left out

* **Persistence:** state is in memory. A real deployment would snapshot baselines and stream incidents to a database or a pager.
* **Weekly seasonality:** Holt handles the daily curve well at 1-minute buckets. Hourly buckets over weeks would call for Holt-Winters with a seasonal component.
* **Multi-dimensional combinations** (device=android ∧ region=eu): Adtributor examines one dimension at a time. Search-based methods (e.g. Squeeze, HotSpot) handle combinations at higher cost.
