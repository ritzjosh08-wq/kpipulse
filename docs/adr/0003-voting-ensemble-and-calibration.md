# ADR 0003: Holt-Winters + MAD + CUSUM voting ensemble with feedback calibration

**Status:** accepted · **Step:** 3

## Context
Business KPIs trend, follow daily cycles and are noisy, and alert fatigue kills monitoring tools. No single detector handles all of that: Holt-Winters has noisy variance estimates, MAD lags trends, and CUSUM is slow on spikes.

## Decision
* Three detectors vote. A point is anomalous when **2 of 3** agree in the **same direction**. `direction: down` KPIs (revenue) ignore spikes.
* **Holt-Winters** with an optional additive season (`season_length`, off by default). The seasonal profile is seeded from the first full cycle (`s[i] = x[i] − mean`). A step counter keeps the seasonal index aligned through skipped points.
* **Baseline protection:** anomalous points are skipped, not learned (the clock still advances). After `max_hold` (30) consecutive anomalies the model re-baselines and resets CUSUM.
* **MAD** uses quickselect: O(n) average and no allocation.
* **Confidence** = (votes / 3) × min(1, |z| / 2·threshold), a simple and explainable heuristic.
* **Severity** combines statistical size (both z and robust z must be large) with **business impact** (≥ 20% of expected revenue is at least major).
* **Calibrator:** a false positive raises that KPI's threshold by 10%, and a true positive lowers it by 3%, clamped to [0.8, 2.0].

## Precision / recall trade-off
Raising the threshold produces fewer alerts, each more likely real (precision ↑), but misses small incidents (recall ↓). Feedback moves each KPI along that curve separately. The asymmetric steps mean it takes about three confirmations to undo one false alarm, which biases the system toward quiet. The bounds stop one reviewer from muting a KPI completely.

## Consequences
* (+) Labelled synthetic set: precision 0.93, recall 0.98, F1 0.955. 0 false alarms on a clean seasonal series, versus 623 for plain Holt.
* (+) ~0.7 µs and 0 allocations per observation.
* (−) A seasonal model needs one full cycle before it scores (one day for `season_length: 1440` at 1-minute buckets).
* (−) Confidence is a heuristic, not a calibrated probability.
