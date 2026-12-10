# Performance

All numbers below were measured on an Apple M5 Pro with Go 1.27.5, using `go test -bench . -benchmem ./internal/...`. To reproduce them, run `make bench`. Accuracy figures come from `kpipulse bench` (see the README).

## Micro-benchmarks

| Benchmark | Time | Allocations | What it measures |
|---|---:|---:|---|
| `stream.BenchmarkWindowerAdd` | 988 ns/event | 0 allocs | Event → window: total + 3 dimension slices + 3 two-dimensional cells, with pooled windows |
| `detect.BenchmarkEnsembleObserve` | 499 ns/point | 0 allocs | Holt-Winters (season 1440) + quickselect MAD (window 30) + CUSUM vote |
| `expr.BenchmarkEval` | 25 ns | 0 allocs | Evaluating `100 * sum(orders) / sum(sessions)` against an aggregate |
| `expr.BenchmarkParse` | 593 ns | 26 allocs | Parsing and constant-folding a formula (once per config load) |
| `rootcause.BenchmarkAnalyze` | 1.7 µs | 38 allocs | Counterfactual Adtributor over a 3×3 breakdown |
| `store.BenchmarkApplyBucketWAL` | 684 ns | 10 allocs | Applying one bucket to ring buffers and appending it to the WAL (batched fsync) |
| `eval.BenchmarkPipeline` | **1.89 µs/event ≈ 530k events/s** | 4 allocs/event | The whole pipeline: windows, 6 KPIs, detection, root cause + drill-down, incidents, store, hub |

## Where the time goes

At the simulator's rate of 36 rows per minute, the pipeline spends about 1 µs per event on windowing. The rest is per-bucket work (scoring, root cause, JSON for the store and live stream), amortised over the bucket's events. One 1-minute bucket for 6 KPIs costs roughly 70 µs end to end, which is about 0.001% of a single core per KPI set.

The biggest structural cost is the **two-dimensional cells** that make drill-down possible. Each event updates every pair of its dimensions, which is 3 pairs for 3 dimensions. That roughly doubles the windowing cost compared with v1. It is a deliberate trade: drill-down is the feature that turns "region=eu" into "region=eu → device=ios".

### A profiling story

The first v2 profile showed **78% of CPU in `runtime.pthread_cond_signal`**. The bounded worker pool was starting a goroutine for every KPI score, each about 1 µs of work. Waking a goroutine cost more than the work it ran.

The fix (`parallelScoreMin = 32`) scores inline for small configurations. The pool is now reserved for root-cause analysis and for configurations with many KPIs. Throughput went from 409k to 530k events/s.

## Profiling how-to

```bash
# CPU profile of the whole pipeline
go test -run '^$' -bench Pipeline -cpuprofile cpu.out -o eval.test ./internal/eval
go tool pprof -top -nodecount=25 eval.test cpu.out
go tool pprof -http=:8081 eval.test cpu.out          # flame graph in the browser

# Allocation profile
go test -run '^$' -bench Pipeline -memprofile mem.out -memprofilerate 4096 -o eval.test ./internal/eval
go tool pprof -sample_index=alloc_space -top eval.test mem.out

# A live server: serve with -debug to expose /debug/pprof
kpipulse serve -simulate -debug &
go tool pprof http://localhost:8080/debug/pprof/profile?seconds=10
```

Questions to ask of a profile:
1. Is the time in the work itself, or in scheduling (`pthread_cond_*`, `findRunnable`) or GC (`madvise`, `gcBgMarkWorker`)?
2. Are allocations per event (bad) or per bucket (fine)?
3. Does `alloc_space` point at a map or slice that could be pooled or reused?

## Accuracy (simulator ground truth)

`internal/eval` replays the simulator through a fresh pipeline and scores the result against labels. There are 3 scripted incidents per run: an Android payment outage, bot traffic on paid, and EU mobile checkout latency.

| Metric (20 seeds × 600 min) | Value |
|---|---:|
| Incidents detected | 60 / 60 (mean delay 0 min) |
| Correct top root cause | 60 / 60 |
| Correct drill-down (EU → device) | 60 / 60 |
| Point precision / recall | 0.983 / 0.974 |
| False incidents on quiet traffic (20 seeds × 12 h × 6 KPIs) | 0 in 1,440 KPI-hours |

Before `min_incident_buckets` was raised from 2 to 3, quiet runs produced 2 false incidents in 1,440 KPI-hours, both on the low-noise latency KPI during the morning ramp. Detection was identical at both settings. The only cost is that an incident is confirmed, and alerts go out, one minute later. See ADR 0007.
