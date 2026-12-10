# ADR 0002: Event-time tumbling windows with a watermark and pooled aggregates

**Status:** accepted · **Step:** 2

## Context
Events arrive late and out of order: from mobile clients, batch uploads and retries. Bucketing by arrival time would put an event in the wrong minute. Waiting forever for stragglers would delay detection indefinitely.

## Decision
* Assign each event by its own timestamp: `Time.UTC().Truncate(bucket)`.
* `watermark = max event time seen − allowed_lateness`. A window closes when `End ≤ watermark`. Events for an already-closed window are **dropped and counted** (`Late()`) instead of silently changing history that has already been analysed.
* Fill gaps between closed windows with empty windows (capped at 1,440) so a total outage is scored as zero rather than being invisible.
* Each window keeps the total, a breakdown per dimension value, and capped **two-dimensional cells** (`device × region`) for drill-down root cause.
* `Agg` supports `Merge` and `Sub` (sums and counts are exact; extremes become unknown after `Sub`).
* Aggregates and windows are recycled through `sync.Pool` (`Windower.Recycle`). Steady-state ingestion allocates **0 objects per event**.

## Consequences
* (+) Correct results with out-of-order input. Late data is observable as a metric.
* (+) Memory per window is O(segments), not O(events). The pool removes GC pressure at ~1 M events/s.
* (−) `allowed_lateness` delays detection by the same amount. This is a deliberate latency-versus-completeness trade-off.
* (−) Recycling requires discipline: nothing may keep a pointer to a window after `Recycle`. The pipeline recycles only after analysis, and the analyzer copies what it keeps.
