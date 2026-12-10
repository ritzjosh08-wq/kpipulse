# ADR 0007: Ground-truth evaluation harness drives tuning decisions

**Status:** accepted · **Step:** 7

## Context
Anomaly-detection systems are often tuned by eye on a dashboard. That makes it impossible to say whether a change helped. We need a repeatable measure of detection quality, root-cause correctness and false-alarm rate. It should run in CI and back every tuning decision with numbers.

## Decision
* The simulator carries **ground-truth labels**: which KPIs each scripted incident truly moves, the expected top cause and the expected drill dimension.
* `internal/eval.Run` replays N minutes through a fresh pipeline. It scores point-level precision/recall/F1 (after a 60-minute warm-up), per-incident detection, cause and drill correctness, detection delay, false incidents and throughput. The same code backs the e2e tests and `kpipulse bench`.
* **Quality gates in CI** (`TestAccuracyAcrossSeeds`, `TestQuietRun`): precision ≥ 0.9, recall ≥ 0.8, every scripted incident detected, ≥ 90% correct cause and drill, and no false incidents on quiet traffic.

## Decisions this harness made
1. **The EU incident became a latency incident.** A first version dropped EU-mobile conversion. That moves overall conversion only about 21%, which is roughly 3σ of minute-level noise at 10k sessions/min. The harness showed it was detected in 5 of 12 seeds. A real "checkout latency" incident on a `checkout_latency_ms` KPI is detected 60/60.
2. **Drill-down lift is normalised:** (EP − share) / (1 − share). With the raw difference, a cause covering 80% of a segment could never qualify. Drill correctness went from 10/12 to 60/60.
3. **CUSUM resets when an anomaly episode ends.** Leftover sums kept voting for about 12 points after the bot attack, so one noisy z-score could reopen an incident. This removed 2 false incidents in 12 seeds.
4. **Scoring runs inline for small configurations.** Profiling the pipeline benchmark showed goroutine wake-ups dominating (see docs/performance.md).
5. **`min_incident_buckets` defaults to 3.** This gave 0 false incidents instead of 2 in 1,440 quiet KPI-hours, with identical detection (60/60, same delay). The cost is one extra minute before an alert fires. Anomalies and the dashboard are unaffected.

## Consequences
* (+) Every tuning claim in the README is reproducible with one command.
* (−) The simulator is not production data. Real traffic has holidays, deploys and correlated noise. The harness measures what the simulator models and nothing more.
