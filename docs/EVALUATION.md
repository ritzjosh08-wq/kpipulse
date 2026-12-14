# Evaluation: how accurate is KPI Pulse?

This page measures how well KPI Pulse finds incidents and names their root cause, using labelled data replayed through the real pipeline. Every number on it comes from `make eval`. The full output is in [`eval/results.json`](eval/results.json); the CI regression gate checks against [`eval/baseline.json`](eval/baseline.json).

```bash
make eval                   # ~40 s: regenerate data if needed, test split, tuning sweep, gate check
make eval-update-baseline   # accept the current numbers (review the diff first)
```

## The data

`kpigen -mode=eval -seed=1 -seeds=24 -out=testdata/eval` writes 24 labelled datasets (1.66M rows) and [`MANIFEST.json`](../testdata/eval/MANIFEST.json). The CSVs are not committed: they are regenerated from their seeds whenever they are missing or don't match the manifest's sha256.

- **Shape.** Each seed covers two days at one-minute resolution: `revenue` and `orders`, split by 3 regions × 2 channels × 4 devices (12 segments), with a daily cycle and count noise.
  - Day 1 only warms the detectors up (the seasonal detector needs a full day).
  - Day 2 is scored.
- **Anomalies (labelled windows).** Four per scored day:
  - **spike**: 1–5 min, +15…60% of the total
  - **dip**: 5–30 min, −12…50%
  - **level shift**: 1–3 h, ±10…30%
  - **gradual drift**: a ramp to ±15…40% over 1–3 h
  - **variance burst**: 30–90 min, noise ×3…6

  60% are **localized** to one region, region/channel or region/channel/device segment. That segment is the `root_segment` the root-cause engine should name.
- **Sizing.** Sizes are a change of the *total*, because that is what the detectors watch.
  - A drop only goes to a segment big enough to hold it, so no window is impossible by construction.
  - Rises can land in small segments as large multiples, like bot traffic.
- **Days without anomalies.** These test false alarms:
  - an ordinary day
  - a Saturday: lower, later traffic, blended in overnight
  - a holiday: lower and flatter
  - missing-data gaps of 5–20 minutes with no rows at all
- **Split by seed.** Odd seeds tune (40 anomaly windows per metric) and even seeds test (40 per metric, 80 in all). The split never depends on how many seeds were generated.

The data is synthetic by design: windows and root segments are exact, every condition is covered in a balanced way, and it is reproducible. The real-world check is the optional NAB run below.

## How it is scored

**Replay.** `kpieval` sends every row through the production code:
- sharded ingest, one-minute bucketing and the detector ensemble
- root cause with the same residual history the store keeps
- the alert manager, in bucket order

There is no re-implementation of the detectors. 828k points replay in about 0.2 s, and results are byte-for-byte reproducible.

**Event-level scoring is the primary metric.**
- Alarms separated by at most 5 quiet buckets merge into one predicted event, as an open incident would.
- An anomaly window counts as **detected** only if an alarm fires during it, or within 15 min of its start for windows shorter than that, since a 1-minute spike is seen when its bucket closes.
- Alarms up to 15 min after a window are neither detections nor false alarms. For example, the moment a level shift reverts is a change, but catching only that is not a detection.
- **Precision** is predicted events that overlap a window ÷ all predicted events. **Recall** is detected windows ÷ windows.

Why events and not points? An operator needs one alarm near the start of an incident, not an alarm on every minute of it. A 3-hour level shift has 180 labelled minutes, and a detector that fires at the onset and then adapts (which is the desired behaviour) gets 1/180 point recall. Point-level F1 is still reported, and its ~0.1 values show how much it penalizes correct behaviour.

**Also reported:**
- false alarms per 10k clean points: buckets outside every window, grace and gap
- median and p90 delay from window start to the alarm's bucket closing
- per-type results; a type's precision is charged its share of the type-less false alarms, in proportion to its windows
- false alarms by kind of day
- alarms during data gaps, kept separate (see below)

**Root cause.** Scored on localized anomalies that produced an incident:
- **Top-1**: the incident's headline drill-down path is the true segment.
- **Top-3**: the true segment is among the path, its sub-segments and each dimension's leader, in the order the UI lists them.
- Paths are compared as sets. A device implies its channel, so `region=EU/device=ios` matches `region=EU/channel=mobile/device=ios`.

## Results (test split, shipped settings)

| Detector | Precision | Recall | F1 | FP / 10k clean points | Delay median | Delay p90 | Point-level F1 |
|---|---:|---:|---:|---:|---:|---:|---:|
| **ensemble** | **0.964** | **0.638** | **0.767** | 16.5 | 1 min | 4 min | 0.106 |
| ewma | 0.919 | 0.588 | 0.717 | 52.1 | 1 min | 4 min | 0.097 |
| robust_z | 0.956 | 0.513 | 0.667 | 28.4 | 1 min | 11 min | 0.108 |
| seasonal | 0.938 | 0.650 | 0.768 | 1.8 | 1 min | 4 min | 0.111 |
| cusum | 0.764 | 0.938 | 0.842 | 25.2 | 3 min | 37 min | 0.108 |

**By anomaly type (ensemble):**

| Type | Windows | Detected | Recall | F1 | Delay median | Delay p90 |
|---|---:|---:|---:|---:|---:|---:|
| spike | 16 | 16 | 1.000 | 0.982 | 1 min | 1 min |
| dip | 16 | 12 | 0.750 | 0.839 | 1 min | 3 min |
| level shift | 16 | 7 | 0.438 | 0.593 | 1 min | 106 min |
| gradual drift | 16 | 0 | 0.000 | 0.000 | – | – |
| variance burst | 16 | 16 | 1.000 | 0.982 | 2 min | 5 min |

**Root cause:** of 24 localized anomalies, 19 opened an incident. The engine's top-1 segment was right for **16 of 19 (84.2%)** and top-3 for 17 (89.5%). By depth of the true segment: region 4/5, region/channel 3/4, region/channel/device 9/10.

**Days without anomalies:** the ensemble raised 3 false-alarm events over 12 test days × 2 metrics: 1 on an ordinary day, 2 on the holiday, 0 on the weekend. Those 3 events cover 46 clean minutes, hence 16.5 per 10k. CUSUM alone raised 70, mostly on weekends and holidays.

![Precision–recall per detector](eval/pr_curves.svg)

![Event F1 by anomaly type](eval/f1_by_type.svg)

### What this says

- **Abrupt changes are solid.** Spikes and variance bursts are caught 32 of 32, within a minute or two. Dips are caught 12 of 16. The misses are a −13.6% dip at 01:00, when noise is highest relative to traffic, missed on both metrics; and two dips missed only on the noisier revenue series and caught on orders.
- **Slow change is the gap.** The ensemble misses every drift and more than half the level shifts.
  - EWMA, robust z and the seasonal detector adapt to a slow ramp, which is what keeps their false alarms low.
  - CUSUM is the one detector that sees slow change (0.938 recall alone), but its weight is 0.75 of 4.25, so it never carries a vote by itself.
- **Root cause is good when there is an incident.** There are 3 misses:
  - **Nested dimensions.** A dip in `region=US/channel=web` was reported as `region=US/device=desktop`: desktop is 88% of web traffic and won on divergence.
  - **Drilled too deep.** A variance burst in `region=APAC` was reported as `region=APAC/channel=mobile`; noise has no single direction, so the drill-down followed it one level too far.
  - **Wrong segment.** A +shift in `APAC/mobile/android`, 3.8% of orders, was attributed to `device=desktop`.

## Tuning (tune split only)

`kpieval -tune` replays the tune split for 162 settings:
- vote threshold 3–6
- minimum votes 1–3
- quorum 0.25–0.6
- CUSUM weight 0.75–3

It picks the best setting on tune, then scores it on test:

| Ensemble on the test split | Precision | Recall | F1 | False alarm events | Drift found |
|---|---:|---:|---:|---:|---:|
| shipped (threshold 4, 2 votes, quorum 0.45, CUSUM 0.75) | 0.964 | 0.638 | 0.767 | 3 | 0/16 |
| best on tune with precision ≥ 0.90 (threshold 4, 1 vote, quorum 0.25) | 0.922 | 0.663 | 0.771 | 8 | 0/16 |
| best on tune by F1 alone (threshold 4, 1 vote, quorum 0.25, CUSUM 3) | 0.779 | 0.950 | 0.856 | 66 | 15/16 |

**Decision: keep the shipped settings.**
- The precision-floored optimum gains 0.004 F1, which is less than one window, for more than twice the false alarms.
- The F1-only optimum finds the drifts by letting CUSUM vote alone. It also turns 3 false alarms into 66, mostly on weekends and holidays, where a slow level change is normal.
- An alert that is wrong one time in four trains people to ignore it.

The right fix for drift is a detector change, not a threshold: CUSUM on seasonally adjusted residuals, with a slower calendar baseline. It is on the roadmap and will be judged by this harness.

Root-cause depth 3 instead of 2 was also tried on the tune split and changed nothing.

## AI summaries (`-with-llm`)

`kpieval -with-llm` summarises each explained localized incident with Claude, using the same `ClaudeSummarizer`, prompt, schema and grounding check as the server. It reports:
- **grounding pass rate**: answers whose every number, time and segment is in the facts
- **share naming the true segment**, compared with the template
- tokens per summary, cost at Claude Opus 5.5 list price ($4 / $20 per MTok), and latency

**Not measured yet.** This repository's runs have no API key, so no real numbers are published here. The pipeline is covered by tests against a fake Messages API: a grounded answer passes; an invented "777%" fails and falls back to the template. To measure:

```bash
ANTHROPIC_API_KEY=... go run ./cmd/kpieval -with-llm    # 19 summaries on the test split
```

## NAB (optional, real-world data)

`make eval-nab` clones the [Numenta Anomaly Benchmark](https://github.com/numenta/NAB) into `testdata/nab`, which is git-ignored.
- **Licence.** NAB's repository is MIT (Copyright Numenta Inc.). Its data README credits the original sources (NYC TLC, MnDOT and others) and states no separate data licence, so the data is fetched, not redistributed here.
- **Running it.** `go run ./cmd/kpieval -nab testdata/nab` scores the ensemble on every file with a supported sampling interval, using the event scoring above. That is not NAB's weighted score, so the numbers are not comparable with the NAB leaderboard.
- **Status.** Not run for this page.

## Missing data

During a 5–20 minute gap, a sum metric reads as zero, and the ensemble alarmed on all 8 test gaps. These are counted separately rather than as false alarms: a stopped data feed deserves an alert, but a different one ("no data") than "revenue dropped". Separating the two is on the roadmap.

## Regression gate

The CI job `eval` runs `go run ./cmd/kpieval -check` on every push. It fails if ensemble event F1 or root-cause top-1 is more than **0.02** below `docs/eval/baseline.json`. Precision, recall, top-3 and the false-alarm rate are printed for context.

A detector or root-cause change that moves the numbers updates the baseline in the same pull request (`make eval-update-baseline`), so the diff shows the trade-off.

**Cross-platform data.** The reference data was generated on darwin/arm64. On another CPU architecture the math library may round the last bit of some values differently. `kpieval` then regenerates the data locally and prints a note; labels are identical and the numbers move by at most a window or two, well inside the gate.
