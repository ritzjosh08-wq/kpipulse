# Interview notes

How to explain KPI Pulse in 30 seconds, in 2 minutes, and under 15 deep questions. Every number here is reproducible with `make bench` / `make eval`.

## 30-second pitch

> KPI Pulse is a real-time anomaly detection and root-cause engine for business KPIs, written in Go with only the standard library. It windows event streams by event time, scores every KPI with a voting ensemble (seasonal Holt-Winters, robust MAD, CUSUM), and when something breaks it explains *why*. For example: "checkout latency spiked because of region=eu, and inside EU it's the iOS and Android apps." It processes about half a million events per second. On simulated days with injected incidents it detected 60 of 60 and named the right cause and drill-down for all 60, with zero false incidents in 1,200 KPI-hours. It has a live dashboard, a resumable SSE API, a WAL, and alert routing.

## 2-minute walkthrough (follow one event)

1. **Ingest.** `POST /api/ingest` parses the whole NDJSON body first. A bad line rejects the batch with its line number. Events go into a bounded queue; when it is full the API returns 503 with `Retry-After`.
2. **Windowing.** One goroutine assigns events to 1-minute windows by event time. A watermark (max seen − lateness) closes windows. Each window keeps totals, per-dimension slices and 2-D cells for drill-down.
3. **Detection.** Each KPI is a formula (`100*sum(orders)/sum(sessions)`) in a small language I wrote. Three detectors vote and two must agree in the same direction. Thresholds are per KPI and calibrated by operator feedback.
4. **Root cause.** A counterfactual Adtributor asks "if only this segment were normal, how much of the deviation disappears?" and then drills one level deeper when the problem is concentrated.
5. **Incidents.** Consecutive anomalies become an incident with a lifecycle, a timeline, grouping across KPIs, and business impact. Incidents are persisted to a WAL, pushed over SSE, and routed to webhooks by rules.

## 15 questions and answers

**1. Why Go with no dependencies?**
Stream processing with a few long-lived goroutines, a bounded queue and an HTTP server is Go's sweet spot. The standard library covers everything I needed: `net/http` with 1.22 routing, `log/slog`, `embed`, `sync/atomic`, `html/template`, `testing/fstest`. Zero dependencies gives zero supply-chain risk and a ~10 MB static binary, and it forced me to understand each primitive I used.

**2. How do you avoid data races without locks everywhere?**
Ownership. One goroutine owns all mutable analysis state: windower, detectors, incident tracker. Mutations from the API (ack, feedback, reconfigure) are sent to it as closures via `Engine.Do` with a context timeout. Readers only touch the store (RWMutex), metrics (atomics), the hub, and an immutable breakdown snapshot published with `atomic.Pointer`. Every test runs with `-race` in CI.

**3. Event time vs processing time: why does it matter?**
Mobile clients and batch uploads arrive late and out of order. If you bucket by arrival time, a network hiccup looks like a traffic drop followed by a spike. With event time and a watermark, a minute closes only when we are confident it is complete. Late events beyond the allowed lateness are counted in a metric rather than silently mixed into the wrong bucket. Missing minutes are gap-filled with empty windows, so a real outage shows as zero instead of disappearing.

**4. Why an ensemble and not one model?**
Each detector fails differently. Holt-Winters is the best forecaster but its variance estimate is noisy. MAD is robust to outliers but lags level changes. CUSUM catches small persistent shifts that no single point reveals. Requiring 2 of 3 agreeing *in the same direction* gives precision 0.983 and recall 0.974 on the ground-truth set. Confidence is reported as votes/3 scaled by how far past the threshold the score is.

**5. How does seasonality work, and why did it matter?**
Additive Holt-Winters with a 1,440-minute season, initialised after the first full cycle. Before I added it, the daily ramp-up looked like a trend change, and plain Holt produced 623 alarms on a clean seasonal series; the seasonal model produced 0. During gaps the seasonal clock still advances (`Skip`) so the phase stays aligned.

**6. What stops an outage from becoming the new normal?**
Baseline protection: anomalous points are not learned, so the expected line stays flat through a 25-minute outage. If a shift lasts longer than `max_hold` buckets it is treated as a genuine level change and the detector re-baselines. CUSUM is reset when an anomaly episode ends; without that, leftover cumulative sums caused false "sessions" incidents after the bot attack.

**7. Explain the root-cause algorithm on a ratio KPI.**
Classic Adtributor assumes additive metrics, so it cannot attribute a conversion rate. I use counterfactuals instead: `EP_v = (A − CF_v)/(A − E)`, where `CF_v` is the KPI recomputed with only segment `v` restored to its expected measures. That works for any formula because I recompute the formula itself. Values are selected by surprise (Jensen-Shannon divergence between expected and actual shares) until they explain ≥ 67%, and dimensions are ranked by total surprise. A shift concentrated in one segment therefore beats a change spread evenly over all of them.

**8. How does drill-down avoid false precision?**
I re-run the analysis inside the top segment using 2-D cells (`region=eu × device`). A child is reported only if its normalised lift `(EP − share)/(1 − share)` is at least 0.5. If Android fails equally in every region, each region's EP roughly equals its share, so lift ≈ 0 and no drill path is shown. My first version used surprise as the gate and "found" `region=apac` in a uniform failure. The lift gate fixed it, and a test now pins that behaviour.

**9. How do operators teach the system?**
Feedback on an incident adjusts that KPI's threshold: a false positive multiplies it by 1.10 and a true positive by 0.97, clamped to [0.8, 2.0]. The asymmetry is deliberate: one false alarm costs more trust than one missed nudge. Calibration is persisted and survives restarts. The next step would be per-KPI detector weights learned from those labels.

**10. What happens on a crash?**
Every bucket and incident change is appended to a JSON-lines WAL, with fsync batched every 200 ms to bound both latency and loss. Every 500 buckets the store writes a snapshot atomically (temp file, fsync, rename) and truncates the WAL. On start it loads the snapshot and replays the WAL. A torn last line is expected after a crash, so it is truncated; corruption in the middle returns `ErrCorrupt` instead of silently dropping history. Sequence numbers, calibration and active incidents are restored, so IDs never repeat.

**11. How does the live stream survive disconnects?**
Every published message gets a monotonically increasing ID and goes into a 512-message replay ring. On reconnect the client sends `Last-Event-ID` (or `?last_event_id=`: the dashboard reconnects with its own backoff by creating a new EventSource, which cannot set headers). The handler subscribes *before* replaying and de-duplicates by ID, so nothing published in between is lost. If the gap is older than the ring, the server sends `reset` and the dashboard reloads over JSON. Slow subscribers never block the engine: the hub uses non-blocking sends and counts drops.

**12. How do you handle overload?**
Backpressure everywhere. The ingest queue is bounded and `Ingest` never blocks; the API returns 503 with `Retry-After` and the number of events accepted. API clients have a token bucket keyed by API key or remote IP (I deliberately ignore `X-Forwarded-For` unless behind a trusted proxy, to prevent spoofing). The alert dispatcher has its own bounded queue and dedup.

**13. What did profiling teach you?**
The first v2 profile showed 78% of CPU in `pthread_cond_signal`. I had parallelised per-KPI scoring, but each score is about 1 µs and waking a goroutine costs more than that. Now scoring runs inline below 32 KPIs and the pool is used only for root cause, and throughput went from 409k to 530k events/s. Earlier, `sync.Pool` for windows and quickselect for the MAD median took the hot paths to 0 allocations per event.

**14. How do you know it works, rather than "it looks right on the dashboard"?**
The simulator labels ground truth: which KPI is affected in which minute, the cause segment, and the drill segment. `internal/eval` replays seeded days through a fresh pipeline and scores point precision/recall/F1, incident detection and delay, cause and drill correctness, and false incidents. The quiet-run test once found false latency incidents on 2 of 20 seeds. Raising `min_incident_buckets` from 2 to 3 removed them with identical detection, 60/60. Those tests run in CI, so a change that hurts accuracy fails the build.

**15. What would you change for production at 100× scale?**
Partition KPIs across instances by consistent hashing behind a shared log (Kafka or NATS) instead of HTTP ingest. Replace the JSON WAL with a columnar segment store plus compaction. Add weekly and holiday seasonality, and search deeper drill-downs with a beam budget. Move auth to OIDC and rate limiting to the edge. The single-writer-per-partition model stays: it is what keeps the detector code lock-free and simple.

## Trade-offs to volunteer

- The detectors are classical statistics, not deep learning. They are explainable and cheap (500 ns per point), and good enough when combined with root cause. The weak spot is multi-period seasonality.
- Root cause is one level of drill-down, not a full combinatorial search. It is fast and predictable, but it can miss causes that only show up across three dimensions.
- Rate limits and the replay ring are per process. That is fine for one instance; a fleet would need shared state or edge enforcement.
