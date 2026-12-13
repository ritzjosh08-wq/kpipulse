# Two-minute demo: a payment gateway outage

**Scenario.** The payment gateway starts failing for mobile checkouts in region=EU:
- EU/mobile revenue and orders collapse (about −94%)
- checkout errors spike
- checkout latency rises

KPI Pulse should flag revenue within a bucket or two and name `region=EU / channel=mobile` as the cause. It should also point to the correlated `checkout_errors` spike.

## 0:00 Start

```bash
docker compose -f deploy/docker-compose.yml up --build   # or: make demo
```

Without Docker, run `make demo-local` instead. Either way, two processes start:

- **kpipulse** on http://localhost:8080.
- **kpigen**, which waits for `/readyz` and then streams data. First it backfills **48 hours** of history (about 170k points in under a second) so the detectors and seasonal profiles are warm. Then it streams live traffic at **30×**, one simulated minute every 2 seconds.

kpigen logs:

```text
backfill done: 172800 points in 140ms
streaming at 30x; payment-outage incident (...) at 14:10 for 25m0s
```

Open http://localhost:8080.

## 0:15 Normal traffic

The **Overview** shows five KPI cards with sparklines and expected bands. The values move with the time of day, and the bands follow them because the seasonal detector learned the daily shape during the backfill. Nothing is flagged.

*Talking point:* there are four detectors (EWMA, RobustZ, Seasonal and CUSUM), and a bucket is flagged only when they agree in a weighted vote. That is why ordinary noise stays quiet.

## 0:20 The outage starts

kpigen prints `14:10  incident payment-outage starts` (the time depends on when you start). Within one or two buckets, about 2 to 4 seconds of wall time:

- `checkout_errors` and `latency_ms` turn red, then `revenue` and `orders` do.
- A toast announces a **critical incident**, and the Incidents panel shows it with a growing timeline bar for each metric.

## 0:40 Root cause

Click the incident. The drawer shows:

- **Summary**, headlined by whichever KPI moved most (orders or revenue): *"orders dropped 19.2% (153 vs 189 expected). region=EU / channel=mobile explains 84% of the change: 2.1 vs 32.5 expected (−93.6%). Revenue moves with orders in the same bucket, r = 0.93."*
- **Drill path**: `region=EU` → `channel=mobile`. The drill-down went into EU because EU/mobile *concentrates* the problem; EU/web is fine.
- **Waterfall**: each segment's contribution to the revenue drop. EU/mobile dominates, and every other segment is close to zero.
- **Correlated metrics**: `revenue` (r ≈ 0.93), `checkout_errors` (r ≈ −0.8) and `latency_ms` (r ≈ −0.8), all in the same bucket. Errors went up exactly as orders and revenue went down.
- **Breakdown by dimension**: region=EU carries about 92% of the change, and channel=mobile about 82%.

*Talking point:* the cause is computed in three steps.
1. Counterfactual contributions answer "how much of the gap does this segment explain?".
2. Jensen–Shannon surprise ranks dimensions, so a small segment with a large relative shift still surfaces.
3. Residual cross-correlation finds which related metrics moved with the KPI.

## 1:20 Act on it

- Press **Acknowledge** in the drawer. Its state changes for every connected client through the SSE stream.
- Open the **revenue** KPI view. The chart shows the expected band, the anomaly markers and the incident shading. Drag across the chart to zoom, and switch the detector drop-down to compare what each detector saw.

The Incidents list may also show one resolved *warning* from the first hours of the backfill. Until the seasonal detectors have seen a full day, only EWMA and RobustZ are warm, and a single noisy night-time latency bucket can satisfy both of them. This is a known warm-up effect.

## 1:40 Recovery

After 25 simulated minutes (about 50 seconds) kpigen prints `incident payment-outage ends`. The metrics return to their bands, and five quiet buckets later the incident **auto-resolves**.

## 1:50 Under the hood

```bash
curl -s localhost:8080/metrics | grep -E 'points_ingested|anomalies_total|pipeline_latency_seconds_count'
curl -s localhost:8080/api/incidents | head -c 600
```

To show durability, restart the server with `docker compose restart kpipulse`. The snapshot and WAL replay bring back the series, the incident and its acknowledgement, and the learned baselines.

## Variations

```bash
# A different incident
docker compose -f deploy/docker-compose.yml run --rm kpigen -mode=live -target=http://kpipulse:8080 -scenario=traffic-drop -speed=30

# Protect the API with a bearer token (the dashboard asks for it in Settings)
KPIPULSE_AUTH_TOKEN=s3cret docker compose -f deploy/docker-compose.yml up

# Throughput and detection latency
make loadtest RATE=500000
```
