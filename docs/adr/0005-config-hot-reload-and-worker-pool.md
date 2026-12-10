# ADR 0005: Config hot reload by polling, and a bounded analysis worker pool

**Status:** accepted · **Step:** 5

## Context
Analysts add and tweak KPIs often. Restarting the service would throw away every warmed-up model, and a seasonal model needs a full day to warm up. Separately, one bucket can produce several anomalies, and each needs a root-cause search. Starting a goroutine per KPI without a bound risks unbounded concurrency on configs with hundreds of KPIs.

## Decision
* **Config shape.** KPIs gain `format` (number|percent|currency), `owner` and `tags`. `Validate` collects every problem with `errors.Join`, so a bad file reports all its mistakes at once. Unknown JSON fields are rejected.
* **Hot reload.** `WatchConfig` polls the file's mtime and size, by default every 2 s. On a change it loads and validates the file, and the swap happens on the pipeline goroutine, so it is atomic with respect to analysis.
  * Polling needs no third-party dependency and behaves the same everywhere, including Kubernetes ConfigMap symlink swaps.
  * **State is kept** for KPIs whose formula text, direction and detector config are unchanged. Edited or new KPIs start fresh.
  * Segment baselines are kept unless the set of measures changes.
  * A change of bucket size is rejected (`ErrBucketChange`), because windows and models are tied to it.
  * An invalid file is logged and ignored; the old config keeps running.
* **Worker pool.** Scoring and root-cause analysis run through `parallel(n, workers, fn)`, using a semaphore channel and a `WaitGroup` bounded by `workers` (default GOMAXPROCS). Each task owns its ensemble. Baselines are read-only during the fan-out, and learning happens afterwards on the single pipeline goroutine. As a result there are no locks on the hot path.
* **Drill-down baselines.** The analyzer keeps Holt-Winters baselines for every two-dimensional cell (capped). Root cause then drills from `device=android` into `region=eu` using the expected values for those cells.

## Consequences
* (+) Zero-downtime KPI changes with no warm-up for untouched KPIs.
* (+) Concurrency is bounded and predictable, and the race detector stays clean.
* (−) Reload latency is up to one poll interval.
* (−) Cross-cell baselines cost memory proportional to (dimension pairs × values). This is capped by `stream.MaxCrossCells`.
