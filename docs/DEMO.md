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

Open **Root cause** (`g r`). At the top is the **Summary** card: a headline, two or three sentences, a likely cause and what to check next.

- Without `ANTHROPIC_API_KEY` the card is badged **Template** and is written by a deterministic Go template from the same facts.
- With a key it first shows the template, then **Writing AI summary…**, and a second or two later swaps in Claude's version over SSE, badged **AI · claude-opus-5-5**.
- Every number the model writes is checked against the incident facts before it is shown. A summary that invents a number, time or segment is discarded and counted in `kpipulse_summaries_rejected_total`; the template stays up instead.
- When the incident has moved on since the summary was written, the card says **as of hh:mm**. It refreshes when the headline changes (another metric or segment, severity, status, or the change doubling) and otherwise every 5 minutes.
- **Copy as Markdown** and **Copy for Slack** put a ready-to-paste update on the clipboard, with a link back to the incident. **Regenerate** asks for a fresh AI summary; the public demo allows one per visitor every 2 minutes and 10 an hour, within the server's `KPIPULSE_LLM_MAX_CALLS_PER_HOUR` budget.

Below the card:

- **Headline**: *"Checkout errors are up 456% vs expected. 97% of the rise comes from region = EU, channel = mobile."*
- **Drill breadcrumb**: All → region = EU → channel = mobile. Click any level. At *All*, switch between the region, device and channel splits.
- **Contribution waterfall**: from expected, through each segment's change, to actual. EU carries almost all of it.
- **Segment table**: expected, actual, change, share of change and surprise. Rows with sub-segments drill in on click or Enter.
- **Correlated signals**: p95 latency moves with errors in the same minute (r ≈ +0.9), while conversion, orders and revenue move against them. Each card has a mini overlay chart.

*Talking point:* within region=EU, the drill-down picks the child dimension that concentrates the change. Mobile fails as a whole, so it shows channel=mobile, not an even ios/android split.

## 1:20 Act on it

Open **Incidents** and click the row. The slide-over opens with the same Summary card, then the root-cause summary, the anomaly window per metric and the lifecycle timeline. Press **Acknowledge**: the state changes for every connected client over SSE. Set your name in Settings first to see it on the timeline.

## 1:40 Recovery

The injected failure lasts 45 simulated minutes (about 90 seconds). The KPIs return to their bands, and five quiet buckets later the incident auto-resolves.

## Try the AI summary without spending anything

`go test -run TestEndToEndSummaries ./cmd/kpipulse` replays an outage through the real pipeline against a fake Messages API and checks the SSE event, `GET /api/incidents/{id}/summary`, the webhook payload and the LLM metrics. To use the real API, export `ANTHROPIC_API_KEY` before `go run ./cmd/kpipulse -demo`; one summary is about 1k input and 150–300 output tokens at effort `low`.

Webhooks carry the summary as a `summary` object and a `link` to the incident (set `KPIPULSE_PUBLIC_URL`; on Render and Fly it is detected). For Slack, set `"format": "slack"` on the webhook to send Block Kit: headline, narrative, key numbers, likely cause, checks and an **Open incident** button.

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
