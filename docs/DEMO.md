# Two-minute demo: a payment gateway outage

**The story.** The payment gateway starts failing for mobile checkouts in region=EU. EU mobile orders, revenue and conversion collapse, checkout errors spike and p95 latency rises. KPI Pulse should open one incident across those KPIs within seconds and name `region = EU → channel = mobile` as the cause.

## 0:00 Start

```bash
go run ./cmd/kpipulse -demo        # or: make demo-local
```

Open http://localhost:8080. The sidebar shows a **Demo data · 30×** pill. The server first generates 26 hours of history, about 110k points in a second or two, so every detector (including the seasonal one, which needs a full day) is warm. Then it streams one simulated minute every 2 seconds. Anomalies in the generated history are muted.

## 0:10 Normal traffic

The **Overview** shows six KPI cards with sparklines and a change vs yesterday. Below them, revenue is plotted with its expected band. The band follows the daily cycle because the seasonal detector learned it. Detector health shows all four detectors warm, and nothing is firing.

*Talking point:* four detectors (EWMA, robust z, seasonal and CUSUM) vote with weights. A bucket is flagged only when at least 45% of the warm weight and two detectors agree, which is why noise stays quiet.

## 0:20 Trigger the outage

Go to **Settings**, keep *EU mobile payment failure* selected and press **Trigger incident**. You can also use the command palette: ⌘K, type "trigger". Then switch back to the Overview (`g o`).

Within about 7 seconds:
- checkout errors, conversion rate, orders, p95 latency and revenue flip to **Anomaly**
- a **critical incident** toast appears, and the Incidents badge counts it
- anomaly markers and a shaded window appear on the revenue chart

## 0:40 Root cause

Open **Root cause** (`g r`). It shows:

- **Headline**: *"Checkout errors are up 456% vs expected. 97% of the rise comes from region = EU, channel = mobile."*
- **Drill breadcrumb**: All → region = EU → channel = mobile. Click any level. At *All*, switch between the region, device and channel splits.
- **Contribution waterfall**: from expected, through each segment's change, to actual. EU carries almost all of it.
- **Segment table**: expected, actual, change, share of change and surprise. Rows with sub-segments drill in on click or Enter.
- **Correlated signals**: p95 latency moves with errors in the same minute (r ≈ +0.9), while conversion, orders and revenue move against them. Each card has a mini overlay chart.

*Talking point:* within region=EU, the drill-down picks the child dimension that concentrates the change. Mobile fails as a whole, so it shows channel=mobile, not an even ios/android split.

## 1:20 Act on it

Open **Incidents** and click the row. The slide-over shows the summary, the anomaly window per metric and the lifecycle timeline. Press **Acknowledge**: the state changes for every connected client over SSE. Set your name in Settings first to see it on the timeline.

## 1:40 Recovery

The injected failure lasts 45 simulated minutes (about 90 seconds). The KPIs return to their bands, and five quiet buckets later the incident auto-resolves.

## Variations

```bash
# The other scenarios: Settings → "Incident to inject", or
curl -X POST localhost:8080/api/demo/incident -d '{"scenario":"latency-regression"}'
curl -X POST localhost:8080/api/demo/incident -d '{"scenario":"traffic-drop"}'

# Faster or slower time
go run ./cmd/kpipulse -demo -demo-speed 60

# The same story through the external generator, in Docker (two days of history)
make demo

# Protect the API with a bearer token (enter it in Settings → Access)
go run ./cmd/kpipulse -demo -auth-token s3cret

# Throughput and detection latency
make loadtest RATE=500000
```
