# ADR 0006: Incident lifecycle, WAL-backed store, alert routing and replayable live stream

**Status:** accepted · **Step:** 6

## Context
v1 lost everything on restart, could not take feedback, and never told anyone about an incident. On-call engineers need incidents they can acknowledge, annotate and label, and those incidents must survive a deploy. Alerts must be routed by severity and team, respect quiet hours, and never spam the same incident twice. None of this may slow down ingest or stall the pipeline.

## Decision
* **`internal/model`** holds the shared domain types (Point, Anomaly, BucketResult, Incident). Without it the engine and the store would import each other. The engine re-exports them as type aliases.
* **Incidents.** Status moves `open → acknowledged → resolved`, or to `dismissed` for blips and false positives. Each incident has a timeline (opened, cause, escalated, acknowledged, note, feedback, grouped, resolved) and notes.
  * **Correlation:** active incidents whose top root-cause segment is the same (`channel=paid`) share a `group_id` led by the earliest one. This is how one bot attack shows up as a single group across sessions and conversion.
  * **Alert events:** an incident alerts as `opened` only once confirmed (`min_incident_buckets`), as `escalated` when severity rises, and as `resolved` when it ends. Blips never page anyone.
* **Commands.** Acknowledge, feedback and reload run as closures on the pipeline goroutine (`Engine.Do`). The tracker, analyzer and calibrator stay single-writer and lock-free.
* **Store.** An RWMutex guards a ring buffer per KPI, the last 500 anomalies and up to 1,000 incidents (active incidents are never evicted).
  * Every change is appended to a JSON-lines WAL. Appends are buffered and **fsync'ed in batches** every 200 ms by a background loop.
  * Every 500 buckets a snapshot is written to a temp file, fsync'ed and renamed (atomic), and then the WAL is truncated.
  * Recovery loads the snapshot, replays the WAL, **drops a torn final line and truncates it** so later appends stay well-formed. Corruption mid-file returns `ErrCorrupt`, because silently skipping history would be worse.
  * Persisted state: results, incidents and calibration. Model state is not persisted; detectors re-warm in about 15 buckets, and ID sequences resume from the store.
* **Alerts.** Rules filter on minimum severity, KPI tags, events and quiet hours (critical alerts ignore quiet hours). A dedup TTL (30 min) is keyed on incident + event + severity. A non-blocking submit queue feeds a dispatcher goroutine. Webhooks (JSON or Slack) retry 5xx/429/network errors with **exponential backoff and full jitter**; other 4xx responses are not retried.
* **Live stream.** Hub messages get sequential IDs, and a ring of the last 512 is kept, so an SSE client reconnecting with `Last-Event-ID` gets exactly what it missed. `complete=false` tells it to refetch instead.
* **Metrics.** A lock-free Prometheus histogram of bucket analysis latency was added.

## Consequences
* (+) Restarts lose at most ~200 ms of results. Feedback and calibration survive.
* (+) The pipeline never waits on disk fsync, the network or slow clients.
* (−) Batched fsync trades a small durability window for throughput. A deployment that needs zero loss can set `SyncInterval` very low.
* (−) A single-node store. Horizontal scale would need partitioning by KPI and an external log such as Kafka; see "What I would do next" in the README.
