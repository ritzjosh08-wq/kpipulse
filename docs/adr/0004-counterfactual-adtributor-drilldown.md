# ADR 0004: Counterfactual Adtributor with one-level drill-down

**Status:** accepted · **Step:** 4

## Context
An alert that says "conversion dropped" is only half useful. The on-call engineer needs to know *where* it dropped. The classic Adtributor algorithm handles additive metrics only, while KPIs are usually ratios (conversion = orders / sessions). Many real incidents are also two-dimensional, such as "Android users in the EU". Those spread across two one-dimensional breakdowns, and neither breakdown alone points at the cause.

## Decision
* **Counterfactual explanatory power:** `EP_v = (A − CF_v) / (A − E)`, where `CF_v` is the KPI with only segment `v` restored to its expected aggregate. This works for any formula built from sums and counts. Formulas using `min`/`max` are skipped, because extremes cannot be un-merged.
* **Surprise:** Jensen-Shannon divergence between each value's expected and actual share, averaged over the KPI's measures. This ranks a small segment that collapsed above a large segment that drifted.
* Adtributor thresholds: a value needs EP ≥ 0.10; values are added until EP ≥ 0.67; a dimension is kept if EP ≥ 0.50; the top 3 dimensions are returned.
* **Drill-down:** re-run the analysis inside the top contributor using the window's two-dimensional cells. Accept the inner cause only if its top value explains at least **0.2 more of the deviation than its expected share**. If a segment failed uniformly, every inner value explains exactly its share, so the analysis stops at one level instead of inventing a false second dimension.
* `Cause.Path()` turns the result into `device=android → region=eu` for the UI.

## Consequences
* (+) Ratio KPIs are explained correctly. A two-dimensional incident shows up as a two-step path.
* (+) About 1.7 µs per analysis on a 3×3 breakdown, cheap enough to run on every anomalous bucket.
* (−) Drill-down goes one level deep only. Deeper interactions would need full lattice search (as in Squeeze or HotSpot), which grows combinatorially.
* (−) Cross cells are capped per window (4,096), so very high-cardinality pairs may be incomplete. Drops are counted.
