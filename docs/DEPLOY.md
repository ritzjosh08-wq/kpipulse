# Deploying the public demo

KPI Pulse ships as one container image: a 25 MB distroless image that
runs as a non-root user and needs no database. The hosted demo runs it with
two environment variables:

| Variable | Value | Effect |
|---|---|---|
| `KPIPULSE_DEMO` | `true` | streams the built-in shop: 6 KPIs, 26 h of generated history, then live data at 30× |
| `KPIPULSE_PUBLIC_MODE` | `true` | synthetic data only: ingestion and "stop demo" are refused; incident triggers are limited per visitor (1/min) and in total (30/h); stricter rate limits; the UI shows a "public demo" banner |
| `KPIPULSE_TRUST_PROXY` | `true` | per-visitor limits use the client IP from the platform proxy's headers |
| `ANTHROPIC_API_KEY` | *secret, optional* | enables AI incident summaries; without it, template summaries are used |

Optional knobs for the summaries (defaults shown):

| Variable | Default | Effect |
|---|---|---|
| `KPIPULSE_LLM_MODEL` | `claude-opus-5-5` | model for summaries |
| `KPIPULSE_LLM_EFFORT` | `low` | `output_config.effort` |
| `KPIPULSE_LLM_MAX_CALLS_PER_HOUR` | `30` | hard cap on API calls per rolling hour, regenerations included; past it the template is shown |
| `KPIPULSE_LLM_TIMEOUT` | `15s` | per attempt; 429, 5xx and 529 are retried twice with backoff |
| `KPIPULSE_LLM_BASE_URL` | `https://api.anthropic.com` | for an egress proxy |
| `KPIPULSE_PUBLIC_URL` | detected on Render and Fly | base of the incident links in webhooks and copied summaries |

The key is read from the environment only. It is never logged, written to
the data directory, returned by the API or sent to the browser; the logs
say only `ai summaries on` with the model, effort and budget.

Two configurations are in the repository root: `render.yaml` (Render
Blueprint, recommended, free) and `fly.toml` (Fly.io). Both build the
root `Dockerfile` and health-check `/healthz`.

## Render (recommended)

Checked against Render's docs on 2026-12-14: [Blueprint spec](https://render.com/docs/blueprint-spec),
[free instances](https://render.com/docs/free), [web services](https://render.com/docs/web-services),
[Docker](https://render.com/docs/docker).

1. Sign in at <https://dashboard.render.com> with GitHub.
2. Click **New** → **Blueprint**.
3. Connect the `ritzjosh08-wq/kpipulse` repository (grant Render access to
   it if GitHub asks) and select it.
4. Render reads `render.yaml` and shows one web service, `kpipulse`, on the
   **Free** plan. Give the Blueprint a name (e.g. `kpipulse`).
5. It prompts for `ANTHROPIC_API_KEY` because the Blueprint declares it with
   `sync: false`. Paste a key to enable AI summaries, or leave it empty.
   The key is stored by Render, never in Git, and kpipulse never logs it or
   sends it to the browser.
6. Click **Deploy Blueprint**. The first build takes 2–4 minutes; the log
   ends with `kpipulse listening`.
7. Open the service: its URL is `https://<name>.onrender.com`.

After that, every push to `main` deploys once CI passes
(`autoDeployTrigger: checksPass`). That includes the tests and the accuracy
regression gate.

**Setting or rotating the key later**: service → **Environment** → edit
`ANTHROPIC_API_KEY` → **Save, rebuild and deploy**. Render only prompts for
`sync: false` variables when a Blueprint is first created.

**Logs**: service → **Logs**. Lines are JSON (`KPIPULSE_LOG_JSON=true`).
The first line is `effective config`, with secrets redacted; then
`demo backfill done`. To see the per-minute `memory` lines, add
`KPIPULSE_LOG_LEVEL=debug`.

**Cold starts**: a free Render service spins down after 15 minutes without
traffic, and the next request wakes it in about a minute, during which
Render shows its own loading page. Once the process is up, kpipulse is
ready in about 0.15 s (26 h of history generated in about 35 ms, measured
locally). Until then the dashboard shows "Waking up the demo…", driven by
`/readyz`. The free filesystem is ephemeral, so every wake starts a fresh
shop: "data is synthetic and resets on restart".

## Fly.io (alternative)

Checked against Fly's [fly.toml reference](https://fly.io/docs/reference/configuration/) on 2026-12-14.

```bash
brew install flyctl          # or: curl -L https://fly.io/install.sh | sh
```

```bash
fly auth login
```

```bash
fly launch --copy-config --no-deploy     # keeps fly.toml; choose a unique app name
```

```bash
fly secrets set ANTHROPIC_API_KEY=sk-ant-...   # optional: AI summaries
```

```bash
fly deploy --build-arg VERSION=$(git describe --tags --always)
```

```bash
fly logs
```

`fly.toml` scales to zero when idle (`auto_stop_machines = "stop"`,
`min_machines_running = 0`) and starts a machine on the next request,
which takes a few seconds. It sends SIGTERM with a 10 s `kill_timeout`, and
kpipulse drains and exits in under a second. Fly's free allowance depends
on your account; a `shared-cpu-1x` machine with 256 MB is enough (the
process uses about 40 MB).

## Running the same image locally

```bash
docker build --build-arg VERSION=$(git describe --tags --always) -t kpipulse .
```

```bash
docker run --rm -p 8080:8080 -e KPIPULSE_PUBLIC_MODE=true kpipulse
```

Add `-e ANTHROPIC_API_KEY` (without a value: Docker copies it from your
shell) to enable AI summaries. Never write the key into a file that Git
tracks; `.env` is ignored for local use.

## What the server does to stay small

- Series are capped at 2,880 buckets per metric, incidents at 100 in public
  mode (the oldest resolved are dropped), and live-stream clients at 100
  (more get `503` with `Retry-After`).
- The write-ahead log lives in a temp directory that is deleted on exit,
  with one day of retention.
- Heap use is logged every minute at debug level.
- SIGTERM: stop the HTTP server and the SSE streams, stop the demo, drain
  the pipeline workers, write a final snapshot, deliver queued alerts, and
  flush and close the WAL. All of this is bounded by 10 s and measured at
  about 0.7 s.
