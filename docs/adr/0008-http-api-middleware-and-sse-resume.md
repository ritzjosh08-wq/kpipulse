# ADR 0008: HTTP API, middleware chain and resumable SSE

- Status: accepted
- Step: 8

## Context

The engine needs a front end that operators, scripts and the dashboard can
all use: ingest, read KPIs/anomalies/incidents, act on incidents, and watch
live. It must stay standard-library only, be safe to expose behind a proxy,
and be honest about load (no silent drops).

## Decision

- **Router:** Go 1.22 `http.ServeMux` patterns (`GET /api/incidents/{id}`).
  A `/api/` catch-all returns JSON 404, or 405 with `Allow` when the path
  exists for another method.
- **Middleware chain**, outermost first: request ID → access log (slog,
  one line per request, probes at debug) → panic recovery → CORS → API key
  (`X-API-Key`, or `?api_key=` because `EventSource` cannot set headers;
  constant-time compare) → per-client token bucket (keyed by API key, else
  remote IP; `X-Forwarded-For` ignored to avoid spoofing; idle buckets
  evicted) → gzip (skipped for the stream).
  Every error is `{"error","request_id"}`.
- **Ingest** parses the whole body (JSON array or NDJSON) before applying
  anything, so a malformed line rejects the batch with its line number.
  Per-event validation errors are reported by line but do not fail the
  batch. Queue full → 503 + `Retry-After` with the accepted count.
- **Commands** (ack, notes, feedback) run on the engine goroutine via
  `Engine.Do` with a 5 s timeout; `ErrNotFound`→404, invalid label→400,
  engine stopped→503.
- **Breakdown** reads an immutable snapshot of the last window's segments
  and their baselines, published through an `atomic.Pointer`, so the API
  never touches pipeline state.
- **SSE**: every bucket/incident message carries a hub ID. The handler
  subscribes *before* replaying `Hub.Since(Last-Event-ID)` and de-dupes by
  ID, so nothing published in between is lost. If the replay ring (512) no
  longer covers the position the server sends `reset` and the client
  reloads over JSON. Heartbeat every 15 s; write deadline cleared per
  stream via `http.ResponseController`.
- **Probes**: `/healthz` liveness (process up), `/readyz` readiness
  (engine loop running).
- **OpenAPI 3.1** is hand-written, embedded and tested against the route
  table so the two cannot drift.
- **Shutdown**: `Serve(ctx, ln, grace)` cancels a base context that ends
  open streams first, then `Shutdown` drains in-flight requests. Server has
  read-header, read, write and idle timeouts.

## Consequences

- Clients can reconnect without gaps for short outages; long outages
  degrade to a clean reload rather than silent loss.
- Rate limiting is per process; a multi-replica deployment would need a
  shared limiter (or limits at the proxy).
- API keys in query strings can appear in proxy logs; the dashboard only
  uses it for the stream, and the header path is preferred everywhere else.
